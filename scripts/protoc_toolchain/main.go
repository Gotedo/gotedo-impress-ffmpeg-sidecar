// Command protoc_toolchain installs and runs the sidecar's pinned, host-native
// compiler without using a system protobuf or its shared-library dependencies.
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// compilerVersion matches the compiler recorded in the checked-in Go stubs.
const compilerVersion = "37.1"

const releaseURL = "https://github.com/protocolbuffers/protobuf/releases/download/v" + compilerVersion

// archiveLimit bounds downloads; expandedLimit separately bounds ZIP contents.
const archiveLimit = 64 << 20
const expandedLimit = 128 << 20

// compilerArchive pins the upstream release asset and its published SHA-256.
type compilerArchive struct {
	name   string
	sha256 string
}

// compilerArchives comes from the official v37.1 release asset digests. Windows
// ARM64 uses the upstream x64 compiler through Windows' supported x64 emulation;
// protobuf does not publish a native Windows ARM64 compiler for this release.
var compilerArchives = map[string]compilerArchive{
	"darwin/arm64":  {"protoc-37.1-osx-aarch_64.zip", "54960dc0dd71d714d653ec2050bd3f3b0e8393f4c3f174dffc89445e5cee601f"},
	"darwin/amd64":  {"protoc-37.1-osx-x86_64.zip", "47eb86a5ea0eed207916b81534774ab046036a66c2678cc3c2310c41cda9c2ed"},
	"linux/arm64":   {"protoc-37.1-linux-aarch_64.zip", "9a7af4dd2e1fbfd72d84cf8c98733198d0aae28966871e57dca5e90236cc7462"},
	"linux/amd64":   {"protoc-37.1-linux-x86_64.zip", "46f17ec11a31c78aee697c1e588924b8a3c85d72ffbd10690f6b617a331e4bd8"},
	"windows/amd64": {"protoc-37.1-win64.zip", "45c8ba4bd45cee831504da9a1bd410e5c50e3a48bf658553de5586071e7640c0"},
	"windows/arm64": {"protoc-37.1-win64.zip", "45c8ba4bd45cee831504da9a1bd410e5c50e3a48bf658553de5586071e7640c0"},
}

// installationReceipt records verified extracted files so a damaged compiler or
// missing standard include triggers repair instead of passing a file-exists gate.
type installationReceipt struct {
	ArchiveSHA256 string            `json:"archive_sha256"`
	Files         map[string]string `json:"files"`
}

// toolchain owns one versioned installation for the build host, independently
// of GOOS/GOARCH values used for the sidecar's eventual compilation target.
type toolchain struct {
	directory  string
	executable string
	archive    compilerArchive
	baseURL    string
	client     *http.Client
	version    func(context.Context, string) (string, error)
}

// main preserves cancellation and compiler exit codes across the Task wrapper.
func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			os.Exit(exitError.ExitCode())
		}
		os.Exit(1)
	}
}

// run dispatches installation, offline validation, or execution of the local
// compiler. All commands require the owning sidecar directory explicitly.
func run(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New("usage: protoc_toolchain install|check|run <sidecar-directory> [compiler arguments]")
	}
	if args[0] == "check-go-plugin" {
		if len(args) != 3 {
			return errors.New("usage: protoc_toolchain check-go-plugin <sidecar-directory> <version>")
		}
		return checkGoPlugin(ctx, args[1], args[2], compilerOutputVersion)
	}
	compiler, err := newToolchain(args[1], runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}

	switch args[0] {
	case "install":
		return compiler.install(ctx)
	case "check":
		return compiler.check(ctx, compiler.directory)
	case "run":
		if err := compiler.check(ctx, compiler.directory); err != nil {
			return fmt.Errorf("local protoc is unavailable; run the sidecar install:protoc task: %w", err)
		}
		return compiler.execute(ctx, args[2:])
	default:
		return fmt.Errorf("unknown protoc_toolchain command %q", args[0])
	}
}

