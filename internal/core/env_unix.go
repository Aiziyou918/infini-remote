//go:build linux || darwin

package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

func newWorkspaceSetupCommand(ctx context.Context, shell, script string) *exec.Cmd {
	if shell == "" {
		shell = os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
	}
	command := fmt.Sprintf(`%s && printf '\n%s\n' && env -0`, script, envSentinel)
	return exec.CommandContext(ctx, shell, "-c", command)
}
