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
	}, nil
}

func (u *unixLocalIPC) Dial(ctx context.Context, endpoint string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", endpoint)
	if err != nil {
		return nil, err
	}
	uid, err := verifyUnixPeerUID(conn.(*net.UnixConn))
	if err != nil || uid != uint32(os.Getuid()) {
		_ = conn.Close()
		return nil, fmt.Errorf("could not verify the IPC server user: %w", os.ErrPermission)
	}
	return conn, nil
}

func LockServe(stateDir string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(stateDir, "serve.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrServeLockBusy
		}
		return nil, fmt.Errorf("lock serve state: %w", err)
	}
	return file, nil
}

func EnsureStateDir(stateDir string) error {
	return os.MkdirAll(stateDir, 0700)
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("mkdir private ipc dir %s: %w", dir, err)
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open private ipc dir %s: %w", dir, err)
	}
	file := os.NewFile(uintptr(fd), dir)
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return err
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		if int(sys.Uid) != os.Getuid() {
			return fmt.Errorf("ipc dir %s owned by uid %d, expected %d", dir, sys.Uid, os.Getuid())
		}
	}
	// macOS can protect its per-user temp directory from chmod even when it is already private.
	if st.Mode() != os.ModeDir|0700 {
		if err := file.Chmod(0700); err != nil {
			return fmt.Errorf("chmod 0700 %s: %w", dir, err)
		}
	}
	return nil
}

type peerVerifiedUnixListener struct {
	net.Listener
	expectedUID uint32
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
