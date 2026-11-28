//go:build windows

package platform

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procCreatePseudoConsole     = kernel32DLL.NewProc("CreatePseudoConsole")
	procResizePseudoConsole     = kernel32DLL.NewProc("ResizePseudoConsole")
	procClosePseudoConsole      = kernel32DLL.NewProc("ClosePseudoConsole")
	procUpdateProcThreadAttr    = kernel32DLL.NewProc("UpdateProcThreadAttribute")
)

const procThreadAttributePseudoconsole = 0x00020016

// ConPTYAvailable checks whether Windows ConPTY APIs are available on this host.
func ConPTYAvailable() bool {
	return procCreatePseudoConsole.Find() == nil &&
		procResizePseudoConsole.Find() == nil &&
		procClosePseudoConsole.Find() == nil
}

type winConPTYHandle struct {
	mu      sync.Mutex
	hpc     windows.Handle
	inPipe  *os.File // write to PTY stdin
	outPipe *os.File // read from PTY stdout
	closed  bool
}

func (p *winConPTYHandle) Read(b []byte) (int, error) {
	return p.outPipe.Read(b)
}

func (p *winConPTYHandle) Write(b []byte) (int, error) {
	return p.inPipe.Write(b)
}

func (p *winConPTYHandle) Resize(cols, rows int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return os.ErrClosed
	}
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 30
	}
	coord := uint32(uint16(cols)) | (uint32(uint16(rows)) << 16)
	r1, _, _ := procResizePseudoConsole.Call(uintptr(p.hpc), uintptr(coord))
	if r1 != 0 {
		return fmt.Errorf("ResizePseudoConsole HRESULT=0x%x", r1)
	}
	return nil
}

func (p *winConPTYHandle) ClosePseudoConsoleOnly() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hpc != 0 {
		procClosePseudoConsole.Call(uintptr(p.hpc))
		p.hpc = 0
	}
}

func (p *winConPTYHandle) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	if p.hpc != 0 {
		procClosePseudoConsole.Call(uintptr(p.hpc))
		p.hpc = 0
	}
	_ = p.inPipe.Close()
	_ = p.outPipe.Close()
	return nil
}

