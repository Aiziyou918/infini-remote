package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/infini-remote/infini-remote/internal/gui"
	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// SelfBinaryHash returns the SHA-256 hex digest of the running rwd executable.
func SelfBinaryHash() string {
	return platform.SelfBinaryHash()
}

// BuildDoctorReport probes local IPC, file commit, process survival, PTY, ripgrep, and GUI worker availability.
func BuildDoctorReport(ctx context.Context, stateDir string, startedAt time.Time) *protocol.DoctorReport {
	return buildDoctorReport(ctx, stateDir, startedAt, true)
}

func buildDoctorReport(ctx context.Context, stateDir string, startedAt time.Time, includeGUITask bool) *protocol.DoctorReport {
	id, _ := platform.CurrentUserIdentity()
	ep, _ := platform.ServeEndpoint(stateDir)
	hostSvc := platform.ProbeHostService()
	guiMgr := gui.NewManager(stateDir, platform.NewLocalIPC())
	guiObs, guiInp, guiIso, _ := guiMgr.ProbeCapabilities(ctx)

	checks := []protocol.DoctorCheck{
		{Name: "user_identity", Status: "OK", Message: fmt.Sprintf("user=%s id=%s", id.Username, id.UserID)},
		{Name: "local_ipc", Status: "OK", Message: fmt.Sprintf("endpoint=%s", ep)},
		{Name: "file_commit", Status: "OK", Message: fmt.Sprintf("os.Root + platform FileCommitter (%s)", runtime.GOOS)},
	}

	survStatus := "OK"
	if hostSvc.JobSurvival.State != protocol.CapAvailable {
		survStatus = "WARN"
	}
	checks = append(checks, protocol.DoctorCheck{
		Name:    "job_survival",
		Status:  survStatus,
		Message: fmt.Sprintf("[%s] %s", hostSvc.JobSurvival.State, hostSvc.JobSurvival.Reason),
	})

	ptyStatus := "OK"
	if hostSvc.PTY.State != protocol.CapAvailable {
		ptyStatus = "WARN"
	}
	checks = append(checks, protocol.DoctorCheck{
		Name:    "pty",
		Status:  ptyStatus,
		Message: fmt.Sprintf("[%s] %s", hostSvc.PTY.State, hostSvc.PTY.Reason),
	})

	rgPath, rgErr := exec.LookPath("rg")
	hasRG := rgErr == nil
	if hasRG {
		checks = append(checks, protocol.DoctorCheck{Name: "ripgrep", Status: "OK", Message: rgPath})
	} else {
		checks = append(checks, protocol.DoctorCheck{Name: "ripgrep", Status: "WARN", Message: "rg not found; builtin scanner active"})
	}

	guiStatus := "OK"
	if guiObs.State != protocol.CapAvailable {
		guiStatus = "WARN"
	}
	checks = append(checks, protocol.DoctorCheck{
		Name:    "gui_worker",
		Status:  guiStatus,
		Message: fmt.Sprintf("[%s] %s", guiObs.State, guiObs.Reason),
	})
	inputStatus := "OK"
	if guiInp.State != protocol.CapAvailable {
		inputStatus = "WARN"
	}
	checks = append(checks, protocol.DoctorCheck{
		Name:    "gui_input",
		Status:  inputStatus,
		Message: fmt.Sprintf("[%s] %s", guiInp.State, guiInp.Reason),
	})
	// macOS Accessibility can still work when screen capture is unavailable.
	for _, key := range []string{"gui_controls", "gui_controls_input"} {
		if capability, ok := guiObs.Details[key].(protocol.CapabilityStatus); ok {
			level := "OK"
			if capability.State != protocol.CapAvailable {
				level = "WARN"
			}
			checks = append(checks, protocol.DoctorCheck{Name: key, Status: level,
				Message: fmt.Sprintf("[%s] %s", capability.State, capability.Reason)})
		}
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		level := "WARN"
		if guiIso.State == protocol.CapAvailable {
			level = "OK"
		}
		checks = append(checks, protocol.DoctorCheck{
			Name: "gui_isolated_input", Status: level,
			Message: fmt.Sprintf("[%s] %s", guiIso.State, guiIso.Reason),
		})
	}
	if includeGUITask && gui.SupportsOnDemandWorker() {
		checks = append(checks, protocol.DoctorCheck{Name: "gui_worker_task", Status: "INFO", Message: guiMgr.LaunchStatus(ctx)})
	}

	caps := protocol.Capabilities{
		FileCommit:       protocol.CapabilityStatus{State: protocol.CapAvailable, Reason: "os.Root bounded atomic FileCommitter"},
		JobSurvival:      hostSvc.JobSurvival,
		PTY:              hostSvc.PTY,
		PortForward:      protocol.CapabilityStatus{State: protocol.CapAvailable, Reason: "yamux stream TCP forwarding"},
		GUIObserve:       guiObs,
		GUIInput:         guiInp,
		GUIIsolatedInput: guiIso,
	}

	return &protocol.DoctorReport{
		Info: protocol.SystemInfoResult{
			ProtocolVersion: protocol.ProtocolVersion,
			RWDVersion:      protocol.BuildVersion,
			RWDHash:         SelfBinaryHash(),
			OS:              runtime.GOOS,
			Arch:            runtime.GOARCH,
			User:            id.Username,
			UserID:          id.UserID,
			PID:             os.Getpid(),
			RunMode:         hostSvc.RunMode,
			StateDir:        stateDir,
			IPCEndpoint:     ep,
			SessionID:       hostSvc.SessionID,
			StartedAt:       startedAt,
			Capabilities:    caps,
		},
		HasRipgrep:  hasRG,
		RipgrepPath: rgPath,
		Checks:      checks,
	}
}
