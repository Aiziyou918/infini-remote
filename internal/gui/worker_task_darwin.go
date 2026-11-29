//go:build darwin && cgo

package gui

import (
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
)

func macWorkerService(endpoint string) (domain, label string) {
	hash := sha256.Sum256([]byte(endpoint))
	return fmt.Sprintf("gui/%d", os.Getuid()), fmt.Sprintf("com.infini-remote.gui.%x", hash[:8])
}

func macWorkerPlist(stateDir string) string {
	return filepath.Join(stateDir, "gui-worker.plist")
}

func macLaunchctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func bootstrapMacWorker(ctx context.Context, domain, target, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// launchd may still be retiring the previous job after bootout returns.
	for {
		err := macLaunchctl(ctx, "bootstrap", domain, path)
		if err == nil || macLaunchctl(ctx, "print", target) == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func macWorkerPlistData(label, executable, stateDir string) string {
	var plist strings.Builder
	plist.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
<key>Label</key>`)
	writeString := func(value string) {
		plist.WriteString("<string>")
		_ = xml.EscapeText(&plist, []byte(value))
		plist.WriteString("</string>\n")
	}
	writeString(label)
	plist.WriteString("<key>LimitLoadToSessionType</key><string>Aqua</string>\n")
	plist.WriteString("<key>ProgramArguments</key><array>\n")
	for _, arg := range []string{executable, "gui-worker", "--state-dir", stateDir, "--background"} {
		writeString(arg)
	}
	plist.WriteString("</array>\n</dict>\n</plist>\n")
	return plist.String()
}

func ConfigureWorkerTask(ctx context.Context, stateDir string, install bool) error {
	endpoint, err := platform.GUIWorkerEndpoint(stateDir)
	if err != nil {
		return err
	}
	domain, label := macWorkerService(endpoint)
	target := domain + "/" + label
	path := macWorkerPlist(stateDir)
	loaded := macLaunchctl(ctx, "print", target) == nil
	if !install {
		if loaded {
			if err := macLaunchctl(ctx, "bootout", target); err != nil {
				return err
			}
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}

	executable, err := os.Executable()
	if err != nil {
		return err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return fmt.Errorf("resolve GUI worker executable: %w", err)
	}
	if err := platform.EnsureStateDir(stateDir); err != nil {
		return err
	}
	file, err := os.CreateTemp(stateDir, ".gui-worker-*.plist")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(macWorkerPlistData(label, executable, stateDir))
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	if loaded {
		if err := macLaunchctl(ctx, "bootout", target); err != nil {
			return err
		}
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return bootstrapMacWorker(ctx, domain, target, path)
}

func workerLaunchStatus(ctx context.Context, endpoint string) string {
	domain, label := macWorkerService(endpoint)
	if macLaunchctl(ctx, "print", domain+"/"+label) == nil {
		return "on-demand macOS GUI worker is registered in the user's Aqua session"
	}
	return "run rwd gui-worker --install with the same state directory while the Mac user is logged into the desktop"
}

func launchAndDialWorker(ctx context.Context, ipc platform.LocalIPC, endpoint, stateDir string, refresh bool) (net.Conn, error) {
	domain, label := macWorkerService(endpoint)
	target := domain + "/" + label
	path := macWorkerPlist(stateDir)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New(workerLaunchStatus(ctx, endpoint))
		}
		return nil, err
	}
	if macLaunchctl(ctx, "print", target) != nil {
		if err := bootstrapMacWorker(ctx, domain, target, path); err != nil {
			return nil, err
		}
	}
	args := []string{"kickstart"}
	if refresh {
		args = append(args, "-k")
	}
	if err := macLaunchctl(ctx, append(args, target)...); err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for {
		conn, err := ipc.Dial(dialCtx, endpoint)
		if err == nil {
			return conn, nil
		}
		select {
		case <-dialCtx.Done():
			return nil, fmt.Errorf("macOS GUI worker did not start: %w (see gui-worker.log in the state directory)", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}
