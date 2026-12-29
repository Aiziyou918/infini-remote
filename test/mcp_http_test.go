package test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

func TestGeminiLocalProject(t *testing.T) {
	rw, rwd := buildBinaries(t)
	for _, access := range []string{"project", "full"} {
		t.Run(access, func(t *testing.T) { testGeminiAccess(t, rw, rwd, access) })
	}
}

func testGeminiAccess(t *testing.T, rw, rwd, access string) {
	// The HTTP gateway resolves the directory before deriving the IPC endpoint.
	// Windows runners may use a short (8.3) temp path for the same directory.
	temp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, project := filepath.Join(temp, "auth"), t.TempDir()
	const origin = "https://mcp.example.org"
	const redirect = "https://oauth-redirect.googleusercontent.com/r/infini-test"
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, rw, "mcp-http", "--listen", "127.0.0.1:0", "--public-url", origin, "--auth-dir", dir, "--local-root", project, "--access", access)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		st, stop := context.WithTimeout(context.Background(), 12*time.Second)
		defer stop()
		opts := transport.DialOptions{DirectCommand: []string{rwd, "connect", "--stdio", "--state-dir", filepath.Join(dir, "rwd")}}
		sess, err := transport.Dial(st, opts)
		if err != nil {
			t.Errorf("connecting to test runtime for cleanup: %v", err)
			return
		}
		defer sess.Close()
		if err := sess.Call(st, "system.shutdown", nil, nil); err != nil {
			t.Errorf("stopping test runtime: %v", err)
			return
		}
		select {
		case <-sess.Done():
		case <-st.Done():
			t.Error("test runtime did not stop")
		}
	}()
	line, err := bufio.NewReader(stderr).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "Infini Remote MCP on 127.0.0.1:") {
		t.Fatalf("start: %v %s", err, line)
	}
	base := "http://" + strings.Fields(line)[4]
	client := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	var bearer string
	post := func(path, body string, status int, out any) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "POST", base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "mcp.example.org"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Origin", origin)
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if strings.HasPrefix(body, "{") {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("expected %d got %d on %s", status, resp.StatusCode, req.URL.Path)
		}
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
		return resp
	}
	post("/mcp", "{}", 401, nil)
	var registration struct {
		ID string `json:"client_id"`
	}
	post("/register", `{"token_endpoint_auth_method":"none","redirect_uris":["`+redirect+`"]}`, 201, &registration)
	code, err := exec.CommandContext(ctx, rw, "mcp-pair", "--auth-dir", dir).Output()
	if err != nil {
		t.Fatal(err)
	}
	proof := strings.Repeat("A", 48)
	hash := sha256.Sum256([]byte(proof))
	q := url.Values{"client_id": {registration.ID}, "redirect_uri": {redirect}, "response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}}
	cb, err := post("/authorize?"+q.Encode(), "pairing_code="+strings.TrimSpace(string(code)), 303, nil).Location()
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {registration.ID}, "redirect_uri": {redirect}, "code_verifier": {proof}, "code": {cb.Query().Get("code")}}
	var token struct {
		Access string `json:"access_token"`
	}
	post("/token", form.Encode(), 200, &token)
	bearer = token.Access
	var list struct {
		Result struct{ Tools []struct{ Name string } }
	}
	post("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 200, &list)
	want := []string{
		"remote_read", "remote_search", "remote_glob", "remote_edit", "remote_write",
		"remote_run", "remote_job",
	}
	if access == "full" {
		want = append(want, "remote_hosts", "remote_workspace", "remote_transfer", "remote_forward",
			"remote_gui_observe", "remote_gui_act", "remote_gui_batch", "remote_gui_wait", "remote_gui_lease", "remote_gui_browser")
	}
	var got []string
	for _, tool := range list.Result.Tools {
		got = append(got, tool.Name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s grant: expected tools %v, got %v", access, want, got)
	}
	call := func(tool, args string, wantError bool) string {
		t.Helper()
		var reply struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		post("/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, args), 200, &reply)
		if reply.Result.IsError != wantError || len(reply.Result.Content) != 1 {
			t.Fatalf("unexpected %s response %+v", tool, reply)
		}
		return reply.Result.Content[0].Text
	}
	call("remote_write", `{"path":"note.txt","content":"hello","expect_absent":true}`, false)
	call("remote_read", `{"path":"../outside.txt"}`, true)
	call("remote_write", `{"path":"note.txt","content":"oops","expect_absent":true}`, true)
	read := call("remote_read", `{"path":"note.txt"}`, false)
	var file struct{ SHA256 string }
	if err := json.Unmarshal([]byte(read), &file); err != nil {
		t.Fatal(err)
	}
	call("remote_edit", `{"path":"note.txt","expected_hash":"`+file.SHA256+`","old_text":"hello","new_text":"project"}`, false)
	if data, err := os.ReadFile(filepath.Join(project, "note.txt")); err != nil || string(data) != "project" {
		t.Fatalf("edit: %s %v", data, err)
	}
	for tool, args := range map[string]string{"remote_search": `{"query":"project"}`, "remote_glob": `{"pattern":"*.txt"}`} {
		if !strings.Contains(call(tool, args, false), "note.txt") {
			t.Fatal(tool)
		}
	}
	job := call("remote_run", `{"command":"echo mcp-test","wait_timeout_ms":10000}`, false)
	var result struct {
		Job struct {
			ID string `json:"job_id"`
		}
	}
	if err := json.Unmarshal([]byte(job), &result); err != nil || result.Job.ID == "" {
		t.Fatal(job)
	}
	logs := call("remote_job", `{"action":"logs","job_id":"`+result.Job.ID+`"}`, false)
	if !strings.Contains(logs, "mcp-test") {
		t.Fatal(logs)
	}
	if access == "full" {
		testGeminiHostTools(t, dir, call)
		testGeminiDesktop(t, dir, rwd, post)
	}
	if err := exec.CommandContext(ctx, rw, "mcp-pair", "--auth-dir", dir, "--revoke").Run(); err != nil {
		t.Fatal(err)
	}
	post("/mcp", "{}", 401, nil)
}

// Use the actual gateway, rwd, IPC and image stream, without touching a user's desktop.
func testGeminiDesktop(t *testing.T, dir, rwd string, post func(string, string, int, any) *http.Response) {
	t.Helper()
	ep, err := platform.GUIWorkerEndpoint(filepath.Join(dir, "rwd"))
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(rwd)
	if err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(bin))
	listener, err := platform.NewLocalIPC().Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	const img = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	snapshot := protocol.GUIObserveResult{SnapshotID: "snap", UsageID: "use", SessionEpoch: "epoch", ImageToken: "fixture", ImageMime: "image/png"}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			var req protocol.RPCRequest
			if json.NewDecoder(conn).Decode(&req) != nil {
				conn.Close()
				continue
			}
			var result any
			switch req.Method {
			case "worker.ping":
				result = map[string]any{
					"available": true, "desktop_mode": "background", "session_epoch": snapshot.SessionEpoch,
					"rwd_hash": hash, "rwd_version": protocol.BuildVersion,
				}
			case "gui.observe":
				result = map[string]any{"result": snapshot, "raw_image": img}
			case "gui.act":
				var p protocol.GUIActParams
				if json.Unmarshal(req.Params, &p) == nil && p.SnapshotID == "snap" && p.Action == "invoke" && p.ControlRef == "ok" && !p.AllowRealInput {
					result = map[string]any{"result": protocol.GUIActResult{Delivered: true, ObservedAfter: &snapshot}, "raw_image": img}
				}
			case "gui.wait":
				result = map[string]any{"matched": true, "snapshot": snapshot, "raw_image": img}
			case "gui.use_end":
				var p protocol.GUILeaseParams
				if json.Unmarshal(req.Params, &p) == nil && p.UsageID == "use" {
					result = protocol.GUILeaseStatus{SessionEpoch: "epoch"}
				}
			}
			_ = json.NewEncoder(conn).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			conn.Close()
		}
	}()
	for _, tc := range []struct{ name, args, want string }{
		{"observe", `{"window_title":"Fixture"}`, `"snapshot_id":"snap"`},
		{"act", `{"snapshot_id":"snap","action":"invoke","control_ref":"ok","observe_after":true}`, `"delivered":true`},
		{"wait", `{"control_name":"Done","timeout_ms":500}`, `"matched":true`},
		{"lease", `{"action":"end_use","usage_id":"use"}`, `"session_epoch":"epoch"`},
	} {
		var reply struct {
			Result struct {
				IsError bool
				Content []struct{ Type, Text, Data, MimeType string }
			}
		}
		post("/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"remote_gui_%s","arguments":%s}}`, tc.name, tc.args), 200, &reply)
		parts := reply.Result.Content
		if reply.Result.IsError || len(parts) == 0 || !strings.Contains(parts[0].Text, tc.want) {
			t.Fatalf("desktop %s: %+v", tc.name, parts)
		}
		if tc.name != "lease" && (len(parts) != 2 || parts[1].Type != "image" || parts[1].MimeType != "image/png" || parts[1].Data != img) {
			t.Fatalf("missing or corrupted desktop image after %s: %+v", tc.name, parts)
		}
	}
}

