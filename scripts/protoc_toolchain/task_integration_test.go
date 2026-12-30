package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type taskGoInvocation struct {
	Args []string `json:"args"`
	OS   string   `json:"os"`
	Arch string   `json:"arch"`
	CGO  string   `json:"cgo"`
	CC   string   `json:"cc"`
	CXX  string   `json:"cxx"`
}

// TestMain lets a copy of this native test binary audit Go invocations in PATH.
// Only network plugin installs are simulated; helper go run uses the real Go
// compiler, reproducing an exec-format failure if a target environment leaks.
func TestMain(m *testing.M) {
	if os.Getenv("IMPRESS_PROTOC_TASK_GO_PROXY") == "1" {
		if err := runTaskGoProxy(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runTaskGoProxy(args []string) error {
	invocation := taskGoInvocation{args, os.Getenv("GOOS"), os.Getenv("GOARCH"), os.Getenv("CGO_ENABLED"), os.Getenv("CC"), os.Getenv("CXX")}
	encoded, err := json.Marshal(invocation)
	if err != nil {
		return err
	}
	audit, err := os.OpenFile(os.Getenv("IMPRESS_PROTOC_TASK_AUDIT"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	_, err = audit.Write(append(encoded, '\n'))
	_ = audit.Close()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return fmt.Errorf("Go proxy requires an operation")
	}

	if args[0] == "install" {
		// Avoid network access and tool-version drift in this environment test.
		name := filepath.Base(strings.Split(args[len(args)-1], "@")[0])
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		return os.WriteFile(filepath.Join(os.Getenv("GOBIN"), name), []byte("plugin fixture"), 0755)
	}

	command := exec.Command(os.Getenv("IMPRESS_PROTOC_TASK_REAL_GO"), args...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	return command.Run()
}

// TestTaskHostToolsIgnoreInheritedWindowsTarget exercises the actual sidecar
// Taskfile through an including parent, with the same target pollution as a
// release. Cold status/install paths and cached generation must both work, and
// the downstream build must retain its original target and compiler settings.
func TestTaskHostToolsIgnoreInheritedWindowsTarget(t *testing.T) {
	task, err := exec.LookPath("task")
	if err != nil {
		t.Skip("Task CLI is required for the inherited-environment integration test")
	}
	taskfile, err := os.ReadFile(filepath.Join("..", "..", "Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	extension := ""
	if runtime.GOOS == "windows" {
		extension = ".exe"
	}
	realGo := filepath.Join(runtime.GOROOT(), "bin", "go"+extension)

	for _, targetArch := range []string{"amd64", "arm64"} {
		t.Run(targetArch, func(t *testing.T) {
			root := t.TempDir()
			sidecar := filepath.Join(root, "sidecar with spaces")
			proxyDir := filepath.Join(root, "proxy")
			files := map[string][]byte{
				filepath.Join(sidecar, "Taskfile.yml"):                           taskfile,
				filepath.Join(sidecar, "go.mod"):                                 []byte("module hostfixture\n\ngo 1.25.4\n"),
				filepath.Join(sidecar, "proto", "stream.proto"):                  []byte("syntax = \"proto3\";\n"),
				filepath.Join(sidecar, "scripts", "protoc_toolchain", "main.go"): []byte(taskHelperFixture),
				filepath.Join(proxyDir, "go"+extension):                          proxy,
			}
			for name, contents := range files {
				if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(name, contents, 0755); err != nil {
					t.Fatal(err)
				}
			}
			parent := fmt.Sprintf(`version: '3'
env:
  GOOS: windows
  GOARCH: %s
  CGO_ENABLED: '1'
  CC: target-only-c-compiler
  CXX: target-only-cxx-compiler
includes:
  sidecar:
    taskfile: '%s'
    dir: '%s'
tasks:
  regression:
    cmds:
      - task: sidecar:generate:proto
      - go env GOOS GOARCH CGO_ENABLED CC CXX > '%s'
`, targetArch, filepath.ToSlash(filepath.Join(sidecar, "Taskfile.yml")), filepath.ToSlash(sidecar), filepath.ToSlash(filepath.Join(root, "target.txt")))
			parentPath := filepath.Join(root, "Taskfile.yml")
			if err := os.WriteFile(parentPath, []byte(parent), 0600); err != nil {
				t.Fatal(err)
			}
			auditPath := filepath.Join(root, "go-invocations.jsonl")
			environment := append(os.Environ(),
				"PATH="+proxyDir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GOOS=windows", "GOARCH="+targetArch, "CGO_ENABLED=1",
				"CC=target-only-c-compiler", "CXX=target-only-cxx-compiler",
				"GOTOOLCHAIN=local", "GOPROXY=off", "GORACE=atexit_sleep_ms=0",
				"IMPRESS_PROTOC_TASK_GO_PROXY=1", "IMPRESS_PROTOC_TASK_REAL_GO="+realGo,
				"IMPRESS_PROTOC_TASK_AUDIT="+auditPath)

			// The second process uses the first process's healthy compiler/plugins.
			for attempt := 0; attempt < 2; attempt++ {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
				command := exec.CommandContext(ctx, task, "--taskfile", parentPath, "regression")
				command.Dir, command.Env = root, environment
				output, err := command.CombinedOutput()
				cancel()
				if err != nil {
					t.Fatalf("Task attempt %d: %v\n%s", attempt, err, output)
				}
			}
			target, err := os.ReadFile(filepath.Join(root, "target.txt"))
			if err != nil || strings.Join(strings.Fields(string(target)), " ") != "windows "+targetArch+" 1 target-only-c-compiler target-only-cxx-compiler" {
				t.Fatalf("host tools changed the downstream target: %s, %v", target, err)
			}
			data, err := os.ReadFile(auditPath)
			if err != nil {
				t.Fatal(err)
			}
			installs, helpers := 0, map[string]bool{}
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var call taskGoInvocation
				if err := json.Unmarshal([]byte(line), &call); err != nil {
					t.Fatal(err)
				}
				if call.Args[0] == "env" {
					continue // Host discovery and the downstream target probe.
				}
				if call.OS != runtime.GOOS || call.Arch != runtime.GOARCH || call.CGO != "0" || call.CC != "" || call.CXX != "" {
					t.Fatalf("host command inherited target settings: %+v", call)
				}
				if call.Args[0] == "install" {
					installs++
				}
				if call.Args[0] == "run" && len(call.Args) > 2 {
					helpers[call.Args[2]] = true
				}
			}
			if installs != 2 || !helpers["check"] || !helpers["install"] || !helpers["check-go-plugin"] || !helpers["run"] {
				t.Fatalf("cold/cached paths not exercised: installs=%d helpers=%v", installs, helpers)
			}
		})
	}
}

// The helper fixture avoids downloads while still being compiled and executed
// by real Go for every Task helper command. Existing tests cover the installer.
const taskHelperFixture = `package main
import ("fmt"; "os"; "path/filepath"; "runtime"; "strings")
func main() {
 if err := run(); err != nil { fmt.Fprintln(os.Stderr, err); os.Exit(1) }
}
func run() error {
 root := os.Args[2]
 suffix := ""
 if runtime.GOOS == "windows" { suffix = ".exe" }
 switch os.Args[1] {
 case "check":
  _, err := os.Stat(filepath.Join(root, "compiler.ready")); return err
 case "install":
  return os.WriteFile(filepath.Join(root, "compiler.ready"), []byte("ready"), 0600)
 case "check-go-plugin":
  _, err := os.Stat(filepath.Join(root, "bin", "protoc-gen-go"+suffix)); return err
 case "run":
  for _, arg := range os.Args[3:] {
   if strings.HasPrefix(arg, "--plugin=") {
    parts := strings.SplitN(arg, "=", 3)
    if len(parts) != 3 { return fmt.Errorf("invalid plugin argument") }
    if _, err := os.Stat(parts[2]); err != nil { return err }
   }
  }
  for _, name := range []string{"stream.pb.go", "stream_grpc.pb.go"} {
   if err := os.WriteFile(filepath.Join(root, "proto", name), []byte("package proto\n"), 0600); err != nil { return err }
  }
  return nil
 }
 return fmt.Errorf("unknown fixture operation")
}
`
