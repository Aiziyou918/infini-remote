//go:build linux || darwin

package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func ProbeHostService() HostServiceInfo {
	info := HostServiceInfo{
		RunMode:   "detached_setsid",
		SessionID: os.Getenv("XDG_SESSION_ID"),
		PTY: protocol.CapabilityStatus{
			State:  protocol.CapAvailable,
			Reason: "POSIX PTY available via /dev/ptmx",
		},
	}

	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/dev/ptmx"); err != nil {
			info.PTY = protocol.CapabilityStatus{
				State:  protocol.CapUnsupported,
				Reason: fmt.Sprintf("/dev/ptmx unavailable: %v", err),
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		defer cancel()
		uid := strconv.Itoa(os.Getuid())
		if out, err := exec.CommandContext(ctx, "loginctl", "show-user", uid, "-p", "Linger", "--value").Output(); err == nil {
			cgroup, _ := os.ReadFile("/proc/self/cgroup")
			linger := strings.TrimSpace(string(out)) == "yes"
			userService := strings.Contains(string(cgroup), "/user@"+uid+".service/")
			if linger && userService {
				info.RunMode = "systemd_user_linger"
				info.JobSurvival = protocol.CapabilityStatus{
					State: protocol.CapAvailable, Reason: "running inside the lingering systemd user manager",
				}
				return info
			}
			info.ServiceNotes = append(info.ServiceNotes, "setsid does not move a process outside its systemd session scope")
		}
		info.JobSurvival = protocol.CapabilityStatus{
			State:  protocol.CapUnsupportedInCurrentMode,
			Reason: "SSH disconnect survival has not been verified for the current detached session mode",
		}
		return info
	}

	// macOS
	info.RunMode = "darwin_setsid"
	if managedMacServe() {
		info.RunMode = "darwin_launchd_user"
		info.JobSurvival = protocol.CapabilityStatus{State: protocol.CapAvailable, Reason: "the running server is hosted by its registered launchd user service"}
		return info
	}
	if _, err := exec.LookPath("launchctl"); err == nil {
		info.ServiceNotes = append(info.ServiceNotes, "launchctl available for persistent LaunchAgent hosting")
	}
	info.JobSurvival = protocol.CapabilityStatus{
		State:  protocol.CapUnsupportedInCurrentMode,
		Reason: "SSH disconnect survival has not been verified for the current detached session mode",
	}
	return info
}

func managedMacServe() bool {
	label := os.Getenv("RWD_LAUNCHD_LABEL")
	if label == "" || strings.ContainsAny(label, "/\\ \r\n\t") {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	for _, domain := range []string{"gui", "user"} {
		service := fmt.Sprintf("%s/%d/%s", domain, os.Getuid(), label)
		out, err := exec.CommandContext(ctx, "/bin/launchctl", "print", service).Output()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(line) == fmt.Sprintf("pid = %d", os.Getpid()) {
				return true
			}
		}
	}
	return false
}
