package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// testArchive builds a small release-shaped ZIP without a native compiler.
func testArchive(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, content := range entries {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	return buffer.Bytes()
}

// fixtureToolchain uses a real HTTP download and extraction with a controlled
// version runner, so its archive is portable across the test host platforms.
func fixtureToolchain(t *testing.T) (*toolchain, *atomic.Int32, *httptest.Server) {
	t.Helper()
	compiler, err := newToolchain(t.TempDir(), "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	archive := testArchive(t, map[string]string{
		"bin/protoc": "compiler fixture",
		"include/google/protobuf/descriptor.proto": "syntax = \"proto2\";",
	})
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		downloads.Add(1)
		if request.URL.Path != "/"+compiler.archive.name {
			t.Errorf("download path = %q", request.URL.Path)
		}
		_, _ = writer.Write(archive)
	}))
	t.Cleanup(server.Close)
	compiler.baseURL = server.URL
	compiler.archive.sha256 = fileDigest(archive)
	compiler.version = func(context.Context, string) (string, error) {
		return "libprotoc " + compilerVersion, nil
	}

	return compiler, &downloads, server
}

// TestHostArtifacts covers all application hosts and rejects unsupported hosts
// before PATH lookup or download; Windows ARM64 explicitly uses the x64 asset.
func TestHostArtifacts(t *testing.T) {
	for _, host := range []string{"darwin/arm64", "darwin/amd64", "linux/arm64", "linux/amd64", "windows/amd64", "windows/arm64"} {
		t.Run(host, func(t *testing.T) {
			parts := strings.Split(host, "/")
			compiler, err := newToolchain(filepath.Join(t.TempDir(), "sidecar with spaces"), parts[0], parts[1])
			if err != nil {
				t.Fatal(err)
			}
			if !filepath.IsAbs(compiler.directory) || len(compiler.archive.sha256) != 64 {
				t.Fatal("compiler must have an absolute managed path and a pinned SHA-256")
			}
			if parts[0] == "windows" && (compiler.executable != "protoc.exe" || compiler.archive.name != "protoc-37.1-win64.zip") {
				t.Fatal("Windows must select the executable-bearing win64 archive")
			}
		})
	}
	if _, err := newToolchain(t.TempDir(), "freebsd", "arm64"); err == nil {
		t.Fatal("unsupported host unexpectedly accepted")
	}
}

// TestInstallReusesVerifiedOfflineCache proves repeat installs require neither
// network availability nor an executable found on the system PATH.
func TestInstallReusesVerifiedOfflineCache(t *testing.T) {
	compiler, downloads, server := fixtureToolchain(t)
	if err := compiler.install(context.Background()); err != nil {
		t.Fatal(err)
	}
	server.Close()

	if err := compiler.install(context.Background()); err != nil {
		t.Fatalf("offline cached install: %v", err)
	}
	if downloads.Load() != 1 {
		t.Fatalf("downloads = %d, want one", downloads.Load())
	}
	if err := compiler.check(context.Background(), compiler.directory); err != nil {
		t.Fatal(err)
	}
}

