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
	"os"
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
	if err := parseFlags(fs, args); err != nil {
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
		// Notifications have no ID and require no response.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		active.Go(func() {
			defer func() { <-slots }()
			resp := m.handleMCPRequest(ctx, req)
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
		return mcpResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": mcpToolDefinitions()}}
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
		_ = json.Unmarshal(rawArgs, &args)
	}
	if args == nil {
		args = map[string]any{}
	}

	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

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
		_ = json.Unmarshal(rawArgs, &p)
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
		_ = json.Unmarshal(rawArgs, &p)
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
		_ = json.Unmarshal(rawArgs, &p)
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
		var p protocol.JobStartParams
		_ = json.Unmarshal(rawArgs, &p)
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
			_ = json.Unmarshal(rawArgs, &p)
			var out protocol.JobListResult
			if err := sess.Call(cctx, "job.list", p, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "wait":
			var p protocol.JobWaitParams
			_ = json.Unmarshal(rawArgs, &p)
			var out protocol.JobStartResult
			if err := sess.Call(cctx, "job.wait", p, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		case "logs":
			var p protocol.JobLogsParams
			_ = json.Unmarshal(rawArgs, &p)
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
			_ = json.Unmarshal(rawArgs, &p)
			var out map[string]any
			if err := sess.Call(cctx, "job.input", p, &out); err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(out)
		default:
			return mcpErr(fmt.Errorf("unknown job action %q", action))
		}

	case "remote_transfer":
		sess, err := m.getSession(cctx, strArg(args, "host"))
		if err != nil {
			return mcpErr(err)
		}
		action := strArg(args, "action")
		switch action {
		case "upload":
			ack, err := transport.UploadFile(cctx, sess, strArg(args, "workspace"), strArg(args, "remote_path"), strArg(args, "local_path"), strArg(args, "request_id"), boolArg(args, "resume"), true)
			if err != nil {
				return mcpErr(err)
			}
			return mcpJSONOK(ack)
		case "download":
			res, err := transport.DownloadFile(cctx, sess, strArg(args, "workspace"), strArg(args, "remote_path"), strArg(args, "local_path"), boolArg(args, "resume"))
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
		case "artifact_download":
			res, err := transport.DownloadArtifact(cctx, sess, strArg(args, "artifact_id"), strArg(args, "local_path"), true)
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
			sess, err := m.getSession(cctx, host)
			if err != nil {
				return mcpErr(err)
			}
			listenAddr := strArg(args, "listen_addr")
			if listenAddr == "" {
				listenAddr = "127.0.0.1:0"
			}
			remoteAddr := strArg(args, "remote_addr")
			pf, err := transport.StartPortForward(context.Background(), sess, listenAddr, remoteAddr)
			if err != nil {
				return mcpErr(err)
			}
			id := "fwd-" + uuid.NewString()[:8]
			m.mu.Lock()
			m.forwards[id] = pf
			m.mu.Unlock()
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
		_ = json.Unmarshal(rawArgs, &p)
		var out protocol.GUIObserveResult
		if err := sess.Call(cctx, "gui.observe", p, &out); err != nil {
			return mcpErr(err)
		}
		metaBytes, _ := json.Marshal(out)
		contents := []mcpContent{{Type: "text", Text: string(metaBytes)}}
		if out.ImageToken != "" {
			if imgData, _, derr := transport.DownloadGUIImage(sess, out.ImageToken); derr == nil && len(imgData) > 0 {
				contents = append(contents, mcpContent{
					Type:     "image",
					MimeType: out.ImageMime,
					Data:     base64.StdEncoding.EncodeToString(imgData),
				})
			}
		}
		return mcpCallResult{Content: contents}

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
		metaBytes, _ := json.Marshal(out)
		contents := []mcpContent{{Type: "text", Text: string(metaBytes)}}
		if out.ObservedAfter != nil && out.ObservedAfter.ImageToken != "" {
			if imgData, _, derr := transport.DownloadGUIImage(sess, out.ObservedAfter.ImageToken); derr == nil && len(imgData) > 0 {
				contents = append(contents, mcpContent{
					Type:     "image",
					MimeType: out.ObservedAfter.ImageMime,
					Data:     base64.StdEncoding.EncodeToString(imgData),
				})
			}
		}
		return mcpCallResult{Content: contents}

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
		_ = json.Unmarshal(rawArgs, &p)
		var out protocol.GUIWaitResult
		if err := sess.Call(cctx, "gui.wait", p, &out); err != nil {
			return mcpErr(err)
		}
		return mcpJSONOK(out)

	default:
		return mcpErr(fmt.Errorf("unknown tool: %s", name))
	}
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
			"host": str, "workspace": str, "query": str, "path": str, "regex": bl, "case_sensitive": bl, "max_matches": num, "max_line_bytes": num,
		}, "host", "workspace", "query")},
		{"name": "remote_glob", "description": "Find files matching a glob pattern inside a remote workspace.", "inputSchema": obj(map[string]any{
			"host": str, "workspace": str, "pattern": str, "max_results": num,
		}, "host", "workspace", "pattern")},
		{"name": "remote_run", "description": "Run a supervised command or PTY job on a host with request_id deduplication and disconnect survival.", "inputSchema": obj(map[string]any{
			"host": str, "workspace": str, "command": str, "cwd": str, "pty": bl, "wait_timeout_ms": num, "execution_timeout_ms": num, "request_id": str,
			"env": map[string]any{"type": "object", "additionalProperties": str},
		}, "host", "command")},
		{"name": "remote_job", "description": "Inspect, list, wait, read cursor logs, cancel, or send PTY input to a remote job.", "inputSchema": obj(map[string]any{
			"host": str, "action": str, "job_id": str, "stream": str, "cursor": num, "max_bytes": num, "wait_timeout_ms": num, "data": str,
		}, "host", "action")},
		{"name": "remote_transfer", "description": "Upload/download workspace files or register/download verified artifacts over binary streams.", "inputSchema": obj(map[string]any{
			"host": str, "action": str, "workspace": str, "remote_path": str, "local_path": str, "artifact_id": str, "job_id": str, "resume": bl,
		}, "host", "action")},
		{"name": "remote_forward", "description": "Open, list, or close local-to-remote TCP port forwards over the existing multiplexed connection.", "inputSchema": obj(map[string]any{
			"host": str, "action": str, "listen_addr": str, "remote_addr": str, "forward_id": str,
		}, "action")},
		{"name": "remote_gui_observe", "description": "Capture a desktop or window and show the desktop-use notice. Pass usage_id to continue a specific use.", "inputSchema": obj(map[string]any{
			"host": str, "usage_id": str, "window_title": str, "include_controls": bl, "max_width": num, "format": str,
		}, "host")},
		{"name": "remote_gui_act", "description": "Perform GUI actions with shared-desktop protection. Restore or maximize a window-scoped snapshot. Re-observe the control before resuming partial or unverified keyboard input.", "inputSchema": obj(map[string]any{
			"host": str, "request_id": str, "snapshot_id": str, "session_epoch": str, "action": str, "control_ref": str, "x": num, "y": num, "text": str, "keys": str, "allow_real_input": bl, "observe_after": bl, "lease_duration_ms": num,
		}, "host", "snapshot_id", "action")},
		{"name": "remote_gui_lease", "description": "Begin or end desktop use, get status, or manage a short keyboard/mouse lease. Call end_use with the usage_id when the desktop part of the task is complete. After a user ends use, begin_use is required for a new task.", "inputSchema": obj(map[string]any{
			"host": str, "usage_id": str, "action": map[string]any{"type": "string", "enum": []string{"status", "acquire", "release", "begin_use", "end_use"}}, "duration_ms": num, "reason": str,
		}, "host", "action")},
		{"name": "remote_gui_wait", "description": "Wait for a window title or control name to appear on a target desktop.", "inputSchema": obj(map[string]any{
			"host": str, "usage_id": str, "window_title": str, "control_name": str, "timeout_ms": num,
		}, "host")},
	}
}
