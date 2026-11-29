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
	if _, err := exec.LookPath("launchctl"); err == nil {
		info.ServiceNotes = append(info.ServiceNotes, "launchctl available for persistent LaunchAgent hosting")
	}
	info.JobSurvival = protocol.CapabilityStatus{
		State:  protocol.CapUnsupportedInCurrentMode,
		Reason: "SSH disconnect survival has not been verified for the current detached session mode",
	}
	return info
}
