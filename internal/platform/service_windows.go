//go:build windows

package platform

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

var procIsProcessInJob = kernel32DLL.NewProc("IsProcessInJob")

// CurrentWindowsSessionID returns the active Windows Terminal Services session ID (0 = services/SSH, >=1 = interactive desktop).
func CurrentWindowsSessionID() (uint32, error) {
	var sid uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sid); err != nil {
		return 0, err
	}
	return sid, nil
}

func ProbeHostService() HostServiceInfo {
	sessID, serr := CurrentWindowsSessionID()
	sessStr := ""
	if serr == nil {
		sessStr = strconv.FormatUint(uint64(sessID), 10)
	}

	ptyCap := protocol.CapabilityStatus{
		State:  protocol.CapAvailable,
		Reason: "Windows ConPTY API available",
	}
	if !ConPTYAvailable() {
		ptyCap = protocol.CapabilityStatus{
			State:  protocol.CapUnsupported,
			Reason: "Windows ConPTY requires Windows 10 1809+",
		}
	}

	inJob := isCurrentProcessInJob()
	runMode := "windows_direct_interactive"
	var notes []string
	var survival protocol.CapabilityStatus

	if serr == nil && sessID == 0 {
		runMode = "windows_session0_ssh"
		notes = append(notes, "running in Windows Session 0 (SSH/service session); interactive desktop is unreachable directly from Session 0")
	} else {
		notes = append(notes, fmt.Sprintf("running in Windows Session %s", sessStr))
	}

	// Check if explicitly running under independent host service/scheduled task env marker.
	if os.Getenv("RWD_MANAGED_HOST") == "1" {
		runMode = "windows_managed_host"
		survival = protocol.CapabilityStatus{
			State:   protocol.CapAvailable,
			Reason:  "running under independent Windows managed host (outside SSH Job Object)",
			Details: map[string]any{"session_id": sessStr, "in_job": inJob},
		}
	} else if !inJob {
		survival = protocol.CapabilityStatus{
			State:   protocol.CapAvailable,
			Reason:  "process is not constrained by a parent Job Object; detached processes survive caller disconnect",
			Details: map[string]any{"session_id": sessStr, "in_job": false},
		}
	} else if canBreakawayProbe() {
		survival = protocol.CapabilityStatus{
			State:   protocol.CapAvailable,
			Reason:  "parent Job Object permits CREATE_BREAKAWAY_FROM_JOB; detached job-shim survives disconnect",
			Details: map[string]any{"session_id": sessStr, "in_job": true, "breakaway": true},
		}
	} else {
		survival = protocol.CapabilityStatus{
			State:   protocol.CapUnsupportedInCurrentMode,
			Reason:  "current process is inside a Windows Job Object that forbids breakaway (e.g. direct OpenSSH session); run rwd serve via Scheduled Task or logon host for SSH-disconnect survival",
			Details: map[string]any{"session_id": sessStr, "in_job": true, "breakaway": false},
		}
		if _, err := exec.LookPath("schtasks.exe"); err == nil {
			notes = append(notes, "schtasks.exe available to host rwd serve outside SSH Job Object without admin")
		}
	}

	return HostServiceInfo{
		RunMode:      runMode,
		SessionID:    sessStr,
		JobSurvival:  survival,
		PTY:          ptyCap,
		ServiceNotes: notes,
	}
}

func isCurrentProcessInJob() bool {
	if procIsProcessInJob.Find() != nil {
		return false
	}
	var result int32
	r1, _, _ := procIsProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&result)))
	return r1 != 0 && result != 0
}

// canBreakawayProbe checks whether spawning with CREATE_BREAKAWAY_FROM_JOB is allowed by the current Job Object.
func canBreakawayProbe() bool {
	// QueryInformationJobObject with NULL job handle queries the current process's job object (Windows 8+).
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	var retLen uint32
	err := windows.QueryInformationJobObject(
		0,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		&retLen,
	)
	if err != nil {
		return false
	}
	flags := info.BasicLimitInformation.LimitFlags
	return (flags&windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK) != 0 || (flags&windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK) != 0
}