// newToolchain selects an allowlisted host artifact, never a target artifact or
// a PATH executable. Unsupported hosts fail before downloading or writing files.
func newToolchain(root, hostOS, hostArch string) (*toolchain, error) {
	archive, ok := compilerArchives[hostOS+"/"+hostArch]
	if !ok {
		return nil, fmt.Errorf("no pinned protoc compiler for host %s/%s", hostOS, hostArch)
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	executable := "protoc"
	if hostOS == "windows" {
		executable += ".exe"
	}

	return &toolchain{
		directory:  filepath.Join(absoluteRoot, "bin", "protoc", compilerVersion, hostOS+"-"+hostArch),
		executable: executable,
		archive:    archive,
		baseURL:    releaseURL,
		client:     &http.Client{Timeout: 2 * time.Minute},
		version:    compilerOutputVersion,
	}, nil
}

// compilerOutputVersion checks that the actual executable can load and run,
// including its runtime dependencies; its short timeout bounds a broken tool.
func compilerOutputVersion(ctx context.Context, executable string) (string, error) {
	versionContext, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(versionContext, executable, "--version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("execute local protoc: %w: %s", err, strings.TrimSpace(string(output)))
	}

	return strings.TrimSpace(string(output)), nil
}

// check validates the installation entirely offline, including every recorded
// file and the real compiler version. It never falls back to a system compiler.
func (compiler *toolchain) check(ctx context.Context, directory string) error {
	encoded, err := os.ReadFile(filepath.Join(directory, "installation.json"))
	if err != nil {
		return err
	}
	var receipt installationReceipt
	if err := json.Unmarshal(encoded, &receipt); err != nil {
		return err
	}
	if receipt.ArchiveSHA256 != compiler.archive.sha256 {
		return errors.New("local protoc receipt does not match the pinned archive")
	}
	for _, required := range []string{"bin/" + compiler.executable, "include/google/protobuf/descriptor.proto"} {
		if _, ok := receipt.Files[required]; !ok {
			return fmt.Errorf("local protoc receipt omits %s", required)
		}
	}
	for name, expected := range receipt.Files {
		if !safeArchivePath(name) {
			return fmt.Errorf("invalid local protoc receipt path %q", name)
		}
		filename := filepath.Join(directory, filepath.FromSlash(name))
		info, err := os.Lstat(filename)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("local protoc file %s is missing or not regular", name)
		}
		content, err := os.ReadFile(filename)
		if err != nil {
			return err
		}
		if fileDigest(content) != expected {
			return fmt.Errorf("local protoc file %s failed its integrity check", name)
		}
	}
	version, err := compiler.version(ctx, filepath.Join(directory, "bin", compiler.executable))
	if err != nil {
		return err
	}
	if version != "libprotoc "+compilerVersion && version != "libprotoc 7."+compilerVersion {
		return fmt.Errorf("local protoc version %q does not match %s", version, compilerVersion)
	}

	return nil
}

