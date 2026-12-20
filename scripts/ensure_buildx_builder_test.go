package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

type commandResult struct {
	output string
	err    error
}

type fakeDockerRunner struct {
	results []commandResult
	calls   [][]string
}

func (runner *fakeDockerRunner) run(args ...string) (string, error) {
	runner.calls = append(runner.calls, append([]string(nil), args...))
	if len(runner.results) == 0 {
		return "", errors.New("unexpected docker command")
	}

	result := runner.results[0]
	runner.results = runner.results[1:]
	return result.output, result.err
}

func TestEnsureBuilderReusesHealthyWorker(t *testing.T) {
	runner := &fakeDockerRunner{results: []commandResult{{}, {}, {}, {}}}
	var output strings.Builder

	if err := ensureBuilder(runner, "ffmpeg-builder", &output); err != nil {
		t.Fatalf("ensureBuilder() error = %v", err)
	}

	wantCalls := [][]string{
		{"info"},
		{"buildx", "inspect", "--bootstrap", "ffmpeg-builder"},
		{"buildx", "use", "ffmpeg-builder"},
		{"buildx", "inspect", "--bootstrap", "ffmpeg-builder"},
	}
	if !reflect.DeepEqual(runner.calls, wantCalls) {
		t.Fatalf("docker calls = %#v, want %#v", runner.calls, wantCalls)
	}
	if !strings.Contains(output.String(), `Buildx builder "ffmpeg-builder" is healthy.`) {
		t.Fatalf("output = %q, want healthy builder message", output.String())
	}
}

func TestEnsureBuilderRecreatesUnhealthyWorkerPreservingState(t *testing.T) {
	runner := &fakeDockerRunner{results: []commandResult{
		{},
		{output: "worker unavailable", err: errors.New("broken worker")},
		{output: "ffmpeg-builder removed"},
		{output: "ffmpeg-builder"},
		{},
		{},
	}}
	var output strings.Builder

	if err := ensureBuilder(runner, "ffmpeg-builder", &output); err != nil {
		t.Fatalf("ensureBuilder() error = %v", err)
	}

	wantCalls := [][]string{
		{"info"},
		{"buildx", "inspect", "--bootstrap", "ffmpeg-builder"},
		{"buildx", "rm", "--keep-state", "ffmpeg-builder"},
		{"buildx", "create", "--name", "ffmpeg-builder", "--driver", "docker-container", "--use", "--bootstrap"},
		{"buildx", "use", "ffmpeg-builder"},
		{"buildx", "inspect", "--bootstrap", "ffmpeg-builder"},
	}
	if !reflect.DeepEqual(runner.calls, wantCalls) {
		t.Fatalf("docker calls = %#v, want %#v", runner.calls, wantCalls)
	}
	if !strings.Contains(output.String(), "preserving BuildKit state") {
		t.Fatalf("output = %q, want state-preserving recovery message", output.String())
	}
}

func TestEnsureBuilderRecreatesMissingRegistration(t *testing.T) {
	runner := &fakeDockerRunner{results: []commandResult{
		{},
		{output: "builder not found", err: errors.New("unknown builder")},
		{output: "builder not found", err: errors.New("unknown builder")},
		{output: "ffmpeg-builder"},
		{},
		{},
	}}
	var output strings.Builder

	if err := ensureBuilder(runner, "ffmpeg-builder", &output); err != nil {
		t.Fatalf("ensureBuilder() error = %v", err)
	}

	if !strings.Contains(output.String(), "unknown builder: builder not found") {
		t.Fatalf("output = %q, want missing-registration diagnostic", output.String())
	}
	if !strings.Contains(output.String(), `Buildx builder "ffmpeg-builder" is healthy.`) {
		t.Fatalf("output = %q, want healthy builder message", output.String())
	}
}

func TestEnsureBuilderDoesNotMutateWhenDockerIsUnavailable(t *testing.T) {
	runner := &fakeDockerRunner{results: []commandResult{{output: "cannot connect", err: errors.New("daemon unavailable")}}}
	var output strings.Builder

	err := ensureBuilder(runner, "ffmpeg-builder", &output)
	if err == nil || !strings.Contains(err.Error(), "refusing to alter Buildx builder") {
		t.Fatalf("ensureBuilder() error = %v, want daemon-unavailable refusal", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("docker calls = %#v, want only docker info", runner.calls)
	}
}

func TestEnsureBuilderReportsFailedRecovery(t *testing.T) {
	runner := &fakeDockerRunner{results: []commandResult{
		{},
		{err: errors.New("broken worker")},
		{output: "removed"},
		{output: "cannot bootstrap", err: errors.New("image pull failed")},
	}}
	var output strings.Builder

	err := ensureBuilder(runner, "ffmpeg-builder", &output)
	if err == nil || !strings.Contains(err.Error(), "image pull failed: cannot bootstrap") {
		t.Fatalf("ensureBuilder() error = %v, want bootstrap failure details", err)
	}
}
