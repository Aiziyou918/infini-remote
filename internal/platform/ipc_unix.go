//go:build linux || darwin

package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func CurrentUserIdentity() (UserIdentity, error) {
	uid := os.Getuid()
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		home, _ := os.UserHomeDir()
		return UserIdentity{
			Username: os.Getenv("USER"),
			UserID:   strconv.Itoa(uid),
			HomeDir:  home,
		}, nil
	}
	return UserIdentity{
		Username: u.Username,
		UserID:   u.Uid,
		HomeDir:  u.HomeDir,
	}, nil
}

type unixLocalIPC struct{}

func NewLocalIPC() LocalIPC {
	return &unixLocalIPC{}
}

func (u *unixLocalIPC) Listen(endpoint string) (net.Listener, error) {
	dir := filepath.Dir(endpoint)
	if err := ensurePrivateDir(dir); err != nil {
		return nil, err
	}

	// Check if an existing socket is alive before removing a stale socket file.
	if _, err := os.Lstat(endpoint); err == nil {
		dialer := net.Dialer{Timeout: 200 * time.Millisecond}
		conn, derr := dialer.Dial("unix", endpoint)
		if derr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("ipc endpoint already active: %s", endpoint)
		}
		if rerr := os.Remove(endpoint); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return nil, fmt.Errorf("remove stale socket %s: %w", endpoint, rerr)
		}
	}

	ln, err := net.Listen("unix", endpoint)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(endpoint, 0600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod socket 0600: %w", err)
	}
	return &peerVerifiedUnixListener{
		Listener:    ln,
		expectedUID: uint32(os.Getuid()),
		socketPath:  endpoint,
	}, nil
}

func (u *unixLocalIPC) Dial(ctx context.Context, endpoint string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", endpoint)
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("mkdir private ipc dir %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return fmt.Errorf("chmod 0700 %s: %w", dir, err)
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symlink ipc dir: %s", dir)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		if int(sys.Uid) != os.Getuid() {
			return fmt.Errorf("ipc dir %s owned by uid %d, expected %d", dir, sys.Uid, os.Getuid())
		}
	}
	return nil
}

type peerVerifiedUnixListener struct {
	net.Listener
	expectedUID uint32
	socketPath  string
}

func (l *peerVerifiedUnixListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		unixConn, ok := conn.(*net.UnixConn)
		if !ok {
			_ = conn.Close()
			continue
		}
		uid, err := verifyUnixPeerUID(unixConn)
		if err != nil || uid != l.expectedUID {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}

func (l *peerVerifiedUnixListener) Close() error {
	err := l.Listener.Close()
	_ = os.Remove(l.socketPath)
	return err
}
