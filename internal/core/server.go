package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/infini-remote/infini-remote/internal/gui"
	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/internal/workspace"
	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

// Server is the user-level `rwd serve` runtime managing workspaces, SQLite ledger, job supervision, transfers, and GUI routing.
type Server struct {
	StateDir  string
	SelfBin   string // path to rwd binary used to spawn job-shim (defaults to os.Executable())
	StartedAt time.Time

	ipc       platform.LocalIPC
	committer platform.FileCommitter
	wsMgr     *workspace.Manager
	ledger    *Ledger
	guiMgr    *gui.Manager

	stagingLocks *platform.PathLocker

	// Optional hook for fault-injection tests (e.g. crash between side effect and ledger commit).
	OnBeforeJobLedgerFinish func(jobID string) error

	shutdownCancel context.CancelFunc
}

type transferStateKey struct{}

type connectionTransfers struct {
	mu        sync.Mutex
	uploads   map[string]*uploadSession
	downloads map[string]*downloadSession
}

func transfersFromContext(ctx context.Context) (*connectionTransfers, *protocol.RPCError) {
	transfers, ok := ctx.Value(transferStateKey{}).(*connectionTransfers)
	if !ok || transfers == nil {
		return nil, protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, "transfer requires a connected session", "", nil)
	}
	return transfers, nil
}

type uploadSession struct {
	WorkspaceRoot string
	RelPath       string
	TempPath      string
	ExpectedSize  int64
	ExpectedHash  string
	CreateParents bool
}

type downloadSession struct {
	WorkspaceRoot string
	RelPath       string
	Size          int64
	SHA256        string
}

func NewServer(stateDir string) (*Server, error) {
	stateDir, err := platform.ResolveStateDir(stateDir)
	if err != nil {
		return nil, err
	}
	ledger, err := OpenLedger(stateDir)
	if err != nil {
		return nil, err
	}
	exe, _ := os.Executable()
	ipc := platform.NewLocalIPC()
	committer := platform.NewFileCommitter()

	s := &Server{
		StateDir:     stateDir,
		SelfBin:      exe,
		StartedAt:    time.Now().UTC(),
		ipc:          ipc,
		committer:    committer,
		wsMgr:        workspace.NewManager(committer),
		ledger:       ledger,
		guiMgr:       gui.NewManager(stateDir, ipc),
		stagingLocks: platform.NewPathLocker(),
	}
	return s, nil
}

func (s *Server) Close() error {
	if s.ledger != nil {
		return s.ledger.Close()
	}
	return nil
}

// RecoverOnStartup reconciles in-progress jobs and pending idempotency ledger records after a daemon restart.
func (s *Server) RecoverOnStartup(ctx context.Context) error {
	activeJobs, err := s.ledger.ListActiveJobs()
	if err != nil {
		return err
	}
	for _, job := range activeJobs {
		_, _ = s.reconcileJob(ctx, &job)
	}

	pendingReqs, err := s.ledger.ListPendingRequests()
	if err != nil {
		return err
	}
	for _, req := range pendingReqs {
		if req.JobID != "" {
			if j, jerr := s.ledger.GetJob(req.JobID); jerr == nil && j != nil {
				updated, _ := s.reconcileJob(ctx, j)
				if updated != nil {
					res := protocol.JobStartResult{Job: updated.Info}
					_ = s.ledger.FinishRequest(req.RequestID, nil, "applied", res, nil, updated.Info.JobID)
					continue
				}
			}
		}
		_ = s.ledger.MarkRequestUnknown(req.RequestID, "rwd serve restarted before operation outcome was finalized; inspect target state before retrying")
	}
	return nil
}

// Serve listens on the user-private LocalIPC endpoint, emits handshake + serves yamux on each accepted connection.
func (s *Server) Serve(ctx context.Context) error {
	ep, err := platform.ServeEndpoint(s.StateDir)
	if err != nil {
		return err
	}
	lock, err := s.lockServeState(ctx, ep)
	if err != nil {
		return err
	}
	defer lock.Close()
	ln, err := s.ipc.Listen(ep)
	if err != nil {
		return err
	}
	defer ln.Close()
	if err := s.RecoverOnStartup(ctx); err != nil {
		return err
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		platform.CleanupOldBootstrappedBinaries(s.SelfBin)
	}

	sctx, cancel := context.WithCancel(ctx)
	s.shutdownCancel = cancel
	stop := context.AfterFunc(sctx, func() { _ = ln.Close() })
	var active sync.WaitGroup
	defer func() {
		cancel()
		active.Wait()
		stop()
	}()
	active.Go(func() { s.expireStagedUploads(sctx) })

	for {
		conn, err := ln.Accept()
		if err != nil {
			if sctx.Err() != nil {
				return nil
			}
			return err
		}
		active.Go(func() { s.serveConnection(sctx, conn) })
	}
}

