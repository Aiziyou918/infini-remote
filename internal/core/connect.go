package core

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
)

// ConnectStdio implements `rwd connect --stdio`:
// Connects to the user's running `rwd serve` over user-private LocalIPC (auto-starting `rwd serve` if needed),
// then transparently bridges stdin/stdout to that LocalIPC connection (including handshake line + yamux bytes).
// All diagnostics are strictly written to stderr so stdout stays protocol-clean.
func ConnectStdio(ctx context.Context, stateDir string, in io.Reader, out io.Writer, errOut io.Writer) error {
	stateDir, err := platform.ResolveStateDir(stateDir)
	if err != nil {
		return err
	}
	ep, err := platform.ServeEndpoint(stateDir)
	if err != nil {
		return err
	}
	ipc := platform.NewLocalIPC()

	conn, err := dialOrStartServe(ctx, ipc, stateDir, ep, errOut)
	if err != nil {
		return err
	}
	defer conn.Close()

	done := make(chan struct{})
	// IPC -> stdout (handshake banner + yamux frames)
	go func() {
		defer close(done)
		_, _ = io.Copy(out, conn)
	}()

	// stdin -> IPC
	go func() {
		_, _ = io.Copy(conn, in)
		_ = conn.Close()
	}()

	// Once serve disconnects, exit the stdio connector even if the client is
	// still holding stdin open. This propagates serve shutdown to the client.
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func dialOrStartServe(ctx context.Context, ipc platform.LocalIPC, stateDir, ep string, errOut io.Writer) (net.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	conn, err := ipc.Dial(dctx, ep)
	cancel()
	if err == nil {
		return conn, nil
	}
	// A managed gateway must leave recovery to the independent runtime task.
	// A server spawned here would share the gateway's lifetime.
	if os.Getenv("RWD_CONNECT_ONLY") == "1" {
		return nil, fmt.Errorf("managed rwd serve unavailable: %w", err)
	}

	// Auto-spawn detached `rwd serve --state-dir <stateDir>`.
	if err := platform.EnsureStateDir(stateDir); err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve rwd executable: %w", err)
	}
	logPath := filepath.Join(stateDir, "serve.log")
	pid, breakaway, serr := platform.SpawnDetached(exe, []string{"serve", "--state-dir", stateDir}, nil, stateDir, logPath)
	if serr != nil {
		return nil, fmt.Errorf("auto-start rwd serve failed: %w", serr)
	}
	if errOut != nil {
		fmt.Fprintf(errOut, "[rwd] started rwd serve pid=%d breakaway=%v state=%s\n", pid, breakaway, stateDir)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tctx, tcancel := context.WithTimeout(ctx, 250*time.Millisecond)
		c, derr := ipc.Dial(tctx, ep)
		tcancel()
		if derr == nil {
			return c, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(60 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("timed out connecting to rwd serve at %s (check %s)", ep, logPath)
}