// install serializes cooperating installers, reuses a healthy cached tool, and
// validates a staging directory before replacing a broken local installation.
func (compiler *toolchain) install(ctx context.Context) error {
	if compiler.check(ctx, compiler.directory) == nil {
		return nil
	}
	parent := filepath.Dir(compiler.directory)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	lock := compiler.directory + ".install-lock"
	lockContext, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	for {
		err := os.Mkdir(lock, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		select {
		case <-lockContext.Done():
			return fmt.Errorf("waiting for protoc installation lock %s; if an installer was interrupted, remove this directory after it has stopped: %w", lock, lockContext.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer os.Remove(lock)
	if compiler.check(ctx, compiler.directory) == nil {
		return nil
	}

	staging, err := os.MkdirTemp(parent, ".protoc-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	archive, err := compiler.download(ctx)
	if err != nil {
		return err
	}
	files, err := unpackArchive(archive, staging, compiler.executable)
	if err != nil {
		return err
	}
	receipt, err := json.Marshal(installationReceipt{ArchiveSHA256: compiler.archive.sha256, Files: files})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(staging, "installation.json"), receipt, 0o644); err != nil {
		return err
	}
	if err := compiler.check(ctx, staging); err != nil {
		return fmt.Errorf("downloaded protoc is unusable: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Keep the old installation until publication succeeds, including on Windows
	// where renaming over an existing nonempty directory is unsupported.
	previous := staging + ".previous"
	if err := os.Rename(compiler.directory, previous); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(staging, compiler.directory); err != nil {
		if rollbackErr := os.Rename(previous, compiler.directory); rollbackErr != nil && !errors.Is(rollbackErr, fs.ErrNotExist) {
			return fmt.Errorf("publish protoc: %w; restore previous installation: %v", err, rollbackErr)
		}
		return err
	}
	defer os.RemoveAll(previous)
	fmt.Printf("Installed sidecar protoc %s at %s\n", compilerVersion, compiler.directory)

	return nil
}

// download accepts only a successful bounded response matching the pinned
// official asset digest. Failed downloads never alter the current installation.
func (compiler *toolchain) download(ctx context.Context) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, compiler.baseURL+"/"+compiler.archive.name, nil)
	if err != nil {
		return nil, err
	}
	response, err := compiler.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download protoc archive: HTTP %d", response.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, archiveLimit+1))
	if err != nil {
		return nil, err
	}
	if len(content) > archiveLimit {
		return nil, errors.New("protoc archive exceeds download size limit")
	}
	if fileDigest(content) != compiler.archive.sha256 {
		return nil, errors.New("protoc archive SHA-256 does not match the pinned release")
	}

	return content, nil
}

// safeArchivePath rejects traversal and platform-specific absolute path forms
// before any archive or receipt path is joined to an installation directory.
func safeArchivePath(name string) bool {
	return fs.ValidPath(name) && !strings.ContainsAny(name, "\\:") && name == path.Clean(name)
}

// unpackArchive extracts only the compiler and its standard includes. It rejects
// unsafe entries, duplicates, links, oversized expansion, and incomplete assets.
func unpackArchive(content []byte, directory, executable string) (map[string]string, error) {
	reader, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		return nil, err
	}
	files := make(map[string]string)
	var expanded uint64
	for _, entry := range reader.File {
		name := strings.TrimSuffix(entry.Name, "/")
		if !safeArchivePath(name) || (!entry.FileInfo().IsDir() && !entry.Mode().IsRegular()) {
			return nil, fmt.Errorf("unsafe protoc archive entry %q", entry.Name)
		}
		if entry.FileInfo().IsDir() {
			continue
		}
		if name != "bin/"+executable && !strings.HasPrefix(name, "include/") {
			continue
		}
		if _, exists := files[name]; exists {
			return nil, fmt.Errorf("duplicate protoc archive entry %q", name)
		}
		if entry.UncompressedSize64 > expandedLimit || expanded > expandedLimit-entry.UncompressedSize64 {
			return nil, errors.New("protoc archive exceeds expanded size limit")
		}
		expanded += entry.UncompressedSize64
		stream, err := entry.Open()
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(stream, expandedLimit+1))
		closeErr := stream.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if uint64(len(data)) != entry.UncompressedSize64 {
			return nil, errors.New("protoc archive entry size does not match its metadata")
		}
		filename := filepath.Join(directory, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
			return nil, err
		}
		mode := fs.FileMode(0o644)
		if name == "bin/"+executable {
			mode = 0o755
		}
		if err := os.WriteFile(filename, data, mode); err != nil {
			return nil, err
		}
		files[name] = fileDigest(data)
	}
	for _, required := range []string{"bin/" + executable, "include/google/protobuf/descriptor.proto"} {
		if _, exists := files[required]; !exists {
			return nil, fmt.Errorf("protoc archive omits %s", required)
		}
	}

	return files, nil
}

// fileDigest returns the exact content hash used for release and cache checks.
func fileDigest(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

// execute invokes the absolute managed compiler with its matching standard
// includes, preserving the caller's arguments, streams, and nonzero exit status.
func (compiler *toolchain) execute(ctx context.Context, args []string) error {
	arguments := append([]string{"--proto_path=" + filepath.Join(compiler.directory, "include")}, args...)
	command := exec.CommandContext(ctx, filepath.Join(compiler.directory, "bin", compiler.executable), arguments...)
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr

	return command.Run()
}

// checkGoPlugin rejects stale cached generators even when their binary exists.
// The compiler and plugin both run on the host, never on the cross-build target.
func checkGoPlugin(ctx context.Context, root, expected string, version func(context.Context, string) (string, error)) error {
	executable := "protoc-gen-go"
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	output, err := version(ctx, filepath.Join(root, "bin", executable))
	if err != nil {
		return err
	}
	if output != "protoc-gen-go "+expected {
		return fmt.Errorf("cached Go generator %q does not match %s", output, expected)
	}
	return nil
}
