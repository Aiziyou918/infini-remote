//go:build linux || darwin

package platform

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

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
		if out, err := exec.Command("loginctl", "show-user", os.Getenv("USER"), "-p", "Linger", "--value").Output(); err == nil {
			linger := strings.TrimSpace(string(out))
			if linger == "yes" {
				info.RunMode = "systemd_user_linger"
				info.JobSurvival = protocol.CapabilityStatus{
					State:  protocol.CapAvailable,
					Reason: "detached setsid with systemd user linger enabled",
					Details: map[string]any{"linger": true},
				}
				info.ServiceNotes = append(info.ServiceNotes, "systemd user linger enabled: survives SSH disconnect and logout")
				return info
			}
			info.ServiceNotes = append(info.ServiceNotes, "systemd linger is disabled; jobs survive SSH disconnect via setsid unless systemd KillUserProcesses=yes")
		}
		info.JobSurvival = protocol.CapabilityStatus{
			State:  protocol.CapAvailable,
			Reason: "detached setsid process survives SSH disconnect (logout survival depends on KillUserProcesses/linger)",
		}
		return info
	}

	// macOS
	info.RunMode = "darwin_setsid"
	if _, err := exec.LookPath("launchctl"); err == nil {
		info.ServiceNotes = append(info.ServiceNotes, "launchctl available for persistent LaunchAgent hosting")
	}
	info.JobSurvival = protocol.CapabilityStatus{
		State:  protocol.CapAvailable,
		Reason: "detached setsid process survives SSH disconnect on macOS",
	}
	return info
}