func (s *Server) lockServeState(ctx context.Context, endpoint string) (*os.File, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for {
		lock, err := platform.LockServe(s.StateDir)
		if !errors.Is(err, platform.ErrServeLockBusy) {
			return lock, err
		}
		probe, stop := context.WithTimeout(ctx, 50*time.Millisecond)
		conn, dialErr := s.ipc.Dial(probe, endpoint)
		stop()
		if dialErr == nil {
			_ = conn.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s *Server) serveConnection(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	meta := s.handshakeMeta(ctx)
	if err := transport.WriteHandshake(conn, meta); err != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Time{})
	ctx = context.WithValue(ctx, transferStateKey{}, &connectionTransfers{
		uploads: make(map[string]*uploadSession), downloads: make(map[string]*downloadSession),
	})
	_ = transport.ServeYamux(ctx, conn, s.handleRPC, s.handleDataStream)
}

func (s *Server) handshakeMeta(ctx context.Context) protocol.HandshakeMeta {
	doc := buildDoctorReport(ctx, s.StateDir, s.StartedAt, false)
	// Use the same worker probe for the epoch and capabilities. A second
	// IPC round trip could pick up a new session halfway through the handshake.
	epoch, _ := doc.Info.Capabilities.GUIObserve.Details["session_epoch"].(string)
	return protocol.HandshakeMeta{
		ProtocolVersion:      protocol.ProtocolVersion,
		RWDVersion:           doc.Info.RWDVersion,
		RWDHash:              doc.Info.RWDHash,
		OS:                   doc.Info.OS,
		Arch:                 doc.Info.Arch,
		User:                 doc.Info.User,
		UserID:               doc.Info.UserID,
		RunMode:              doc.Info.RunMode,
		SessionID:            doc.Info.SessionID,
		GUISessionEpoch:      epoch,
		WindowsBackgroundGUI: runtime.GOOS == "windows",
		Capabilities:         doc.Info.Capabilities,
	}
}

// ---- RPC Router ----

func (s *Server) handleRPC(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "system.ping":
		return map[string]any{"pong": true, "time": time.Now().UTC()}, nil
	case "system.info":
		return buildDoctorReport(ctx, s.StateDir, s.StartedAt, false).Info, nil
	case "system.capabilities":
		return buildDoctorReport(ctx, s.StateDir, s.StartedAt, false).Info.Capabilities, nil
	case "system.doctor":
		return BuildDoctorReport(ctx, s.StateDir, s.StartedAt), nil
	case "system.shutdown":
		if s.shutdownCancel != nil {
			go func() {
				time.Sleep(50 * time.Millisecond)
				s.shutdownCancel()
			}()
		}
		return map[string]any{"shutting_down": true}, nil

	// Workspaces
	case "workspace.register":
		var p protocol.WorkspaceRegisterParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcWorkspaceRegister(ctx, p)
	case "workspace.list":
		list, err := s.ledger.ListWorkspaces()
		if err != nil {
			return nil, err
		}
		out := make([]protocol.WorkspaceInfo, 0, len(list))
		for _, w := range list {
			out = append(out, w.Info)
		}
		return protocol.WorkspaceListResult{Workspaces: out}, nil
	case "workspace.remove":
		var p protocol.WorkspaceRemoveParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		if err := s.ledger.RemoveWorkspace(p.Name); err != nil {
			return nil, err
		}
		return map[string]any{"removed": p.Name}, nil
	case "workspace.env_reload":
		var p protocol.WorkspaceEnvReloadParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcWorkspaceEnvReload(ctx, p.Name)

	// Filesystem (R3)
	case "fs.read":
		var p protocol.FSReadParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		ws, err := s.requireWorkspace(p.Workspace)
		if err != nil {
			return nil, err
		}
		return s.wsMgr.ReadContext(ctx, ws.Info.RootPath, p)
	case "fs.edit":
		var p protocol.FSEditParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcFSEdit(ctx, p)
	case "fs.write":
		var p protocol.FSWriteParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcFSWrite(ctx, p)
	case "fs.search":
		var p protocol.FSSearchParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		ws, err := s.requireWorkspace(p.Workspace)
		if err != nil {
			return nil, err
		}
		return s.wsMgr.Search(ctx, ws.Info.RootPath, p)
	case "fs.glob":
		var p protocol.FSGlobParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		ws, err := s.requireWorkspace(p.Workspace)
		if err != nil {
			return nil, err
		}
		return s.wsMgr.Glob(ws.Info.RootPath, p)
	case "fs.stat":
		var p protocol.FSStatParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		ws, err := s.requireWorkspace(p.Workspace)
		if err != nil {
			return nil, err
		}
		return s.wsMgr.Stat(ws.Info.RootPath, p)

	// Jobs (R4)
	case "job.start":
		var p protocol.JobStartParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcJobStart(ctx, p)
	case "job.inspect":
		var p protocol.JobInspectParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcJobInspect(ctx, p.JobID)
	case "job.list":
		var p protocol.JobListParams
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p)
		}
		return s.rpcJobList(ctx, p)
	case "job.wait":
		var p protocol.JobWaitParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcJobWait(ctx, p)
	case "job.logs":
		var p protocol.JobLogsParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcJobLogs(ctx, p)
	case "job.cancel":
		var p protocol.JobCancelParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcJobCancel(ctx, p.JobID)
	case "job.input":
		var p protocol.JobInputParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcJobInput(ctx, p)

	// Transfer & Artifacts (R5)
	case "transfer.upload_init":
		var p protocol.TransferInitParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcUploadInit(ctx, p)
	case "transfer.download_init":
		var p protocol.TransferInitParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcDownloadInit(ctx, p)
	case "artifact.register":
		var p protocol.ArtifactRegisterParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcArtifactRegister(p)
	case "artifact.list":
		var p protocol.ArtifactListParams
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p)
		}
		list, err := s.ledger.ListArtifacts(p.Workspace, p.JobID)
		if err != nil {
			return nil, err
		}
		return protocol.ArtifactListResult{Artifacts: list}, nil
	case "artifact.download_init":
		var p protocol.ArtifactDownloadParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcArtifactDownloadInit(ctx, p)

	// GUI (R8)
	case "gui.browser":
		var p protocol.BrowserParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.guiMgr.Browser(ctx, p)
	case "gui.status", "gui.lease_release":
		var p protocol.GUILeaseParams
		if len(raw) > 0 {
			if err := decodeParams(raw, &p); err != nil {
				return nil, err
			}
		}
		return s.guiMgr.LeaseCommand(ctx, method, p)
	case "gui.use_begin", "gui.use_end":
		var p protocol.GUILeaseParams
		if len(raw) > 0 {
			if err := decodeParams(raw, &p); err != nil {
				return nil, err
			}
		}
		return s.guiMgr.DesktopUse(ctx, method == "gui.use_begin", p)
	case "gui.observe", "gui.observe_controls":
		var p protocol.GUIObserveParams
		if len(raw) > 0 {
			if err := decodeParams(raw, &p); err != nil {
				return nil, err
			}
		}
		p.ControlsOnly = p.ControlsOnly || method == "gui.observe_controls"
		return s.guiMgr.Observe(ctx, p)
	case "gui.act":
		var p protocol.GUIActParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcGUIAct(ctx, p)
	case "gui.batch":
		var p protocol.GUIBatchParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.rpcGUIBatch(ctx, p)
	case "gui.wait", "gui.wait_controls":
		var p protocol.GUIWaitParams
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		p.ControlsOnly = p.ControlsOnly || method == "gui.wait_controls"
		return s.guiMgr.Wait(ctx, p)
	case "gui.lease_acquire":
		var p protocol.GUILeaseParams
		if len(raw) > 0 {
			if err := decodeParams(raw, &p); err != nil {
				return nil, err
			}
		}
		return s.guiMgr.AcquireLease(ctx, p)

	default:
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "unknown RPC method: "+method, "", nil)
	}
}

func decodeParams(raw json.RawMessage, out any) error {
	if len(raw) == 0 {
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "missing params", "", nil)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "invalid params: "+err.Error(), "", nil)
	}
	return nil
}

// ---- Workspace RPCs ----