func testGeminiHostTools(t *testing.T, dir string, call func(string, string, bool) string) {
	t.Helper()
	var target struct {
		Workspace string `json:"default_workspace"`
	}
	if err := json.Unmarshal([]byte(call("remote_hosts", "{}", false)), &target); err != nil || target.Workspace == "" {
		t.Fatal("missing default workspace")
	}
	call("remote_hosts", `{"action":"doctor"}`, false)
	call("remote_workspace", `{"action":"remove","name":"`+target.Workspace+`"}`, true)
	ws := t.TempDir()
	payload, err := json.Marshal(map[string]string{"name": "extra", "action": "register", "root_path": ws})
	if err != nil {
		t.Fatal(err)
	}
	call("remote_workspace", string(payload), false)
	call("remote_workspace", `{"action":"reload_env","name":"extra"}`, false)
	call("remote_transfer", `{"action":"download","remote_path":"note.txt","local_path":"../escape"}`, true)
	call("remote_transfer", `{"action":"download","remote_path":"note.txt","local_path":"copy.txt"}`, false)
	call("remote_transfer", `{"action":"upload","workspace":"extra","remote_path":"out.txt","local_path":"copy.txt"}`, false)
	for _, path := range []string{filepath.Join(ws, "out.txt"), filepath.Join(dir, "transfers", "copy.txt")} {
		if b, err := os.ReadFile(path); err != nil || string(b) != "project" {
			t.Fatalf("wrong copy: %s %v", b, err)
		}
	}
	call("remote_read", `{"workspace":"extra","path":"out.txt"}`, false)
	call("remote_workspace", `{"action":"remove","name":"extra"}`, false)
	call("remote_forward", `{"action":"open","listen_addr":"0.0.0.0:0","remote_addr":"127.0.0.1:80"}`, true)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer s.Close()
	var fwd struct {
		ID      string `json:"forward_id"`
		Address string `json:"listen_addr"`
	}
	raw := call("remote_forward", `{"action":"open","remote_addr":"`+s.Listener.Addr().String()+`"}`, false)
	if err := json.Unmarshal([]byte(raw), &fwd); err != nil || fwd.ID == "" {
		t.Fatal(raw)
	}
	host, _, err := net.SplitHostPort(fwd.Address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		t.Fatal(raw)
	}
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := c.Get("http://" + fwd.Address)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("forward: %d", resp.StatusCode)
	}
	call("remote_forward", `{"action":"close","forward_id":"`+fwd.ID+`"}`, false)
	call("remote_hosts", `{"action":"shutdown"}`, false)
	call("remote_read", `{"path":"note.txt"}`, false)
}
