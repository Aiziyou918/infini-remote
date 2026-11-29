package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func newWorkspaceSetupCommand(ctx context.Context, shell, script string) *exec.Cmd {
	if shell == "" {
		shell = os.Getenv("COMSPEC")
		if shell == "" {
			shell = "cmd.exe"
		}
	}
	switch strings.TrimSuffix(strings.ToLower(filepath.Base(shell)), ".exe") {
	case "cmd":
		command := exec.CommandContext(ctx, shell)
		command.SysProcAttr = &syscall.SysProcAttr{CmdLine: fmt.Sprintf(`"%s" /d /s /c "(%s) && echo %s && set"`, shell, script, envSentinel)}
		return command
	case "powershell", "pwsh":
		command := fmt.Sprintf("$ErrorActionPreference = 'Stop'\n%s\nif (-not $?) { exit 1 }\n"+
			"[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)\n"+
			"[Console]::WriteLine('%s')\n"+
			"foreach ($entry in [Environment]::GetEnvironmentVariables().GetEnumerator()) { [Console]::Write($entry.Key + '=' + $entry.Value + [char]0) }",
			script, envSentinel)
		return exec.CommandContext(ctx, shell, "-NoProfile", "-NonInteractive", "-Command", command)
	default:
		command := fmt.Sprintf(`%s && printf '\n%s\n' && env -0`, script, envSentinel)
		return exec.CommandContext(ctx, shell, "-c", command)
	}
}