func (s *Server) rpcWorkspaceRegister(ctx context.Context, p protocol.WorkspaceRegisterParams) (*protocol.WorkspaceInfo, error) {
	if strings.TrimSpace(p.Name) == "" || strings.TrimSpace(p.RootPath) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "workspace name and root_path are required", "", nil)
	}
	absRoot, err := filepath.Abs(p.RootPath)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(absRoot)
	if err != nil || !st.IsDir() {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("workspace root directory not found: %s", absRoot), "", nil)
	}
	var snap map[string]string
	if p.EnvConfig != nil {
		snap, err = CaptureWorkspaceEnv(ctx, absRoot, p.EnvConfig)
		if err != nil {
			return nil, protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "Check workspace env_config setup_script.", nil)
		}
	}
	sw, err := s.ledger.SaveWorkspace(p.Name, absRoot, p.EnvConfig, snap)
	if err != nil {
		return nil, err
	}
	return &sw.Info, nil
}

func (s *Server) rpcWorkspaceEnvReload(ctx context.Context, name string) (*protocol.WorkspaceInfo, error) {
	sw, err := s.requireWorkspace(name)
	if err != nil {
		return nil, err
	}
	snap, err := CaptureWorkspaceEnv(ctx, sw.Info.RootPath, sw.Info.EnvConfig)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil)
	}
	updated, err := s.ledger.ReloadWorkspaceEnv(ctx, sw, snap)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, protocol.NewError(protocol.ErrConflict, true, protocol.SideEffectNone, "workspace changed while its environment was being reloaded", "Read the current workspace configuration before retrying.", nil)
	}
	return &updated.Info, nil
}

func (s *Server) requireWorkspace(name string) (*StoredWorkspace, error) {
	if name == "" {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "workspace is required", "Register a workspace with workspace.register first.", nil)
	}
	sw, err := s.ledger.GetWorkspace(name)
	if err != nil {
		return nil, err
	}
	if sw == nil {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("workspace %q is not registered", name), "Register the workspace root via workspace.register.", nil)
	}
	return sw, nil
}

// ---- Idempotent FS RPCs ----

