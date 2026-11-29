package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// SelfBinaryHash identifies the running rwd image in handshakes and GUI worker pings.
var SelfBinaryHash = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return protocol.BuildHash
	}
	f, err := os.Open(exe)
	if err != nil {
		return protocol.BuildHash
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return protocol.BuildHash
	}
	return hex.EncodeToString(h.Sum(nil))
})

// UserIdentity represents the current OS user identity used for IPC isolation.
type UserIdentity struct {
	Username string
	UserID   string // UID on Unix, SID on Windows
	HomeDir  string
}

// CommitRequest describes an atomic file creation or replacement inside an authorized workspace.
type CommitRequest struct {
	WorkspaceRoot string
	RelPath       string
	Data          []byte
	ExpectedHash  string
	ExpectAbsent  bool
	CreateParents bool
	Mode          os.FileMode
}

// CommitResult returns verified metadata after committing a file.
type CommitResult struct {
	OldSHA256 string
	NewSHA256 string
	Size      int64
	Created   bool
}

// FileCommitter performs workspace-bounded, serialized, hash-verified file commits.
type FileCommitter interface {
	Commit(req CommitRequest) (*CommitResult, error)
}

// ProcessConfig describes a child process managed by job-shim.
type ProcessConfig struct {
	Command string
	Argv    []string
	Cwd     string
	Env     []string
	Stdout  io.Writer
	Stderr  io.Writer
	PTY     bool
	Cols    int
	Rows    int
}

// ManagedProcess represents a running child process (normal or PTY) with tree-kill support.
type ManagedProcess struct {
	PID     int
	PTY     PTYHandle
	waitFn  func() (int, error)
	killFn  func() error
	closeFn func() error
}

func (p *ManagedProcess) Wait() (int, error) {
	if p == nil || p.waitFn == nil {
		return -1, nil
	}
	return p.waitFn()
}

func (p *ManagedProcess) KillTree() error {
	if p == nil || p.killFn == nil {
		return nil
	}
	return p.killFn()
}

func (p *ManagedProcess) Close() error {
	if p == nil || p.closeFn == nil {
		return nil
	}
	return p.closeFn()
}

// PTYHandle controls an active pseudo-terminal attached to a ManagedProcess.
type PTYHandle interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
}

// LocalIPC creates and connects to user-private local IPC endpoints.
type LocalIPC interface {
	Listen(endpoint string) (net.Listener, error)
	Dial(ctx context.Context, endpoint string) (net.Conn, error)
}

// HostServiceInfo summarizes detected runtime hosting and survival mode.
type HostServiceInfo struct {
	RunMode      string
	SessionID    string
	JobSurvival  protocol.CapabilityStatus
	PTY          protocol.CapabilityStatus
	ServiceNotes []string
}

// PathLocker serializes commits targeting the same workspace-relative path within rwd serve.
type PathLocker struct {
	mu    sync.Mutex
	locks map[string]*pathLockEntry
}

type pathLockEntry struct {
	mu   sync.Mutex
	refs int
}

func NewPathLocker() *PathLocker {
	return &PathLocker{locks: make(map[string]*pathLockEntry)}
}

func (pl *PathLocker) Lock(key string) func() {
	pl.mu.Lock()
	entry, ok := pl.locks[key]
	if !ok {
		entry = &pathLockEntry{}
		pl.locks[key] = entry
	}
	entry.refs++
	pl.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		pl.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(pl.locks, key)
		}
		pl.mu.Unlock()
	}
}

// SHA256Hex computes lowercase hex SHA-256 of raw bytes.
func SHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// CleanupOldBootstrappedBinaries removes older hash-versioned rwd executables in
// the bootstrapped bin directory (~/.infini-remote/bin or ~/.local/share/infini-remote/bin)
// while keeping selfExe and skipping any files currently held open by running processes.
func CleanupOldBootstrappedBinaries(selfExe string) int {
	if selfExe == "" {
		return 0
	}
	abs, err := filepath.Abs(selfExe)
	if err != nil {
		return 0
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	dir := filepath.Dir(abs)
	parent := filepath.Base(filepath.Dir(dir))
	if !strings.EqualFold(filepath.Base(dir), "bin") || (parent != ".infini-remote" && parent != "infini-remote") {
		return 0
	}
	selfBase := filepath.Base(abs)
	windowsExt := strings.HasSuffix(strings.ToLower(selfBase), ".exe")
	if !isBootstrappedRWDBinary(selfBase, windowsExt) {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.EqualFold(name, selfBase) || !isBootstrappedRWDBinary(name, windowsExt) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err == nil {
			removed++
		}
	}
	return removed
}

func isBootstrappedRWDBinary(name string, windowsExt bool) bool {
	if windowsExt {
		if !strings.HasSuffix(strings.ToLower(name), ".exe") {
			return false
		}
		name = name[:len(name)-4]
	}
	hash, ok := strings.CutPrefix(name, "rwd-")
	if !ok || len(hash) != 12 {
		return false
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