// TestInstallRepairsDamagedFiles exercises compiler, include, and receipt
// corruption instead of trusting the presence of a cached executable.
func TestInstallRepairsDamagedFiles(t *testing.T) {
	for _, name := range []string{"bin/protoc", "include/google/protobuf/descriptor.proto", "installation.json"} {
		t.Run(name, func(t *testing.T) {
			compiler, downloads, _ := fixtureToolchain(t)
			if err := compiler.install(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(compiler.directory, filepath.FromSlash(name)), []byte("damaged"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := compiler.check(context.Background(), compiler.directory); err == nil {
				t.Fatal("damaged installation accepted")
			}

			if err := compiler.install(context.Background()); err != nil {
				t.Fatal(err)
			}
			if downloads.Load() != 2 {
				t.Fatalf("downloads = %d, want repair download", downloads.Load())
			}
		})
	}
}

// TestInstallFailuresPreservePreviousFiles proves failed staging cannot replace
// the old directory or leave a lock preventing a later successful retry.
func TestInstallFailuresPreservePreviousFiles(t *testing.T) {
	for _, failure := range []string{"http", "digest", "version", "version-error", "missing-include"} {
		t.Run(failure, func(t *testing.T) {
			compiler, _, _ := fixtureToolchain(t)
			if err := os.MkdirAll(compiler.directory, 0o755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(compiler.directory, "previous")
			if err := os.WriteFile(marker, []byte("preserved"), 0o644); err != nil {
				t.Fatal(err)
			}
			switch failure {
			case "http":
				server := httptest.NewServer(http.NotFoundHandler())
				t.Cleanup(server.Close)
				compiler.baseURL = server.URL
			case "digest":
				compiler.archive.sha256 = strings.Repeat("0", 64)
			case "version":
				compiler.version = func(context.Context, string) (string, error) { return "libprotoc 1.0", nil }
			case "version-error":
				compiler.version = func(context.Context, string) (string, error) { return "", errors.New("cannot load compiler") }
			case "missing-include":
				archive := testArchive(t, map[string]string{"bin/protoc": "incomplete"})
				server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { _, _ = writer.Write(archive) }))
				t.Cleanup(server.Close)
				compiler.baseURL = server.URL
				compiler.archive.sha256 = fileDigest(archive)
			}

			if err := compiler.install(context.Background()); err == nil {
				t.Fatal("invalid installation unexpectedly succeeded")
			}
			content, err := os.ReadFile(marker)
			if err != nil || string(content) != "preserved" {
				t.Fatal("failed install altered the previous directory")
			}
			if _, err := os.Stat(compiler.directory + ".install-lock"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed installation retained its lock")
			}
		})
	}
}

// TestConcurrentInstallersShareOnePublication protects separate parent build
// paths from downloading or replacing the same host tool simultaneously.
func TestConcurrentInstallersShareOnePublication(t *testing.T) {
	compiler, downloads, _ := fixtureToolchain(t)
	var workers sync.WaitGroup
	for range 6 {
		workers.Go(func() {
			if err := compiler.install(context.Background()); err != nil {
				t.Errorf("concurrent install: %v", err)
			}
		})
	}
	workers.Wait()
	if downloads.Load() != 1 {
		t.Fatalf("downloads = %d, want one serialized installation", downloads.Load())
	}
}

// TestInstallCancellationLeavesNoPublishedTool checks an in-flight cancelled
// download and its lock cleanup without relying on a timeout or network service.
func TestInstallCancellationLeavesNoPublishedTool(t *testing.T) {
	compiler, _, _ := fixtureToolchain(t)
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(started)
		<-request.Context().Done()
	}))
	defer server.Close()
	compiler.baseURL = server.URL
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- compiler.install(ctx) }()
	<-started
	cancel()

	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled install = %v", err)
	}
	if _, err := os.Stat(compiler.directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelled download published an installation")
	}
	if _, err := os.Stat(compiler.directory + ".install-lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelled installation retained its lock")
	}
}

// TestArchiveRejectsUnsafePaths covers both Unix and Windows path syntax,
// symlinks, and repeated entries before untrusted files can escape staging.
func TestArchiveRejectsUnsafePaths(t *testing.T) {
	for _, name := range []string{"../escape", "/absolute", "C:/absolute", "include/../../escape", "include\\escape", "include/link"} {
		t.Run(name, func(t *testing.T) {
			var content bytes.Buffer
			writer := zip.NewWriter(&content)
			header := &zip.FileHeader{Name: name}
			if name == "include/link" {
				header.SetMode(os.ModeSymlink | 0o777)
			}
			if _, err := writer.CreateHeader(header); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := unpackArchive(content.Bytes(), t.TempDir(), "protoc"); err == nil {
				t.Fatal("unsafe archive accepted")
			}
		})
	}
	var content bytes.Buffer
	writer := zip.NewWriter(&content)
	for range 2 {
		if _, err := writer.Create("bin/protoc"); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := unpackArchive(content.Bytes(), t.TempDir(), "protoc"); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate archive entry = %v", err)
	}
}