func (s *Server) rpcFSEdit(ctx context.Context, p protocol.FSEditParams) (*protocol.FSEditResult, error) {
	ws, err := s.requireWorkspace(p.Workspace)
	if err != nil {
		return nil, err
	}
	if p.RequestID == "" {
		return s.wsMgr.Edit(ws.Info.RootPath, p)
	}
	logicalParams := map[string]any{
		"workspace": p.Workspace, "path": p.Path, "expected_hash": p.ExpectedHash,
		"old_text": p.OldText, "new_text": p.NewText, "replace_all": p.ReplaceAll,
	}
	if p.Encoding != "" {
		logicalParams["encoding"] = p.Encoding
	}
	paramsHash, _ := CanonicalParamsHash("fs.edit", logicalParams)
	entry, existing, replayed, err := s.ledger.AcquireRequest(ctx, p.RequestID, "fs.edit", paramsHash)
	if err != nil {
		return nil, err
	}
	if replayed {
		var out protocol.FSEditResult
		if err := replayRecord(existing, &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	res, err := s.wsMgr.Edit(ws.Info.RootPath, p)
	if err != nil {
		var re *protocol.RPCError
		if !errors.As(err, &re) {
			re = protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectUnknown, err.Error(), "", nil)
		}
		_ = s.ledger.FinishRequest(p.RequestID, entry, "failed", nil, re, "")
		return nil, re
	}
	_ = s.ledger.FinishRequest(p.RequestID, entry, "applied", res, nil, "")
	return res, nil
}

func (s *Server) rpcFSWrite(ctx context.Context, p protocol.FSWriteParams) (*protocol.FSWriteResult, error) {
	ws, err := s.requireWorkspace(p.Workspace)
	if err != nil {
		return nil, err
	}
	if p.RequestID == "" {
		return s.wsMgr.Write(ws.Info.RootPath, p)
	}
	logicalParams := map[string]any{
		"workspace": p.Workspace, "path": p.Path, "content_sha256": platform.SHA256Hex([]byte(p.Content)),
		"expected_hash": p.ExpectedHash, "expect_absent": p.ExpectAbsent, "create_parents": p.CreateParents,
	}
	if p.Mode != 0 {
		logicalParams["mode"] = p.Mode
	}
	paramsHash, _ := CanonicalParamsHash("fs.write", logicalParams)
	entry, existing, replayed, err := s.ledger.AcquireRequest(ctx, p.RequestID, "fs.write", paramsHash)
	if err != nil {
		return nil, err
	}
	if replayed {
		var out protocol.FSWriteResult
		if err := replayRecord(existing, &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	res, err := s.wsMgr.Write(ws.Info.RootPath, p)
	if err != nil {
		var re *protocol.RPCError
		if !errors.As(err, &re) {
			re = protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectUnknown, err.Error(), "", nil)
		}
		_ = s.ledger.FinishRequest(p.RequestID, entry, "failed", nil, re, "")
		return nil, re
	}
	_ = s.ledger.FinishRequest(p.RequestID, entry, "applied", res, nil, "")
	return res, nil
}

// ---- Job RPCs ----

func (s *Server) rpcJobStart(ctx context.Context, p protocol.JobStartParams) (*protocol.JobStartResult, error) {
	if p.Command == "" && len(p.Argv) == 0 {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "either command or argv is required", "", nil)
	}
	if p.RequestID == "" {
		p.RequestID = "req-" + uuid.NewString()
	}

	var ws *StoredWorkspace
	var err error
	cwd := p.Cwd
	if p.Workspace != "" {
		ws, err = s.requireWorkspace(p.Workspace)
		if err != nil {
			return nil, err
		}
		if cwd == "" || cwd == "." {
			cwd = ws.Info.RootPath
		} else {
			rel, verr := platform.ValidateRelPath(cwd)
			if verr != nil {
				return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, "job cwd escapes workspace: "+verr.Error(), "", nil)
			}
			cwd = filepath.Join(ws.Info.RootPath, filepath.FromSlash(rel))
		}
	} else if cwd == "" {
		cwd, _ = os.Getwd()
	}

	if p.PTY {
		hostSvc := platform.ProbeHostService()
		if hostSvc.PTY.State != protocol.CapAvailable {
			return nil, protocol.CapabilityUnavailableError("pty", hostSvc.PTY)
		}
	}

	// Normalize logical job parameters (excluding transient wait_timeout_ms) for idempotency check.
	logicalParams := map[string]any{
		"workspace":            p.Workspace,
		"command":              p.Command,
		"argv":                 p.Argv,
		"cwd":                  cwd,
		"env":                  p.Env,
		"pty":                  p.PTY,
		"execution_timeout_ms": p.ExecutionTimeoutMs,
	}
	if p.PTY && (p.Cols != 0 || p.Rows != 0) {
		logicalParams["cols"], logicalParams["rows"] = p.Cols, p.Rows
	}
	paramsHash, _ := CanonicalParamsHash("job.start", logicalParams)

	entry, existing, replayed, err := s.ledger.AcquireRequest(ctx, p.RequestID, "job.start", paramsHash)
	if err != nil {
		return nil, err
	}
	if replayed {
		if existing.State == "applied" && existing.JobID != "" {
			if j, jerr := s.rpcJobInspect(ctx, existing.JobID); jerr == nil {
				return &protocol.JobStartResult{Job: *j, Deduplicated: true}, nil
			}
		}
		var out protocol.JobStartResult
		if err := replayRecord(existing, &out); err != nil {
			return nil, err
		}
		out.Deduplicated = true
		return &out, nil
	}

	// Persist intent & allocate stable job_id BEFORE spawning shim.
	jobID := "job-" + uuid.NewString()[:12]
	jobToken := uuid.NewString()
	jobDir := filepath.Join(s.StateDir, "jobs", jobID)
	if err := os.MkdirAll(jobDir, 0700); err != nil {
		re := protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil)
		_ = s.ledger.FinishRequest(p.RequestID, entry, "failed", nil, re, "")
		return nil, re
	}
	ctrlEP, err := platform.JobControlEndpoint(s.StateDir, jobID)
	if err != nil {
		re := protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil)
		_ = s.ledger.FinishRequest(p.RequestID, entry, "failed", nil, re, "")
		return nil, re
	}

	var wsEnv map[string]string
	if ws != nil {
		wsEnv = ws.EnvSnapshot
	}
	spec := JobSpec{
		JobID:              jobID,
		JobToken:           jobToken,
		Command:            p.Command,
		Argv:               p.Argv,
		Cwd:                cwd,
		Env:                mergeJobEnv(wsEnv, p.Env),
		PTY:                p.PTY,
		Cols:               p.Cols,
		Rows:               p.Rows,
		ExecutionTimeoutMs: p.ExecutionTimeoutMs,
		ControlEndpoint:    ctrlEP,
	}
	if err := writeAtomicJSON(filepath.Join(jobDir, "spec.json"), spec); err != nil {
		re := protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil)
		_ = s.ledger.FinishRequest(p.RequestID, entry, "failed", nil, re, "")
		return nil, re
	}

	hostSvc := platform.ProbeHostService()
	stored := StoredJob{
		Info: protocol.JobInfo{
			JobID:        jobID,
			RequestID:    p.RequestID,
			Workspace:    p.Workspace,
			Command:      p.Command,
			Argv:         p.Argv,
			Cwd:          cwd,
			PTY:          p.PTY,
			State:        protocol.JobStatePending,
			StartedAt:    time.Now().UTC(),
			SurvivalMode: hostSvc.RunMode,
		},
		JobToken:     jobToken,
		ShimEndpoint: ctrlEP,
		LogDir:       jobDir,
	}
	if err := s.ledger.InsertJob(stored); err != nil {
		re := protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil)
		_ = s.ledger.FinishRequest(p.RequestID, entry, "failed", nil, re, "")
		return nil, re
	}
	_ = s.ledger.AttachRequestJob(p.RequestID, jobID)

	// Spawn independent `rwd job-shim` process.
	shimLog := filepath.Join(jobDir, "shim.log")
	_, _, err = platform.SpawnDetached(s.SelfBin, []string{"job-shim", "--job-dir", jobDir}, nil, jobDir, shimLog)
	if err != nil {
		now := time.Now().UTC()
		ec := -1
		_ = os.Remove(filepath.Join(jobDir, "spec.json"))
		_ = s.ledger.UpdateJobState(jobID, protocol.JobStateFailed, 0, &ec, "spawn job-shim failed: "+err.Error(), &now)
		re := protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, "spawn job-shim: "+err.Error(), "", nil)
		_ = s.ledger.FinishRequest(p.RequestID, entry, "failed", nil, re, jobID)
		return nil, re
	}
	_ = s.ledger.UpdateJobState(jobID, protocol.JobStateRunning, 0, nil, "", nil)

	// Optional fault injection hook for crash-window testing between side effect and ledger finalization.
	if s.OnBeforeJobLedgerFinish != nil {
		if ferr := s.OnBeforeJobLedgerFinish(jobID); ferr != nil {
			// Leave request in `pending` state in SQLite without finishing, releasing inflight entry!
			s.ledger.inflightMu.Lock()
			delete(s.ledger.inflight, p.RequestID)
			close(entry.done)
			s.ledger.inflightMu.Unlock()
			return nil, ferr
		}
	}

	// Wait briefly for shim startup or up to wait_timeout_ms.
	stored.Info.State = protocol.JobStateRunning
	startRes := &protocol.JobStartResult{Job: stored.Info}
	_ = s.ledger.FinishRequest(p.RequestID, entry, "applied", startRes, nil, jobID)

	if p.WaitTimeoutMs > 0 {
		return s.waitForJob(ctx, jobID, p.WaitTimeoutMs)
	}
	info, _ := s.rpcJobInspect(ctx, jobID)
	if info != nil {
		startRes.Job = *info
	}
	return startRes, nil
}

