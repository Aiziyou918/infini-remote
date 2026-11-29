//go:build linux || darwin

package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

func newWorkspaceSetupCommand(ctx context.Context, shell, script string) *exec.Cmd {
	if shell == "" {
		shell = os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
	}
	printEnv := "command env -0"
	if runtime.GOOS == "darwin" {
		printEnv = `if /usr/bin/env -0 >/dev/null 2>&1; then /usr/bin/env -0; else /usr/bin/perl -e 'foreach (keys %ENV) { print "$_=$ENV{$_}\0"; }'; fi`
	}
	command := fmt.Sprintf(`%s && printf '\n%s\n' && %s`, script, envSentinel, printEnv)
	return exec.CommandContext(ctx, shell, "-c", command)
}
