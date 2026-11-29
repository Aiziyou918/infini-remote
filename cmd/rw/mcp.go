package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

// MCPServer implements Model Context Protocol over stdio with a multi-host yamux session pool.
type MCPServer struct {
	cfg           globalConfig
	directHostMap map[string][]string
	localRoots    map[string]*os.Root

	mu       sync.Mutex
	sessions map[string]*transport.ClientSession
	dials    map[string]*mcpDial
	forwards map[string]*transport.PortForwarder
}

type mcpDial struct {
	done chan struct{}
	sess *transport.ClientSession
	err  error
}

func NewMCPServer(cfg globalConfig, directHosts map[string][]string) *MCPServer {
	return &MCPServer{
		cfg:           cfg,
		directHostMap: directHosts,
		sessions:      make(map[string]*transport.ClientSession),
		dials:         make(map[string]*mcpDial),
		forwards:      make(map[string]*transport.PortForwarder),
	}
}

func (m *MCPServer) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, pf := range m.forwards {
		_ = pf.Close()
		delete(m.forwards, id)
	}
	for _, root := range m.localRoots {
		_ = root.Close()
	}
	for host, s := range m.sessions {
		_ = s.Close()
		delete(m.sessions, host)
	}
}

func (m *MCPServer) getSession(ctx context.Context, host string) (*transport.ClientSession, error) {
	if host == "" {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "host parameter is required", "Call remote_hosts to inspect available SSH host aliases.", nil)
	}
	m.mu.Lock()
	if s, ok := m.sessions[host]; ok && !s.IsClosed() {
		m.mu.Unlock()
		return s, nil
	}
	if pending := m.dials[host]; pending != nil {
		m.mu.Unlock()
		select {
		case <-pending.done:
			return pending.sess, pending.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	pending := &mcpDial{done: make(chan struct{})}
	m.dials[host] = pending
	m.mu.Unlock()

	s, err := transport.Dial(ctx, m.hostDialOptions(host))

	m.mu.Lock()
	if err == nil {
		m.sessions[host] = s
	}
	pending.sess, pending.err = s, err
	delete(m.dials, host)
	close(pending.done)
	m.mu.Unlock()
	return s, err
}

func (m *MCPServer) hostDialOptions(host string) transport.DialOptions {
	opts := m.cfg.dialOptions(host)
	if direct, ok := m.directHostMap[host]; ok && len(direct) > 0 {
		opts.DirectCommand = direct
	}
	return opts
}

func (m *MCPServer) maintainHost(ctx context.Context, host, action string) mcpCallResult {
	if host == "" {
		return mcpErr(invalidParamsError("host is required for "+action, "Call remote_hosts without arguments to list hosts."))
	}
	opts := m.hostDialOptions(host)
	opts.AllowServeBinaryMismatch = true
	sess, err := transport.Dial(ctx, opts)
	if err != nil {
		return mcpErr(err)
	}
	defer sess.Close()
	if action == "doctor" {
		report, err := readDoctorReport(ctx, sess)
		if err != nil {
			return mcpErr(err)
		}
		return mcpJSONOK(report)
	}

	m.mu.Lock()
	previous := m.sessions[host]
	m.mu.Unlock()
	if err := sess.Call(ctx, "system.shutdown", nil, nil); err != nil {
		return mcpErr(err)
	}
	// Wait for the old control channel to close before returning success so
	// the next ordinary call can start the selected executable.
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	stopped := false
	select {
	case <-sess.Done():
		stopped = true
	case <-timer.C:
	case <-ctx.Done():
	}
	m.mu.Lock()
	if m.sessions[host] == previous {
		delete(m.sessions, host)
	}
	m.mu.Unlock()
	if previous != nil {
		_ = previous.Close()
	}
	if !stopped {
		// Older stdio connectors wait on stdin even after serve has exited.
		return mcpJSONOK(map[string]any{"host": host, "shutting_down": true})
	}
	return mcpJSONOK(map[string]any{"host": host, "stopped": true})
}

func cmdMCPServe(cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("mcp-serve", flag.ContinueOnError)
	directHostsJSON := fs.String("direct-hosts-json", os.Getenv("RW_DIRECT_HOSTS_JSON"), "optional JSON map of host->argv for local testing")
	var localRoots []string
	fs.Func("local-transfer-root", "allow local transfers under this directory (repeatable)", func(value string) error {
		localRoots = append(localRoots, value)
		return nil
	})
	if err := parseFlagsNoExtraArgs(fs, args); err != nil {
		return err
	}
	directMap := make(map[string][]string)
	if strings.TrimSpace(*directHostsJSON) != "" {
		if err := json.Unmarshal([]byte(*directHostsJSON), &directMap); err != nil {
			return fmt.Errorf("parse direct-hosts-json: %w", err)
		}
	}
	srv := NewMCPServer(cfg, directMap)
	defer srv.Close()
	srv.localRoots = make(map[string]*os.Root)
	for _, name := range localRoots {
		abs, err := filepath.Abs(name)
		if err != nil {
			return err
		}
		if _, ok := srv.localRoots[abs]; ok {
			continue
		}
		root, err := os.OpenRoot(abs)
		if err != nil {
			return fmt.Errorf("open local transfer root: %w", err)
		}
		srv.localRoots[abs] = root
	}
	return srv.ServeStdio(context.Background(), os.Stdin, os.Stdout)
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

type mcpCallResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError,omitempty"`
}

func (m *MCPServer) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(out)
	var wmu sync.Mutex
	var active sync.WaitGroup
	var activeMu sync.Mutex
	cancellations := make(map[string]context.CancelFunc)
	defer active.Wait()
	slots := make(chan struct{}, 16)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req mcpRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if req.Method == "notifications/cancelled" {
			var params struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(req.Params, &params) == nil {
				activeMu.Lock()
				cancel := cancellations[string(params.RequestID)]
				activeMu.Unlock()
				if cancel != nil {
					cancel()
				}
			}
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case slots <- struct{}{}:
		default:
			wmu.Lock()
			_ = enc.Encode(mcpResponse{
				JSONRPC: "2.0", ID: req.ID,
				Error: &mcpRPCError{Code: -32000, Message: "too many concurrent MCP requests"},
			})
			wmu.Unlock()
			continue
		}
		requestCtx, cancel := context.WithCancel(ctx)
		id := string(req.ID)
		activeMu.Lock()
		cancellations[id] = cancel
		activeMu.Unlock()
		active.Go(func() {
			defer func() {
				activeMu.Lock()
				delete(cancellations, id)
				activeMu.Unlock()
				cancel()
				<-slots
			}()
			resp := m.handleMCPRequest(requestCtx, req)
			wmu.Lock()
			_ = enc.Encode(resp)
			wmu.Unlock()
		})
	}
	return sc.Err()
}