func (s *Server) waitForJob(ctx context.Context, jobID string, waitTimeoutMs int64) (*protocol.JobStartResult, error) {
	deadline := time.Now().Add(time.Duration(waitTimeoutMs) * time.Millisecond)
	for {
		info, err := s.rpcJobInspect(ctx, jobID)
		if err != nil {
			return nil, err
		}
		if isTerminalJobState(info.State) {
			j, _ := s.ledger.GetJob(jobID)
			var stdoutTail, stderrTail, ptyTail string
			if j != nil {
				if j.Info.PTY {
					ptyTail = readLogTail(filepath.Join(j.LogDir, "pty.log"), 8192)
				} else {
					stdoutTail = readLogTail(filepath.Join(j.LogDir, "stdout.log"), 8192)
					stderrTail = readLogTail(filepath.Join(j.LogDir, "stderr.log"), 8192)
				}
			}
			if info.State == protocol.JobStateTimedOut {
				return nil, protocol.ExecTimeoutError(jobID, info.ExitReason, map[string]any{
					"job":         info,
					"stdout_tail": stdoutTail,
					"stderr_tail": stderrTail,
					"pty_tail":    ptyTail,
				})
			}
			return &protocol.JobStartResult{
				Job:        *info,
				StdoutTail: stdoutTail,
				StderrTail: stderrTail,
				PTYTail:    ptyTail,
			}, nil
		}
		if time.Now().After(deadline) {
			return nil, protocol.WaitTimeoutError(jobID, fmt.Sprintf("wait_timeout_ms (%dms) elapsed while job %s is still running", waitTimeoutMs, jobID))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func (s *Server) rpcJobInspect(ctx context.Context, jobID string) (*protocol.JobInfo, error) {
	j, err := s.ledger.GetJob(jobID)
	if err != nil {
		return nil, err
	}
	if j == nil {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("job %q not found", jobID), "", nil)
	}
	updated, err := s.reconcileJob(ctx, j)
	if err != nil {
		return nil, err
	}
	enrichLogSizes(updated)
	return &updated.Info, nil
}

func (s *Server) rpcJobList(ctx context.Context, p protocol.JobListParams) (*protocol.JobListResult, error) {
	jobs, err := s.ledger.ListJobs(p.Workspace, p.Limit)
	if err != nil {
		return nil, err
	}
	out := make([]protocol.JobInfo, 0, len(jobs))
	for i := range jobs {
		u, _ := s.reconcileJob(ctx, &jobs[i])
		if u != nil {
			enrichLogSizes(u)
			out = append(out, u.Info)
		}
	}
	return &protocol.JobListResult{Jobs: out}, nil
}

func (s *Server) rpcJobWait(ctx context.Context, p protocol.JobWaitParams) (*protocol.JobStartResult, error) {
	wt := p.WaitTimeoutMs
	if wt <= 0 {
		wt = 30000
	}
	return s.waitForJob(ctx, p.JobID, wt)
}

func (s *Server) rpcJobLogs(ctx context.Context, p protocol.JobLogsParams) (*protocol.JobLogsResult, error) {
	j, err := s.ledger.GetJob(p.JobID)
	if err != nil {
		return nil, err
	}
	if j == nil {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("job %q not found", p.JobID), "", nil)
	}
	updated, _ := s.reconcileJob(ctx, j)
	if updated != nil {
		j = updated
	}
	streamName, logFile, err := jobLogPath(j, p.Stream)
	if err != nil {
		return nil, err
	}

	maxBytes := p.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 64 * 1024
	}
	maxBytes = min(maxBytes, 1<<20)
	cursor := p.Cursor
	if cursor < 0 {
		cursor = 0
	}

	var data []byte
	var size int64
	f, err := os.Open(logFile)
	if err == nil {
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return nil, err
		}
		size = st.Size()
		if cursor < size {
			data = make([]byte, min(int64(maxBytes+utf8.UTFMax-1), size-cursor))
			n, err := f.ReadAt(data, cursor)
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			data = logPage(data[:n], maxBytes, isTerminalJobState(j.Info.State))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	nextCursor := cursor + int64(len(data))
	eof := isTerminalJobState(j.Info.State) && nextCursor >= size
	return &protocol.JobLogsResult{
		JobID:      j.Info.JobID,
		Stream:     streamName,
		Cursor:     cursor,
		NextCursor: nextCursor,
		Data:       string(data),
		EOF:        eof,
		JobState:   j.Info.State,
	}, nil
}

func jobLogPath(j *StoredJob, streamName string) (name, file string, err error) {
	if streamName == "" {
		if j.Info.PTY {
			streamName = "pty"
		} else {
			streamName = "stdout"
		}
	}
	var logFile string
	switch streamName {
	case "stdout":
		logFile = filepath.Join(j.LogDir, "stdout.log")
	case "stderr":
		logFile = filepath.Join(j.LogDir, "stderr.log")
	case "pty":
		logFile = filepath.Join(j.LogDir, "pty.log")
	default:
		return "", "", protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "invalid stream: "+streamName, "Use stdout, stderr, or pty.", nil)
	}

	return streamName, logFile, nil
}

func logPage(data []byte, limit int, terminal bool) []byte {
	end := min(len(data), limit)
	for start := end - 1; start >= 0 && end-start <= utf8.UTFMax; start-- {
		if !utf8.RuneStart(data[start]) {
			continue
		}
		if !terminal && !utf8.FullRune(data[start:]) {
			return data[:start]
		}
		_, width := utf8.DecodeRune(data[start:])
		if start+width > end {
			if start == 0 {
				return data[:width]
			}
			return data[:start]
		}
		break
	}
	return data[:end]
}

func (s *Server) rpcJobCancel(ctx context.Context, jobID string) (*protocol.JobInfo, error) {
	j, err := s.ledger.GetJob(jobID)
	if err != nil {
		return nil, err
	}
	if j == nil {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("job %q not found", jobID), "", nil)
	}
	if isTerminalJobState(j.Info.State) && j.Info.State != protocol.JobStateUnknown {
		return &j.Info, nil
	}
	// Retry dialing shim control endpoint in case cancel arrives immediately after job.start while job-shim is still binding IPC.
	cancelSent := false
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !cancelSent {
			cctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
			resp, cerr := callShimControl(cctx, s.ipc, j.ShimEndpoint, shimControlRequest{Action: "cancel"})
			cancel()
			if cerr == nil && resp != nil && resp.OK && resp.JobToken == j.JobToken {
				cancelSent = true
			}
		}
		info, _ := s.rpcJobInspect(ctx, jobID)
		if info != nil && isTerminalJobState(info.State) {
			return info, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return s.rpcJobInspect(ctx, jobID)
}

func (s *Server) rpcJobInput(ctx context.Context, p protocol.JobInputParams) (map[string]any, error) {
	j, err := s.ledger.GetJob(p.JobID)
	if err != nil || j == nil {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("job %q not found", p.JobID), "", nil)
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := callShimControl(cctx, s.ipc, j.ShimEndpoint, shimControlRequest{
		Action: "input",
		Data:   p.Data,
		Cols:   p.Cols,
		Rows:   p.Rows,
	})
	if err != nil || !resp.OK {
		msg := ""
		if err != nil {
			msg = err.Error()
		} else {
			msg = resp.Error
		}
		return nil, protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectUnknown, "job input failed: "+msg, "", nil)
	}
	return map[string]any{"ok": true}, nil
}

