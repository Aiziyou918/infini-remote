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

func macWorkerExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(executable)
}

func registeredMacWorkerExecutable(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/libexec/PlistBuddy", "-c", "Print :ProgramArguments:0", path).Output()
	if err != nil {
		return "", err
	}
	executable := strings.TrimRight(string(out), "\r\n")
	if !filepath.IsAbs(executable) {
		return "", fmt.Errorf("invalid registered macOS GUI worker path %q", executable)
	}
	return filepath.Clean(executable), nil
}

func macWorkerIsAppExecutable(executable string) bool {
	macOS := filepath.Dir(executable)
	contents := filepath.Dir(macOS)
	return filepath.Base(macOS) == "MacOS" && filepath.Base(contents) == "Contents" &&
		strings.EqualFold(filepath.Ext(filepath.Dir(contents)), ".app")
}

func validateWorkerRefresh(ctx context.Context, stateDir string) error {
	path := macWorkerPlist(stateDir)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	_, _, err := macWorkerUpdatePaths(ctx, path)
	return err
}

func macWorkerUpdatePaths(ctx context.Context, path string) (string, string, error) {
	registered, err := registeredMacWorkerExecutable(ctx, path)
	if err != nil {
		return "", "", fmt.Errorf("read macOS GUI worker registration: %w", err)
	}
	desired, err := macWorkerExecutable()
	if err != nil {
		return "", "", fmt.Errorf("resolve macOS GUI worker executable: %w", err)
	}
	if registered != desired && macWorkerIsAppExecutable(registered) {
		return "", "", fmt.Errorf("the macOS GUI worker is registered for %s; update and connect through that App to keep its desktop permissions", registered)
	}
	return registered, desired, nil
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
	for _, arg := range []string{executable, "gui-worker", "--state-dir", stateDir, "--desktop-mode", macDesktopMode(), "--background"} {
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

	executable, err := macWorkerExecutable()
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

func workerLaunchStatus(ctx context.Context, endpoint, stateDir string) string {
	domain, label := macWorkerService(endpoint)
	path := macWorkerPlist(stateDir)
	if executable, err := registeredMacWorkerExecutable(ctx, path); err == nil {
		if macLaunchctl(ctx, "print", domain+"/"+label) == nil {
			return "on-demand macOS GUI worker is registered in the user's Aqua session for " + executable
		}
		return "on-demand macOS GUI worker is configured for " + executable + " and will load in the user's Aqua session"
	}
	return "run rwd gui-worker --install with the same state directory while the Mac user is logged into the desktop"
}

func launchAndDialWorker(ctx context.Context, ipc platform.LocalIPC, endpoint, stateDir string, refresh bool) (net.Conn, error) {
	domain, label := macWorkerService(endpoint)
	target := domain + "/" + label
	path := macWorkerPlist(stateDir)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New(workerLaunchStatus(ctx, endpoint, stateDir))
		}
		return nil, err
	}
	registered, desired, err := macWorkerUpdatePaths(ctx, path)
	if err != nil {
		return nil, err
	}
	if registered != desired {
		if err := ConfigureWorkerTask(ctx, stateDir, true); err != nil {
			return nil, fmt.Errorf("update macOS GUI worker registration: %w", err)
		}
		refresh = false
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