func startWindowsConPTYProcess(cfg ProcessConfig, job windows.Handle) (*ManagedProcess, error) {
	if !ConPTYAvailable() {
		return nil, fmt.Errorf("Windows ConPTY is not supported on this OS build")
	}
	cols := cfg.Cols
	rows := cfg.Rows
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 30
	}

	var ptyInRead, ptyInWrite windows.Handle
	if err := windows.CreatePipe(&ptyInRead, &ptyInWrite, nil, 0); err != nil {
		return nil, fmt.Errorf("CreatePipe stdin: %w", err)
	}
	var ptyOutRead, ptyOutWrite windows.Handle
	if err := windows.CreatePipe(&ptyOutRead, &ptyOutWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		return nil, fmt.Errorf("CreatePipe stdout: %w", err)
	}

	coord := uint32(uint16(cols)) | (uint32(uint16(rows)) << 16)
	var hpc windows.Handle
	r1, _, _ := procCreatePseudoConsole.Call(
		uintptr(coord),
		uintptr(ptyInRead),
		uintptr(ptyOutWrite),
		0,
		uintptr(unsafe.Pointer(&hpc)),
	)
	// ConPTY duplicates the pipe ends it owns; close our copies of the child-side handles.
	_ = windows.CloseHandle(ptyInRead)
	_ = windows.CloseHandle(ptyOutWrite)
	if r1 != 0 {
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		return nil, fmt.Errorf("CreatePseudoConsole failed HRESULT=0x%x", r1)
	}

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		procClosePseudoConsole.Call(uintptr(hpc))
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		return nil, fmt.Errorf("NewProcThreadAttributeList: %w", err)
	}
	defer attrList.Delete()

	r2, _, e2 := procUpdateProcThreadAttr.Call(
		uintptr(unsafe.Pointer(attrList.List())),
		0,
		procThreadAttributePseudoconsole,
		uintptr(hpc),
		unsafe.Sizeof(hpc),
		0,
		0,
	)
	if r2 == 0 {
		procClosePseudoConsole.Call(uintptr(hpc))
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		return nil, fmt.Errorf("UpdateProcThreadAttribute: %w", e2)
	}

	cmdLine := buildWindowsCmdLine(cfg)
	cmdLinePtr, err := windows.UTF16PtrFromString(cmdLine)
	if err != nil {
		procClosePseudoConsole.Call(uintptr(hpc))
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		return nil, err
	}

	var cwdPtr *uint16
	if cfg.Cwd != "" {
		cwdPtr, err = windows.UTF16PtrFromString(cfg.Cwd)
		if err != nil {
			procClosePseudoConsole.Call(uintptr(hpc))
			_ = windows.CloseHandle(ptyInWrite)
			_ = windows.CloseHandle(ptyOutRead)
			return nil, err
		}
	}

	var envBlock *uint16
	createFlags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_NEW_PROCESS_GROUP)
	if len(cfg.Env) > 0 {
		envBlock = createUTF16EnvBlock(cfg.Env)
		createFlags |= windows.CREATE_UNICODE_ENVIRONMENT
	}

	var si windows.StartupInfoEx
	si.StartupInfo.Cb = uint32(unsafe.Sizeof(si))
	// Prevent inheriting parent redirected stdout/stderr pipes so child uses ConPTY handles.
	si.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
	si.ProcThreadAttributeList = attrList.List()

	var pi windows.ProcessInformation
	err = windows.CreateProcess(
		nil,
		cmdLinePtr,
		nil,
		nil,
		false,
		createFlags,
		envBlock,
		cwdPtr,
		&si.StartupInfo,
		&pi,
	)
	if err != nil {
		procClosePseudoConsole.Call(uintptr(hpc))
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		return nil, fmt.Errorf("CreateProcess (ConPTY): %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	_ = windows.AssignProcessToJobObject(job, pi.Process)

	handle := &winConPTYHandle{
		hpc:     hpc,
		inPipe:  os.NewFile(uintptr(ptyInWrite), "conpty-in"),
		outPipe: os.NewFile(uintptr(ptyOutRead), "conpty-out"),
	}

	return &ManagedProcess{
		PID: int(pi.ProcessId),
		PTY: handle,
		waitFn: func() (int, error) {
			_, werr := windows.WaitForSingleObject(pi.Process, windows.INFINITE)
			var code uint32
			cerr := windows.GetExitCodeProcess(pi.Process, &code)
			_ = windows.CloseHandle(pi.Process)
			// Closing the pseudo console after child exit flushes remaining VT output and signals EOF on outPipe.
			handle.ClosePseudoConsoleOnly()
			if werr != nil {
				return -1, werr
			}
			if cerr != nil {
				return -1, cerr
			}
			if code != 0 {
				return int(code), fmt.Errorf("exit status %d", code)
			}
			return 0, nil
		},
		killFn: func() error {
			return windows.TerminateJobObject(job, 1)
		},
		closeFn: func() error {
			_ = handle.Close()
			return windows.CloseHandle(job)
		},
	}, nil
}

func buildWindowsCmdLine(cfg ProcessConfig) string {
	if len(cfg.Argv) > 0 {
		parts := make([]string, len(cfg.Argv))
		for i, a := range cfg.Argv {
			parts[i] = syscall.EscapeArg(a)
		}
		return strings.Join(parts, " ")
	}
	comspec := os.Getenv("COMSPEC")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	return fmt.Sprintf(`"%s" /d /s /c "%s"`, comspec, cfg.Command)
}

func createUTF16EnvBlock(env []string) *uint16 {
	var buf []uint16
	for _, entry := range env {
		if entry == "" {
			continue
		}
		u, err := windows.UTF16FromString(entry)
		if err != nil {
			continue
		}
		buf = append(buf, u...)
	}
	buf = append(buf, 0)
	if len(buf) == 1 {
		buf = append(buf, 0)
	}
	return &buf[0]
}
