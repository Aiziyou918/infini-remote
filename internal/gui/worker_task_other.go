//go:build !windows && (!darwin || !cgo)

package gui

import (
	"context"
	"fmt"
	"net"

	"github.com/infini-remote/infini-remote/internal/platform"
)

func ConfigureWorkerTask(context.Context, string, bool) error {
	return fmt.Errorf("on-demand GUI worker registration is available on Windows")
}

func workerLaunchStatus(context.Context, string) string {
	return "on-demand GUI worker launch is available on Windows"
}

func launchAndDialWorker(_ context.Context, _ platform.LocalIPC, _, _ string, _ bool) (net.Conn, error) {
	return nil, fmt.Errorf("on-demand GUI worker launch is available on Windows")
}
