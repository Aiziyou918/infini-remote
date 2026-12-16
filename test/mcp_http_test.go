package test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/transport"
)

func TestGeminiLocalProject(t *testing.T) {
	rw, rwd := buildBinaries(t)
	dir, project := filepath.Join(t.TempDir(), "auth"), t.TempDir()
	const origin = "https://mcp.example.org"
	const redirect = "https://oauth-redirect.googleusercontent.com/r/infini-test"
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, rw, "mcp-http", "--listen", "127.0.0.1:0", "--public-url", origin, "--auth-dir", dir, "--local-root", project, "--access", "project")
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
		st, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		opts := transport.DialOptions{DirectCommand: []string{rwd, "connect", "--stdio", "--state-dir", filepath.Join(dir, "rwd")}}
		if sess, err := transport.Dial(st, opts); err == nil {
			_ = sess.Call(st, "system.shutdown", nil, nil)
			_ = sess.Close()
			time.Sleep(300 * time.Millisecond)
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
	if err := exec.CommandContext(ctx, rw, "mcp-pair", "--auth-dir", dir, "--revoke").Run(); err != nil {
		t.Fatal(err)
	}
	post("/mcp", "{}", 401, nil)
}