func (s *Server) reconcileJob(ctx context.Context, j *StoredJob) (*StoredJob, error) {
	if isTerminalJobState(j.Info.State) && j.Info.State != protocol.JobStateUnknown {
		return j, nil
	}
	// 1. Authoritative exit.json written atomically by job-shim.
	if rec, err := readJobExitRecord(j.LogDir); err == nil && rec != nil && rec.JobToken == j.JobToken {
		ec := rec.ExitCode
		fin := rec.FinishedAt
		_ = s.ledger.UpdateJobState(j.Info.JobID, rec.State, rec.PID, &ec, rec.ExitReason, &fin)
		j.Info.State = rec.State
		j.Info.PID = rec.PID
		j.Info.ExitCode = &ec
		j.Info.ExitReason = rec.ExitReason
		j.Info.FinishedAt = &fin
		return j, nil
	}

	// 2. Query live shim LocalIPC endpoint and verify job_token (prevents PID reuse confusion).
	pctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	resp, err := callShimControl(pctx, s.ipc, j.ShimEndpoint, shimControlRequest{Action: "status"})
	probeExpired := pctx.Err() != nil
	cancel()
	if err == nil && resp != nil && resp.OK && resp.JobToken == j.JobToken {
		if resp.Running {
			if j.Info.State != protocol.JobStateRunning || j.Info.PID != resp.PID {
				_ = s.ledger.UpdateJobState(j.Info.JobID, protocol.JobStateRunning, resp.PID, nil, "", nil)
			}
			j.Info.State = protocol.JobStateRunning
			j.Info.PID = resp.PID
			return j, nil
		}
		if resp.ExitCode != nil {
			now := time.Now().UTC()
			_ = s.ledger.UpdateJobState(j.Info.JobID, resp.State, resp.PID, resp.ExitCode, resp.ExitReason, &now)
			j.Info.State = resp.State
			j.Info.PID = resp.PID
			j.Info.ExitCode = resp.ExitCode
			j.Info.ExitReason = resp.ExitReason
			j.Info.FinishedAt = &now
			return j, nil
		}
	}

	// 3. Re-check exit.json once more in case shim exited right as we dialed.
	if rec, err := readJobExitRecord(j.LogDir); err == nil && rec != nil && rec.JobToken == j.JobToken {
		ec := rec.ExitCode
		fin := rec.FinishedAt
		_ = s.ledger.UpdateJobState(j.Info.JobID, rec.State, rec.PID, &ec, rec.ExitReason, &fin)
		j.Info.State = rec.State
		j.Info.PID = rec.PID
		j.Info.ExitCode = &ec
		j.Info.ExitReason = rec.ExitReason
		j.Info.FinishedAt = &fin
		return j, nil
	}

	// 4. Allow the shim time to open its control socket before checking the child.
	if time.Since(j.Info.StartedAt) < 1500*time.Millisecond {
		return j, nil
	}
	missing := errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
	if !missing || probeExpired || ctx.Err() != nil || j.Info.State == protocol.JobStateUnknown || platform.IsProcessAlive(j.Info.PID) {
		return j, nil
	}

	// 5. Shim lost without exit.json -> honestly report unknown outcome rather than fabricating success/failure.
	now := time.Now().UTC()
	reason := "job-shim supervisor lost without exit.json; inspect logs and side effects"
	_ = s.ledger.UpdateJobState(j.Info.JobID, protocol.JobStateUnknown, j.Info.PID, nil, reason, &now)
	j.Info.State = protocol.JobStateUnknown
	j.Info.ExitReason = reason
	j.Info.FinishedAt = &now
	return j, nil
}

func enrichLogSizes(j *StoredJob) {
	if st, err := os.Stat(filepath.Join(j.LogDir, "stdout.log")); err == nil {
		j.Info.StdoutSize = st.Size()
	}
	if st, err := os.Stat(filepath.Join(j.LogDir, "stderr.log")); err == nil {
		j.Info.StderrSize = st.Size()
	}
	if st, err := os.Stat(filepath.Join(j.LogDir, "pty.log")); err == nil {
		j.Info.PTYSize = st.Size()
	}
}

func isTerminalJobState(st protocol.JobState) bool {
	switch st {
	case protocol.JobStateSucceeded, protocol.JobStateFailed, protocol.JobStateCancelled, protocol.JobStateTimedOut, protocol.JobStateUnknown:
		return true
	}
	return false
}

// ---- Transfer & Artifact RPCs ----

func (s *Server) rpcUploadInit(ctx context.Context, p protocol.TransferInitParams) (*protocol.TransferInitResult, error) {
	transfers, transferErr := transfersFromContext(ctx)
	if transferErr != nil {
		return nil, transferErr
	}
	if p.Size < 0 {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "upload size must be nonnegative", "", nil)
	}
	ws, err := s.requireWorkspace(p.Workspace)
	if err != nil {
		return nil, err
	}
	rel, err := platform.ValidateRelPath(p.Path)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "", nil)
	}
	stagingDir := filepath.Join(s.StateDir, "staging")
	if err := os.MkdirAll(stagingDir, 0700); err != nil {
		return nil, err
	}

	// Deterministic staging token when resuming by request_id.
	token := "up-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if p.Resume && p.RequestID != "" {
		sum := sha256.Sum256([]byte(p.Workspace + ":" + rel + ":" + p.RequestID))
		token = "up-" + hex.EncodeToString(sum[:8])
	}
	tmpPath := filepath.Join(stagingDir, token+".part")
	var offset int64
	if p.Resume {
		if st, serr := os.Stat(tmpPath); serr == nil {
			offset = st.Size()
		}
	} else {
		_ = os.Remove(tmpPath)
	}

	transfers.mu.Lock()
	transfers.uploads[token] = &uploadSession{
		WorkspaceRoot: ws.Info.RootPath,
		RelPath:       rel,
		TempPath:      tmpPath,
		ExpectedSize:  p.Size,
		ExpectedHash:  strings.ToLower(p.SHA256),
		CreateParents: p.CreateParents,
	}
	transfers.mu.Unlock()

	return &protocol.TransferInitResult{
		Token:  token,
		Offset: offset,
		Size:   p.Size,
		SHA256: p.SHA256,
	}, nil
}

func (s *Server) rpcDownloadInit(ctx context.Context, p protocol.TransferInitParams) (*protocol.TransferInitResult, error) {
	transfers, transferErr := transfersFromContext(ctx)
	if transferErr != nil {
		return nil, transferErr
	}
	ws, err := s.requireWorkspace(p.Workspace)
	if err != nil {
		return nil, err
	}
	rel, err := platform.ValidateRelPath(p.Path)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "", nil)
	}
	st, err := s.wsMgr.Stat(ws.Info.RootPath, protocol.FSStatParams{Path: rel})
	if err != nil {
		return nil, err
	}
	if !st.Exists || st.IsDir || st.SHA256 == "" {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("download target %q not found or is directory", rel), "", nil)
	}
	token := "dl-" + uuid.NewString()[:12]
	transfers.mu.Lock()
	transfers.downloads[token] = &downloadSession{
		WorkspaceRoot: ws.Info.RootPath,
		RelPath:       rel,
		Size:          st.Size,
		SHA256:        st.SHA256,
	}
	transfers.mu.Unlock()
	return &protocol.TransferInitResult{
		Token:  token,
		Size:   st.Size,
		SHA256: st.SHA256,
	}, nil
}

