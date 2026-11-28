//go:build windows

package platform

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/user"
	"runtime"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

var (
	advapi32DLL                 = windows.NewLazySystemDLL("advapi32.dll")
	procImpersonateNamedPipe    = advapi32DLL.NewProc("ImpersonateNamedPipeClient")
	procRevertToSelf            = advapi32DLL.NewProc("RevertToSelf")
)

func CurrentUserIdentity() (UserIdentity, error) {
	token := windows.GetCurrentProcessToken()
	tu, err := token.GetTokenUser()
	if err != nil {
		u, uerr := user.Current()
		if uerr != nil {
			return UserIdentity{}, fmt.Errorf("resolve current user: %w", err)
		}
		return UserIdentity{
			Username: u.Username,
			UserID:   u.Uid,
			HomeDir:  u.HomeDir,
		}, nil
	}
	sidStr := tu.User.Sid.String()
	home, _ := os.UserHomeDir()
	username := os.Getenv("USERNAME")
	if u, uerr := user.Current(); uerr == nil {
		username = u.Username
		if u.HomeDir != "" {
			home = u.HomeDir
		}
	}
	return UserIdentity{
		Username: username,
		UserID:   sidStr,
		HomeDir:  home,
	}, nil
}

type winLocalIPC struct{}

func NewLocalIPC() LocalIPC {
	return &winLocalIPC{}
}

// Listen creates a Windows Named Pipe with a protected DACL granting access strictly to the current user SID.
// Because access is keyed to the user SID, the same user can connect across Session 0 (SSH) and Session 1 (interactive desktop),
// while any other local user is rejected by the Windows kernel.
func (w *winLocalIPC) Listen(endpoint string) (net.Listener, error) {
	id, err := CurrentUserIdentity()
	if err != nil {
		return nil, err
	}
	// Protected DACL ("P"): disables inheritance, grants Generic All strictly to current user's SID.
	sddl := fmt.Sprintf("D:P(A;;GA;;;%s)", id.UserID)
	ln, err := winio.ListenPipe(endpoint, &winio.PipeConfig{
		SecurityDescriptor: sddl,
		MessageMode:        false,
		InputBufferSize:    65536,
		OutputBufferSize:   65536,
	})
	if err != nil {
		return nil, fmt.Errorf("listen named pipe %s: %w", endpoint, err)
	}
	return &peerVerifiedWinListener{
		Listener:    ln,
		expectedSID: id.UserID,
	}, nil
}

func (w *winLocalIPC) Dial(ctx context.Context, endpoint string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, endpoint)
}

type peerVerifiedWinListener struct {
	net.Listener
	expectedSID string
}

type fdProvider interface {
	Fd() uintptr
}

func (l *peerVerifiedWinListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		// If the pipe conn exposes an OS handle, also double-check peer SID via ImpersonateNamedPipeClient.
		// Note: the kernel DACL D:P(A;;GA;;;<USER_SID>) already enforces SID access control before Accept returns.
		if fdp, ok := conn.(fdProvider); ok {
			peerSID, verr := verifyWinPipePeerSID(windows.Handle(fdp.Fd()))
			if verr == nil && peerSID != "" && peerSID != l.expectedSID {
				_ = conn.Close()
				continue
			}
		}
		return conn, nil
	}
}

func verifyWinPipePeerSID(pipeHandle windows.Handle) (string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	r1, _, e1 := procImpersonateNamedPipe.Call(uintptr(pipeHandle))
	if r1 == 0 {
		return "", e1
	}
	defer procRevertToSelf.Call()

	var tok windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &tok); err != nil {
		return "", err
	}
	defer tok.Close()

	tu, err := tok.GetTokenUser()
	if err != nil {
		return "", err
	}
	return tu.User.Sid.String(), nil
}