func (m *MCPServer) handleMCPRequest(ctx context.Context, req mcpRequest) mcpResponse {
	switch req.Method {
	case "initialize":
		protoVer := "2024-11-05"
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &initParams) == nil && initParams.ProtocolVersion != "" {
			protoVer = initParams.ProtocolVersion
		}
		return mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protoVer,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{
					"name":    "infini-remote",
					"version": protocol.BuildVersion,
				},
			},
		}
	case "ping":
		return mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": mcpTools}}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return mcpResponse{JSONRPC: "2.0", ID: req.ID, Error: &mcpRPCError{Code: -32602, Message: err.Error()}}
		}
		res := m.callTool(ctx, p.Name, p.Arguments)
		return mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: res}
	default:
		return mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpRPCError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (m *MCPServer) callTool(ctx context.Context, name string, rawArgs json.RawMessage) mcpCallResult {
	var args map[string]any
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return mcpErr(invalidParamsError(err.Error(), ""))
		}
	}
	if args == nil {
		args = map[string]any{}
	}

	if err := validateMCPArgumentTypes(name, args); err != nil {
		return mcpErr(err)
	}
	cctx := ctx
	if name != "remote_transfer" {
		wait, _ := args["wait_timeout_ms"].(float64)
		budget := 2 * time.Minute
		if wait >= float64((1<<63-1-int64(budget))/int64(time.Millisecond)) {
			return mcpErr(invalidParamsError("wait_timeout_ms is too large", ""))
		}
		if wait > 0 {
			budget += time.Duration(wait) * time.Millisecond
		}
		var cancel context.CancelFunc
		cctx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}

	switch name {
	case "remote_hosts":
		switch action := strArg(args, "action"); action {
		case "doctor", "shutdown":
			return m.maintainHost(cctx, strArg(args, "host"), action)
		case "list", "":
		default:
			return mcpErr(invalidParamsError("unknown remote_hosts action "+action, "Use list, doctor, or shutdown."))
		}
		hosts, _ := transport.ParseSSHConfigHosts()
		m.mu.Lock()
		connected := make([]string, 0, len(m.sessions))
		for h, s := range m.sessions {
			if !s.IsClosed() {
				connected = append(connected, h)
			}
		}
		direct := make([]string, 0, len(m.directHostMap))
		for h := range m.directHostMap {
			direct = append(direct, h)
		}
		m.mu.Unlock()
		return mcpJSONOK(map[string]any{"ssh_hosts": hosts, "direct_hosts": direct, "connected": connected})

	case "remote_workspace":
		host := strArg(args, "host")
		sess, err := m.getSession(cctx, host)
		if err != nil {
			return mcpErr(err)
		}
		action := strArg(args, "action")
		switch action {
		case "register":
			var p protocol.WorkspaceRegisterParams
			if err := json.Unmarshal(rawArgs, &p); err != nil {
				return mcpErr(protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil))
			}
			var out protocol.WorkspaceInfo
			if err := sess.Call(cctx, "workspace.register", p, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "list", "":
			var out protocol.WorkspaceListResult
			if err := sess.Call(cctx, "workspace.list", nil, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "remove":
			var out map[string]any
			if err := sess.Call(cctx, "workspace.remove", protocol.WorkspaceRemoveParams{Name: strArg(args, "name")}, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "reload_env":
			var out protocol.WorkspaceInfo
			if err := sess.Call(cctx, "workspace.env_reload", protocol.WorkspaceEnvReloadParams{Name: strArg(args, "name")}, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		default:
			return mcpErr(fmt.Errorf("unknown workspace action %q", action))
		}

	case "remote_read":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		var p protocol.FSReadParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil))
		}
		var out protocol.FSReadResult
		if err := sess.Call(cctx, "fs.read", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpJSONOK(out)

	case "remote_edit":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		var p protocol.FSEditParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil))
		}
		if p.RequestID == "" {
			p.RequestID = "req-" + uuid.NewString()
		}
		var out protocol.FSEditResult
		if err := sess.Call(cctx, "fs.edit", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpJSONOK(out)

	case "remote_write":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		var p protocol.FSWriteParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(invalidParamsError(err.Error(), ""))
		}
		if p.RequestID == "" {
			p.RequestID = "req-" + uuid.NewString()
		}
		var out protocol.FSWriteResult
		if err := sess.Call(cctx, "fs.write", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpJSONOK(out)

	case "remote_search":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		var p protocol.FSSearchParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(invalidParamsError(err.Error(), ""))
		}
		var out protocol.FSSearchResult
		if err := sess.Call(cctx, "fs.search", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpJSONOK(out)

	case "remote_glob":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		var p protocol.FSGlobParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(invalidParamsError(err.Error(), ""))
		}
		var out protocol.FSGlobResult
		if err := sess.Call(cctx, "fs.glob", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpJSONOK(out)

	case "remote_run":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		p := protocol.JobStartParams{WaitTimeoutMs: 15000}
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(invalidParamsError(err.Error(), ""))
		}
		if p.RequestID == "" {
			p.RequestID = "req-" + uuid.NewString()
		}
		var out protocol.JobStartResult
		if err := sess.Call(cctx, "job.start", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpJSONOK(out)

	case "remote_job":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		action := strArg(args, "action")
		switch action {
		case "inspect":
			var out protocol.JobInfo
			if err := sess.Call(cctx, "job.inspect", protocol.JobInspectParams{JobID: strArg(args, "job_id")}, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "list":
			var p protocol.JobListParams
			if err := json.Unmarshal(rawArgs, &p); err != nil {
				return mcpErr(invalidParamsError(err.Error(), ""))
			}
			var out protocol.JobListResult
			if err := sess.Call(cctx, "job.list", p, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "wait":
			var p protocol.JobWaitParams
			if err := json.Unmarshal(rawArgs, &p); err != nil {
				return mcpErr(invalidParamsError(err.Error(), ""))
			}
			var out protocol.JobStartResult
			if err := sess.Call(cctx, "job.wait", p, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "logs":
			var p protocol.JobLogsParams
			if err := json.Unmarshal(rawArgs, &p); err != nil {
				return mcpErr(invalidParamsError(err.Error(), ""))
			}
			var out protocol.JobLogsResult
			if err := sess.Call(cctx, "job.logs", p, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "cancel":
			var out protocol.JobInfo
			if err := sess.Call(cctx, "job.cancel", protocol.JobCancelParams{JobID: strArg(args, "job_id")}, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "input":
			var p protocol.JobInputParams
			if err := json.Unmarshal(rawArgs, &p); err != nil {
				return mcpErr(invalidParamsError(err.Error(), ""))
			}
			var out map[string]any
			if err := sess.Call(cctx, "job.input", p, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		default:
			return mcpErr(fmt.Errorf("unknown job action %q", action))
		}

	case "remote_transfer":
		action := strArg(args, "action")
		var root *os.Root
		var localPath string
		if action == "upload" || action == "download" || action == "artifact_download" {
			var err error
			root, localPath, err = m.localTransferPath(strArg(args, "local_path"))
			if err != nil {
				return mcpErr(err)
			}
		}
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		switch action {
		case "upload":
			ack, err := transport.UploadFileFromRoot(cctx, sess, strArg(args, "workspace"), strArg(args, "remote_path"), root, localPath, strArg(args, "request_id"), boolArg(args, "resume"), true)
			if err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(ack)
		case "download":
			res, err := transport.DownloadFileToRoot(cctx, sess, strArg(args, "workspace"), strArg(args, "remote_path"), root, localPath, boolArg(args, "resume"))
			if err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(res)
		case "artifact_register":
			var out protocol.ArtifactInfo
			if err := sess.Call(cctx, "artifact.register", protocol.ArtifactRegisterParams{
				Workspace: strArg(args, "workspace"), Path: strArg(args, "remote_path"), JobID: strArg(args, "job_id"),
			}, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "artifact_list":
			var out protocol.ArtifactListResult
			if err := sess.Call(cctx, "artifact.list", protocol.ArtifactListParams{
				Workspace: strArg(args, "workspace"), JobID: strArg(args, "job_id"),
			}, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "artifact_download":
			res, err := transport.DownloadArtifactToRoot(cctx, sess, strArg(args, "artifact_id"), root, localPath, true)
			if err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(res)
		default:
			return mcpErr(fmt.Errorf("unknown transfer action %q", action))
		}

	case "remote_forward":
		action := strArg(args, "action")
		switch action {
		case "open":
			host := strArg(args, "host")
			listenAddr := strArg(args, "listen_addr")
			if listenAddr == "" {
				listenAddr = "127.0.0.1:0"
			}
			listenAddr, err := mcpLoopbackEndpoint(listenAddr, "listen_addr")
			if err != nil {
				return mcpErr(err)
			}
			remoteAddr, err := mcpLoopbackEndpoint(strArg(args, "remote_addr"), "remote_addr")
			if err != nil {
				return mcpErr(err)
			}
			sess, err := m.getSession(cctx, host)
			if err != nil {
				return mcpErr(err)
			}
			pf, err := transport.StartPortForward(context.Background(), sess, listenAddr, remoteAddr)
			if err != nil {
				return mcpErr(err)
			}
			id := "fwd-" + uuid.NewString()[:8]
			m.mu.Lock()
			m.forwards[id] = pf
			m.mu.Unlock()
			go func() {
				<-pf.Done()
				m.mu.Lock()
				delete(m.forwards, id)
				m.mu.Unlock()
			}()
			return mcpJSONOK(map[string]any{"forward_id": id, "host": host, "listen_addr": pf.ListenAddr, "remote_addr": pf.RemoteAddr})
		case "close":
			id := strArg(args, "forward_id")
			m.mu.Lock()
			pf, ok := m.forwards[id]
			if ok {
				delete(m.forwards, id)
			}
			m.mu.Unlock()
			if ok {
				_ = pf.Close()
			}
			return mcpJSONOK(map[string]any{"closed": ok, "forward_id": id})
		case "list":
			m.mu.Lock()
			var list []map[string]any
			for id, pf := range m.forwards {
				list = append(list, map[string]any{"forward_id": id, "listen_addr": pf.ListenAddr, "remote_addr": pf.RemoteAddr})
			}
			m.mu.Unlock()
			return mcpJSONOK(map[string]any{"forwards": list})
		default:
			return mcpErr(fmt.Errorf("unknown forward action %q", action))
		}

	case "remote_gui_observe":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		var p protocol.GUIObserveParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(invalidParamsError(err.Error(), ""))
		}
		var out protocol.GUIObserveResult
		if err := sess.Call(cctx, "gui.observe", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpImageResult(cctx, sess, out, &out)

	case "remote_gui_act":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		var p protocol.GUIActParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil))
		}
		if p.RequestID == "" {
			p.RequestID = "req-" + uuid.NewString()
		}
		var out protocol.GUIActResult
		if err := sess.Call(cctx, "gui.act", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpImageResult(cctx, sess, out, out.ObservedAfter)

	case "remote_gui_lease":
		action := strArg(args, "action")
		methods := map[string]string{
			"status": "gui.status", "acquire": "gui.lease_acquire", "release": "gui.lease_release",
			"begin_use": "gui.use_begin", "end_use": "gui.use_end",
		}
		if methods[action] == "" {
			return mcpErr(protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "action must be status, acquire, release, begin_use, or end_use", "", nil))
		}
		var p protocol.GUILeaseParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil))
		}
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		var out protocol.GUILeaseStatus
		if err := sess.Call(cctx, methods[action], p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpJSONOK(out)

	case "remote_gui_wait":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		var p protocol.GUIWaitParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return mcpErr(invalidParamsError(err.Error(), ""))
		}
		var out protocol.GUIWaitResult
		if err := sess.Call(cctx, "gui.wait", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpImageResult(cctx, sess, out, out.Snapshot)

	default:
		return mcpErr(fmt.Errorf("unknown tool: %s", name))
	}
}

func mcpLoopbackEndpoint(endpoint, field string) (string, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err == nil {
		if strings.EqualFold(host, "localhost") {
			return net.JoinHostPort("127.0.0.1", port), nil
		}
		if addr, err := netip.ParseAddr(host); err == nil && addr.Unmap().IsLoopback() {
			return endpoint, nil
		}
	}
	return "", invalidParamsError(field+" must be a loopback host and port", "")
}

func (m *MCPServer) localTransferPath(name string) (*os.Root, string, error) {
	if name == "" {
		return nil, "", invalidParamsError("local_path is required", "")
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, "", invalidParamsError(err.Error(), "")
	}
	for dir, root := range m.localRoots {
		rel, err := filepath.Rel(dir, abs)
		if err == nil && rel != "." && filepath.IsLocal(rel) {
			return root, rel, nil
		}
	}
	return nil, "", protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone,
		"local_path is outside configured MCP transfer directories", "Configure --local-transfer-root when launching rw mcp-serve.", nil)
}

func mcpImageResult(ctx context.Context, sess *transport.ClientSession, result any, snapshot *protocol.GUIObserveResult) mcpCallResult {
	response := mcpJSONOK(result)
	if snapshot == nil || snapshot.ImageToken == "" {
		return response
	}
	data, _, err := transport.DownloadGUIImageContext(ctx, sess, snapshot.ImageToken)
	if err != nil || len(data) == 0 {
		message := "Screenshot could not be retrieved. Observe again for a new screenshot."
		if err != nil {
			message += " " + err.Error()
		}
		response.Content = append(response.Content, mcpContent{Type: "text", Text: message})
		return response
	}
	response.Content = append(response.Content, mcpContent{
		Type: "image", MimeType: snapshot.ImageMime, Data: base64.StdEncoding.EncodeToString(data),
	})
	return response
}

func mcpJSONOK(v any) mcpCallResult {
	b, _ := json.Marshal(v)
	return mcpCallResult{Content: []mcpContent{{Type: "text", Text: string(b)}}}
}

func mcpErr(err error) mcpCallResult {
	var re *protocol.RPCError
	if !errors.As(err, &re) {
		re = protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectUnknown, err.Error(), "", nil)
	}
	b, _ := json.Marshal(map[string]any{"error": re})
	return mcpCallResult{
		IsError: true,
		Content: []mcpContent{{Type: "text", Text: string(b)}},
	}
}