func (s *Server) rpcArtifactRegister(p protocol.ArtifactRegisterParams) (*protocol.ArtifactInfo, error) {
	ws, err := s.requireWorkspace(p.Workspace)
	if err != nil {
		return nil, err
	}
	st, err := s.wsMgr.Stat(ws.Info.RootPath, protocol.FSStatParams{Path: p.Path})
	if err != nil {
		return nil, err
	}
	if !st.Exists || st.IsDir || st.SHA256 == "" {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, "artifact file not found", "", nil)
	}
	art := protocol.ArtifactInfo{
		ArtifactID: "art-" + uuid.NewString()[:12],
		Workspace:  p.Workspace,
		JobID:      p.JobID,
		Path:       st.Path,
		Size:       st.Size,
		SHA256:     st.SHA256,
		CreatedAt:  time.Now().UTC(),
	}
	if err := s.ledger.SaveArtifact(art); err != nil {
		return nil, err
	}
	return &art, nil
}

func (s *Server) rpcArtifactDownloadInit(ctx context.Context, p protocol.ArtifactDownloadParams) (*protocol.TransferInitResult, error) {
	transfers, transferErr := transfersFromContext(ctx)
	if transferErr != nil {
		return nil, transferErr
	}
	art, err := s.ledger.GetArtifact(p.ArtifactID)
	if err != nil {
		return nil, err
	}
	if art == nil {
		return nil, protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("artifact %q not found", p.ArtifactID), "", nil)
	}
	ws, err := s.requireWorkspace(art.Workspace)
	if err != nil {
		return nil, err
	}
	token := "dl-" + uuid.NewString()[:12]
	transfers.mu.Lock()
	transfers.downloads[token] = &downloadSession{
		WorkspaceRoot: ws.Info.RootPath,
		RelPath:       art.Path,
		Size:          art.Size,
		SHA256:        art.SHA256,
	}
	transfers.mu.Unlock()
	return &protocol.TransferInitResult{
		Token:  token,
		Offset: p.Offset,
		Size:   art.Size,
		SHA256: art.SHA256,
	}, nil
}

// ---- Idempotent GUI Act RPC ----

func (s *Server) rpcGUIAct(ctx context.Context, p protocol.GUIActParams) (*protocol.GUIActResult, error) {
	if p.RequestID == "" {
		return s.guiMgr.Act(ctx, p)
	}
	logicalParams := map[string]any{
		"snapshot_id": p.SnapshotID, "session_epoch": p.SessionEpoch, "action": p.Action,
		"control_ref": p.ControlRef, "x": p.X, "y": p.Y, "text": p.Text, "keys": p.Keys,
	}
	if p.AllowRealInput || p.ObserveAfter || p.LeaseDurationMs != 0 || p.ScrollDelta != 0 {
		logicalParams["allow_real_input"] = p.AllowRealInput
		logicalParams["observe_after"] = p.ObserveAfter
		logicalParams["lease_duration_ms"] = p.LeaseDurationMs
		logicalParams["scroll_delta"] = p.ScrollDelta
	}
	paramsHash, _ := CanonicalParamsHash("gui.act", logicalParams)
	entry, existing, replayed, err := s.ledger.AcquireRequest(ctx, p.RequestID, "gui.act", paramsHash)
	if err != nil {
		return nil, err
	}
	if replayed {
		var out protocol.GUIActResult
		if err := replayRecord(existing, &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	res, err := s.guiMgr.Act(ctx, p)
	if err != nil {
		var re *protocol.RPCError
		if !errors.As(err, &re) {
			re = protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectUnknown, err.Error(), "", nil)
		}
		_ = s.ledger.FinishRequest(p.RequestID, entry, "failed", nil, re, "")
		return nil, re
	}
	_ = s.ledger.FinishRequest(p.RequestID, entry, "applied", res, nil, "")
	return res, nil
}

func replayRecord(rec *RequestRecord, out any) error {
	if rec.State == "unknown" || rec.State == "pending" {
		if rec.ErrorJSON != "" {
			var re protocol.RPCError
			if json.Unmarshal([]byte(rec.ErrorJSON), &re) == nil {
				return &re
			}
		}
		return protocol.OutcomeUnknownError("prior request did not reach a confirmed terminal state", map[string]any{
			"request_id": rec.RequestID,
			"job_id":     rec.JobID,
		})
	}
	if rec.State == "failed" && rec.ErrorJSON != "" {
		var re protocol.RPCError
		if json.Unmarshal([]byte(rec.ErrorJSON), &re) == nil {
			return &re
		}
	}
	if out != nil && rec.ResultJSON != "" {
		return json.Unmarshal([]byte(rec.ResultJSON), out)
	}
	return nil
}

// ---- Yamux Binary Stream Handlers ----

func (s *Server) handleDataStream(ctx context.Context, hdr protocol.StreamHeader, stream *transport.BufferedRWC) {
	switch hdr.Type {
	case protocol.StreamUpload:
		s.handleUploadStream(ctx, hdr, stream)
	case protocol.StreamDownload:
		s.handleDownloadStream(ctx, hdr, stream)
	case protocol.StreamJobLogs:
		s.handleJobLogsStream(hdr, stream)
	case protocol.StreamPortForward:
		s.handlePortForwardStream(ctx, hdr, stream)
	case protocol.StreamGUIImage:
		s.handleGUIImageStream(hdr, stream)
	default:
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{
			OK:    false,
			Error: protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "unsupported stream type: "+hdr.Type, "", nil),
		})
	}
}

func (s *Server) handleUploadStream(ctx context.Context, hdr protocol.StreamHeader, stream *transport.BufferedRWC) {
	transfers, transferErr := transfersFromContext(ctx)
	if transferErr != nil {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{Error: transferErr})
		return
	}
	transfers.mu.Lock()
	up, ok := transfers.uploads[hdr.Token]
	delete(transfers.uploads, hdr.Token)
	transfers.mu.Unlock()

	reject := func(err error) {
		var rpcErr *protocol.RPCError
		if !errors.As(err, &rpcErr) {
			rpcErr = protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{Error: rpcErr})
	}
	if !ok {
		reject(protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, "upload token not found", "", nil))
		return
	}
	if hdr.Offset < 0 || hdr.Offset > up.ExpectedSize || hdr.Size != up.ExpectedSize-hdr.Offset {
		reject(protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "upload offset or size disagrees with initialization", "", nil))
		return
	}

	unlock := s.stagingLocks.Lock(up.TempPath)
	defer unlock()
	if ctx.Err() != nil {
		return
	}
	flags := os.O_CREATE | os.O_RDWR
	if hdr.Offset == 0 {
		flags |= os.O_TRUNC
	} else {
		st, err := os.Stat(up.TempPath)
		if err != nil || st.Size() != hdr.Offset {
			reject(protocol.ConflictError("staged upload changed before resuming", nil))
			return
		}
	}
	f, err := os.OpenFile(up.TempPath, flags, 0600)
	if err != nil {
		reject(err)
		return
	}
	defer f.Close()
	if _, err := f.Seek(hdr.Offset, io.SeekStart); err != nil {
		reject(err)
		return
	}
	if err := transport.WriteStreamAck(stream, protocol.StreamAck{OK: true, Offset: hdr.Offset}); err != nil {
		return
	}
	_, copyErr := io.CopyN(f, stream, hdr.Size)
	if err := errors.Join(copyErr, f.Sync()); err != nil {
		reject(err)
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		reject(err)
		return
	}

	result, err := s.committer.Commit(platform.CommitRequest{
		WorkspaceRoot: up.WorkspaceRoot,
		RelPath:       up.RelPath,
		CreateParents: up.CreateParents,
		Source:        f,
		SourceSize:    up.ExpectedSize,
		SourceSHA256:  up.ExpectedHash,
	})
	if err != nil {
		var conflict *protocol.RPCError
		if errors.As(err, &conflict) && conflict.Code == protocol.ErrConflict && conflict.Details["actual_hash"] != nil {
			_ = f.Close()
			_ = os.Remove(up.TempPath)
		}
		reject(err)
		return
	}
	_ = f.Close()
	_ = os.Remove(up.TempPath)
	_ = transport.WriteStreamAck(stream, protocol.StreamAck{OK: true, Size: result.Size, SHA256: result.NewSHA256})
}

