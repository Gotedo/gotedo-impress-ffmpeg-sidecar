package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

type dockerRunner interface {
	run(args ...string) (string, error)
}

type execDockerRunner struct{}

func (execDockerRunner) run(args ...string) (string, error) {
	command := exec.Command("docker", args...)
	output, err := command.CombinedOutput()
	return string(output), err
}

func main() {
	if len(os.Args) != 2 || strings.TrimSpace(os.Args[1]) == "" {
		fmt.Fprintln(os.Stderr, "usage: ensure_buildx_builder <builder-name>")
		os.Exit(2)
	}

	if err := ensureBuilder(execDockerRunner{}, os.Args[1], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func ensureBuilder(runner dockerRunner, name string, output io.Writer) error {
	daemonOutput, err := runner.run("info")
	if err != nil {
		return fmt.Errorf("Docker daemon is unavailable; refusing to alter Buildx builder %q: %s", name, commandFailure(daemonOutput, err))
	}

	if _, err := runner.run("buildx", "inspect", "--bootstrap", name); err == nil {
		return activateAndVerify(runner, name, output)
	}

	fmt.Fprintf(output, "Buildx builder %q is unhealthy; recreating it while preserving BuildKit state.\n", name)
	removeOutput, removeErr := runner.run("buildx", "rm", "--keep-state", name)
	createOutput, createErr := runner.run("buildx", "create", "--name", name, "--driver", "docker-container", "--use", "--bootstrap")
	if createErr != nil {
		return fmt.Errorf(
			"could not recreate Buildx builder %q (remove output: %s; create error: %s)",
			name,
			strings.TrimSpace(removeOutput),
			commandFailure(createOutput, createErr),
		)
	}
	if removeErr != nil {
		fmt.Fprintf(output, "Previous builder registration could not be removed cleanly; recreation succeeded: %s\n", commandFailure(removeOutput, removeErr))
	}

	return activateAndVerify(runner, name, output)
}

func activateAndVerify(runner dockerRunner, name string, output io.Writer) error {
	useOutput, err := runner.run("buildx", "use", name)
	if err != nil {
		return fmt.Errorf("could not select Buildx builder %q: %s", name, commandFailure(useOutput, err))
	}

	inspectOutput, err := runner.run("buildx", "inspect", "--bootstrap", name)
	if err != nil {
		return fmt.Errorf("Buildx builder %q did not become healthy: %s", name, commandFailure(inspectOutput, err))
	}

	fmt.Fprintf(output, "Buildx builder %q is healthy.\n", name)
	return nil
}

func commandFailure(output string, err error) string {
	trimmedOutput := strings.TrimSpace(output)
	if trimmedOutput == "" {
		return err.Error()
	}

	return fmt.Sprintf("%s: %s", err, trimmedOutput)
}
