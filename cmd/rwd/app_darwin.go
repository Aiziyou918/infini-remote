//go:build darwin && cgo

package main

import (
	"context"
	"time"

	"github.com/infini-remote/infini-remote/internal/gui"
	"github.com/infini-remote/infini-remote/internal/platform"
)

// Finder launches the bundle without a subcommand. All explicit commands,
// including a launchd gui-worker invocation, keep their normal CLI behavior.
func runMacApp() bool {
	if !gui.IsMacApp() {
		return false
	}
	dir, err := platform.ResolveStateDir("")
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		var started bool
		started, err = gui.StartRegisteredMacApp(ctx, dir)
		cancel()
		if err == nil && !started {
			err = cmdGUIWorker([]string{"--state-dir", dir, "--desktop-mode", "isolated"})
		}
	}
	if err != nil {
		gui.ShowMacAppError(err)
	}
	return true
}