func (s *Server) expireStagedUploads(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	dir := filepath.Join(s.StateDir, "staging")
	for {
		cutoff := time.Now().Add(-7 * 24 * time.Hour)
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			name := entry.Name()
			if !entry.Type().IsRegular() || !strings.HasPrefix(name, "up-") || !strings.HasSuffix(name, ".part") {
				continue
			}
			token := strings.TrimSuffix(strings.TrimPrefix(name, "up-"), ".part")
			if len(token) != 12 && len(token) != 16 {
				continue
			}
			if len(token) == 12 && token[8] == '-' {
				token = token[:8] + token[9:] + "0"
			}
			if _, err := hex.DecodeString(token); err != nil {
				continue
			}
			if info, err := entry.Info(); err != nil || !info.ModTime().Before(cutoff) {
				continue
			}
			file := filepath.Join(dir, name)
			unlock := s.stagingLocks.Lock(file)
			if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
				_ = os.Remove(file)
			}
			unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) handleDownloadStream(ctx context.Context, hdr protocol.StreamHeader, stream *transport.BufferedRWC) {
	transfers, transferErr := transfersFromContext(ctx)
	if transferErr != nil {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{Error: transferErr})
		return
	}
	transfers.mu.Lock()
	dl, ok := transfers.downloads[hdr.Token]
	delete(transfers.downloads, hdr.Token)
	transfers.mu.Unlock()
	if !ok {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{
			OK:    false,
			Error: protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, "download token not found", "", nil),
		})
		return
	}

	root, err := os.OpenRoot(dl.WorkspaceRoot)
	if err != nil {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{
			OK:    false,
			Error: protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil),
		})
		return
	}
	defer root.Close()

	f, err := root.Open(dl.RelPath)
	if err != nil {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{
			OK:    false,
			Error: protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, err.Error(), "", nil),
		})
		return
	}
	defer f.Close()

	offset := hdr.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = transport.WriteStreamAck(stream, protocol.StreamAck{
				OK:    false,
				Error: protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil),
			})
			return
		}
	}

	if err := transport.WriteStreamAck(stream, protocol.StreamAck{
		OK:     true,
		Offset: offset,
		Size:   dl.Size,
		SHA256: dl.SHA256,
	}); err != nil {
		return
	}

	buf := make([]byte, 32*1024)
	_, _ = io.CopyBuffer(stream, f, buf)
}

func (s *Server) handleJobLogsStream(hdr protocol.StreamHeader, stream *transport.BufferedRWC) {
	reject := func(err *protocol.RPCError) {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{Error: err})
	}
	job, err := s.ledger.GetJob(hdr.Token)
	if err != nil {
		reject(protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil))
		return
	}
	if job == nil {
		reject(protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, "job not found", "", nil))
		return
	}
	_, fileName, err := jobLogPath(job, hdr.Target)
	if err != nil {
		var rpcErr *protocol.RPCError
		errors.As(err, &rpcErr)
		reject(rpcErr)
		return
	}
	if hdr.Offset < 0 || hdr.Size < 0 {
		reject(protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "log stream offset and size must be nonnegative", "", nil))
		return
	}
	f, err := os.Open(fileName)
	if errors.Is(err, os.ErrNotExist) {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{OK: true, Offset: hdr.Offset})
		return
	}
	if err != nil {
		reject(protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil))
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		reject(protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, err.Error(), "", nil))
		return
	}
	length := max(0, info.Size()-hdr.Offset)
	if hdr.Size > 0 {
		length = min(length, hdr.Size)
	}
	if err := transport.WriteStreamAck(stream, protocol.StreamAck{OK: true, Offset: hdr.Offset, Size: length}); err == nil {
		_, _ = io.Copy(stream, io.NewSectionReader(f, hdr.Offset, length))
	}
}

func (s *Server) handlePortForwardStream(ctx context.Context, hdr protocol.StreamHeader, stream *transport.BufferedRWC) {
	target, err := transport.LoopbackEndpoint(hdr.Target)
	if err != nil {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{
			OK:    false,
			Error: protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "port_forward target must be a loopback address and port", "", nil),
		})
		return
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	remoteConn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{
			OK:    false,
			Error: protocol.NewError(protocol.ErrNotFound, true, protocol.SideEffectNone, fmt.Sprintf("dial %s: %v", hdr.Target, err), "", nil),
		})
		return
	}
	defer remoteConn.Close()

	if err := transport.WriteStreamAck(stream, protocol.StreamAck{OK: true}); err != nil {
		return
	}

	transport.ProxyTCPStream(ctx, remoteConn.(*net.TCPConn), stream)
}

func (s *Server) handleGUIImageStream(hdr protocol.StreamHeader, stream *transport.BufferedRWC) {
	data, _, sum, ok := s.guiMgr.GetImage(hdr.Token)
	if !ok {
		_ = transport.WriteStreamAck(stream, protocol.StreamAck{
			OK:    false,
			Error: protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, "gui image token not found", "", nil),
		})
		return
	}
	if err := transport.WriteStreamAck(stream, protocol.StreamAck{
		OK:     true,
		Size:   int64(len(data)),
		SHA256: sum,
	}); err != nil {
		return
	}
	_, _ = stream.Write(data)
}

// unused guard for runtime import
var _ = runtime.GOOS