func strArg(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func boolArg(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

var mcpTools = mcpToolDefinitions()

func validateMCPArgumentTypes(name string, args map[string]any) error {
	for _, tool := range mcpTools {
		if tool["name"] != name {
			continue
		}
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		for key, value := range args {
			spec, ok := props[key].(map[string]any)
			if !ok {
				continue
			}
			var valid bool
			switch spec["type"] {
			case "string":
				_, valid = value.(string)
			case "boolean":
				_, valid = value.(bool)
			case "integer":
				number, ok := value.(float64)
				valid = ok && math.Trunc(number) == number
			case "object":
				_, valid = value.(map[string]any)
			case "array":
				_, valid = value.([]any)
			}
			if !valid {
				return invalidParamsError(fmt.Sprintf("%s must be of type %s", key, spec["type"]), "")
			}
		}
		break
	}
	return nil
}

func mcpToolDefinitions() []map[string]any {
	obj := func(props map[string]any, req ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			s["required"] = req
		}
		return s
	}
	str := map[string]any{"type": "string"}
	num := map[string]any{"type": "integer"}
	bl := map[string]any{"type": "boolean"}
	strings := map[string]any{"type": "array", "items": str}

	return []map[string]any{
		{"name": "remote_hosts", "description": "List SSH hosts by default. With a host, doctor inspects the running runtime and its version, and shutdown explicitly stops it so the next call can start the selected version.", "inputSchema": obj(map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"list", "doctor", "shutdown"}}, "host": str,
		})},
		{"name": "remote_workspace", "description": "List workspace configuration, register or replace it, reload its environment snapshot, or remove a workspace.", "inputSchema": obj(map[string]any{
			"host": str, "action": map[string]any{"type": "string", "enum": []string{"register", "list", "reload_env", "remove"}}, "name": str, "root_path": str,
			"env_config": obj(map[string]any{"setup_script": str, "shell": str, "vars": map[string]any{"type": "object", "additionalProperties": str}}),
		}, "host", "action")},
		{"name": "remote_read", "description": "Read paginated lines from a remote workspace file with sha256, encoding, and EOL.", "inputSchema": obj(map[string]any{
			"host": str, "workspace": str, "path": str, "offset": num, "limit": num, "max_bytes": num, "encoding": str,
		}, "host", "workspace", "path")},
		{"name": "remote_edit", "description": "Apply exact unique string replacement guarded by expected_hash; preserves EOL and BOM.", "inputSchema": obj(map[string]any{
			"host": str, "workspace": str, "path": str, "expected_hash": str, "old_text": str, "new_text": str, "replace_all": bl, "request_id": str, "encoding": str,
		}, "host", "workspace", "path", "expected_hash", "old_text", "new_text")},
		{"name": "remote_write", "description": "Atomically create or replace a remote workspace file guarded by expected_hash or expect_absent.", "inputSchema": obj(map[string]any{
			"host": str, "workspace": str, "path": str, "content": str, "expected_hash": str, "expect_absent": bl, "create_parents": bl, "request_id": str,
		}, "host", "workspace", "path", "content")},
		{"name": "remote_search", "description": "Search workspace files using ripgrep or builtin scanner with ignore rules and byte-capped UTF-8 lines.", "inputSchema": obj(map[string]any{
			"host": str, "workspace": str, "query": str, "path": str, "regex": bl, "case_sensitive": bl, "max_matches": num, "max_line_bytes": num, "globs": strings,
		}, "host", "workspace", "query")},
		{"name": "remote_glob", "description": "Find files matching a glob pattern inside a remote workspace.", "inputSchema": obj(map[string]any{
			"host": str, "workspace": str, "pattern": str, "max_results": num,
		}, "host", "workspace", "pattern")},
		{"name": "remote_run", "description": "Run a supervised command or PTY job on a host with request_id deduplication and disconnect survival.", "inputSchema": obj(map[string]any{
			"host": str, "workspace": str, "command": str, "argv": strings, "cwd": str, "pty": bl, "wait_timeout_ms": num, "execution_timeout_ms": num, "request_id": str,
			"env": map[string]any{"type": "object", "additionalProperties": str},
		}, "host")},
		{"name": "remote_job", "description": "Inspect, list, wait, read cursor logs, cancel, or send PTY input to a remote job.", "inputSchema": obj(map[string]any{
			"host": str, "action": str, "job_id": str, "stream": str, "cursor": num, "max_bytes": num, "wait_timeout_ms": num, "data": str,
		}, "host", "action")},
		{"name": "remote_transfer", "description": "Upload/download workspace files or register/download verified artifacts over binary streams.", "inputSchema": obj(map[string]any{
			"host": str, "action": map[string]any{"type": "string", "enum": []string{"upload", "download", "artifact_register", "artifact_download", "artifact_list"}}, "workspace": str, "remote_path": str, "local_path": str, "artifact_id": str, "job_id": str, "resume": bl, "request_id": str,
		}, "host", "action")},
		{"name": "remote_forward", "description": "Open, list, or close local-to-remote TCP port forwards over the existing multiplexed connection.", "inputSchema": obj(map[string]any{
			"host": str, "action": str, "listen_addr": str, "remote_addr": str, "forward_id": str,
		}, "action")},
		{"name": "remote_gui_observe", "description": "Capture a desktop or window and show the desktop-use notice. Pass usage_id to continue a specific use.", "inputSchema": obj(map[string]any{
			"host": str, "usage_id": str, "window_title": str, "include_controls": bl, "max_width": num, "format": str,
		}, "host")},
		{"name": "remote_gui_act", "description": "Perform GUI actions with shared-desktop protection. Restore or maximize a window-scoped snapshot. Re-observe the control before resuming partial or unverified keyboard input.", "inputSchema": obj(map[string]any{
			"host": str, "request_id": str, "snapshot_id": str, "session_epoch": str, "action": str, "control_ref": str, "x": num, "y": num, "text": str, "keys": str, "allow_real_input": bl, "observe_after": bl, "lease_duration_ms": num, "scroll_delta": num,
		}, "host", "snapshot_id", "action")},
		{"name": "remote_gui_lease", "description": "Begin or end desktop use, get status, or manage a short keyboard/mouse lease. Call end_use with the usage_id when the desktop part of the task is complete. After a user ends use, begin_use is required for a new task.", "inputSchema": obj(map[string]any{
			"host": str, "usage_id": str, "action": map[string]any{"type": "string", "enum": []string{"status", "acquire", "release", "begin_use", "end_use"}}, "duration_ms": num, "reason": str,
		}, "host", "action")},
		{"name": "remote_gui_wait", "description": "Wait for a window title or control name to appear on a target desktop.", "inputSchema": obj(map[string]any{
			"host": str, "usage_id": str, "window_title": str, "control_name": str, "timeout_ms": num, "poll_ms": num,
		}, "host")},
	}
}