// TestExecutionIgnoresBrokenSystemCompiler uses actual child processes with a
// poisoned PATH and paths containing spaces, and verifies exit-code propagation.
func TestExecutionIgnoresBrokenSystemCompiler(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture requires /bin/sh; Windows is covered by cross-compilation and host selection tests")
	}
	compiler, err := newToolchain(filepath.Join(t.TempDir(), "sidecar with spaces"), runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(compiler.directory, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	localScript := "#!/bin/sh\nif [ \"$1\" = '--version' ]; then printf 'libprotoc 37.1\\n'; exit 0; fi\nprintf '%s\\n' \"$@\" > \"$PROTOC_TEST_ARGS\"\nexit \"${PROTOC_TEST_STATUS:-0}\"\n"
	if err := os.WriteFile(filepath.Join(bin, "protoc"), []byte(localScript), 0o755); err != nil {
		t.Fatal(err)
	}
	brokenBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(brokenBin, "protoc"), []byte("#!/bin/sh\nprintf broken > \"$PROTOC_TEST_SYSTEM\"\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	argumentsFile := filepath.Join(t.TempDir(), "arguments")
	systemMarker := filepath.Join(t.TempDir(), "system-executed")
	t.Setenv("PATH", brokenBin)
	t.Setenv("PROTOC_TEST_ARGS", argumentsFile)
	t.Setenv("PROTOC_TEST_SYSTEM", systemMarker)

	version, err := compilerOutputVersion(context.Background(), filepath.Join(bin, "protoc"))
	if err != nil || version != "libprotoc 37.1" {
		t.Fatalf("local version = %q, %v", version, err)
	}
	if err := compiler.execute(context.Background(), []string{"--descriptor_set_out=a path with spaces", "file.proto"}); err != nil {
		t.Fatal(err)
	}
	arguments, err := os.ReadFile(argumentsFile)
	if err != nil {
		t.Fatal(err)
	}
	want := "--proto_path=" + filepath.Join(compiler.directory, "include") + "\n--descriptor_set_out=a path with spaces\nfile.proto\n"
	if string(arguments) != want {
		t.Fatalf("arguments = %q, want %q", arguments, want)
	}
	if _, err := os.Stat(systemMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("system protoc was executed")
	}

	t.Setenv("PROTOC_TEST_STATUS", "23")
	var exitError *exec.ExitError
	if err := compiler.execute(context.Background(), nil); !errors.As(err, &exitError) || exitError.ExitCode() != 23 {
		t.Fatalf("compiler failure = %v, want exit code 23", err)
	}
}

// TestCachedGoPluginVersionGate checks actual executable execution: a cached old
// plugin must fail Task's status check even though its file is present.
func TestCachedGoPluginVersionGate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell executable fixture requires Unix; Windows path selection is separately covered")
	}
	root := filepath.Join(t.TempDir(), "sidecar with spaces")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(root, "bin", "protoc-gen-go")
	ctx := context.Background()
	if err := checkGoPlugin(ctx, root, "v1.36.12", compilerOutputVersion); err == nil {
		t.Fatal("missing plugin accepted")
	}
	for _, version := range []string{"v1.36.11", "v1.36.12"} {
		if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf 'protoc-gen-go "+version+"\\n'\n"), 0755); err != nil {
			t.Fatal(err)
		}
		err := checkGoPlugin(ctx, root, "v1.36.12", compilerOutputVersion)
		if (err == nil) != (version == "v1.36.12") {
			t.Fatalf("version %s: %v", version, err)
		}
	}
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nexit 7\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := checkGoPlugin(ctx, root, "v1.36.12", compilerOutputVersion); err == nil {
		t.Fatal("broken plugin accepted")
	}
}
