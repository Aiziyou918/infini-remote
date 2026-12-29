package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func rpcHTTP(t *testing.T, h http.Handler, msg string, status int) mcpResponse {
	t.Helper()
	r := httptest.NewRequest("POST", "https://mcp.example.com/mcp", strings.NewReader(msg))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2025-11-25")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s: got %d %s", msg, w.Code, w.Body.String())
	}
	var resp mcpResponse
	if status == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%v %s", err, w.Body.String())
		}
	}
	return resp
}

func TestMCPHTTPAccess(t *testing.T) {
	srv := NewMCPServer(globalConfig{SSHBin: "missing-ssh-never-dialed"}, nil)
	defer srv.Close()
	orig, _ := json.Marshal(srv.handleMCPRequest(context.Background(), mcpRequest{Method: "tools/list"}))
	for access, count := range map[string]int{"read": 3, "write": 5, "project": 7, "full": len(mcpTools)} {
		p := httpProject{server: srv, host: "alias", workspace: "project", access: access}
		h := p.handler()
		init := rpcHTTP(t, h, `{"jsonrpc":"2.0","method":"initialize","id":1,"params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, 200)
		if init.Error != nil || init.Result.(map[string]any)["protocolVersion"] != "2025-11-25" {
			t.Fatalf("init: %+v", init)
		}
		if strings.Contains(init.Result.(map[string]any)["instructions"].(string), "include_image_base64") != (access == "full") {
			t.Fatalf("image instructions exposed incorrectly: %s", access)
		}
		rpcHTTP(t, h, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, 202)
		list := rpcHTTP(t, h, `{"jsonrpc":"2.0","method":"tools/list","id":2}`, 200)
		tools := list.Result.(map[string]any)["tools"].([]any)
		if len(tools) != count {
			t.Fatalf("%s: got %d tools", access, len(tools))
		}
		for _, raw := range tools {
			tool := raw.(map[string]any)
			props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
			if tool["name"] == "remote_gui_observe" && (props["include_image_base64"] == nil || props["quality"] == nil) {
				t.Fatal("missing inline options")
			}
			if access != "full" && props["workspace"] != nil || props["host"] != nil {
				t.Fatal("host/workspace exposed")
			}
			if access == "read" && tool["annotations"].(map[string]any)["readOnlyHint"] != true {
				t.Fatal("not read-only")
			}
		}
		for _, args := range []string{`"host":"bad"`, `"Workspace":"other"`, `"workspace":"evil"`, `"max_bytes":999999999`} {
			if access == "full" && strings.HasPrefix(args, `"workspace":`) {
				continue
			}
			call := rpcHTTP(t, h, `{"jsonrpc":"2.0","method":"tools/call","id":3,"params":{"name":"remote_read","arguments":{"path":"foo",`+args+`}}}`, 200)
			if call.Error == nil && call.Result.(map[string]any)["isError"] != true {
				t.Fatal("should reject " + args)
			}
			marshaled, _ := json.Marshal(call)
			if strings.Contains(string(marshaled), "missing-ssh") {
				t.Fatalf("unexpected connection: %s", marshaled)
			}
		}
		for _, name := range []string{"remote_hosts", "remote_workspace", "remote_gui_act", "remote_gui_batch", "remote_gui_browser", "remote_forward", "remote_transfer", "remote_run", "remote_write"} {
			if access == "full" || name == "remote_run" && access == "project" || name == "remote_write" && access != "read" {
				continue
			}
			call := rpcHTTP(t, h, `{"jsonrpc":"2.0","method":"tools/call","id":4,"params":{"name":"`+name+`","arguments":{}}}`, 200)
			if call.Error == nil {
				t.Fatalf("unexpected tool available: %s", name)
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "https://mcp.example.com/mcp", nil))
		if w.Code != 405 {
			t.Fatalf("GET returned %d", w.Code)
		}
	}
	now, _ := json.Marshal(srv.handleMCPRequest(context.Background(), mcpRequest{Method: "tools/list"}))
	if string(orig) != string(now) {
		t.Fatal("HTTP server mutated the stdio tools")
	}
}

func TestHTTPDesktopContent(t *testing.T) {
	res, err := toHTTPResult(mcpCallResult{Content: []mcpContent{
		{Type: "text", Text: "snapshot"}, {Type: "image", Data: "aW1hZ2U=", MimeType: "image/png"}, {Type: "text", Text: "warning"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(res)
	if err != nil || len(res.Content) != 3 || !strings.Contains(string(data), `"data":"aW1hZ2U="`) || !strings.Contains(string(data), `"mimeType":"image/png"`) || !strings.Contains(string(data), "warning") {
		t.Fatalf("lost desktop content: %s, %v", data, err)
	}
	if _, err := toHTTPResult(mcpCallResult{Content: []mcpContent{{Type: "image", Data: "!"}}}); err == nil {
		t.Fatal("malformed image")
	}
}

func TestMCPHTTPRejectsInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"--listen", "0.0.0.0:18000", "--local-root", dir},
		{"--local-root", dir},
		{"--access", "all", "--host", "test", "--workspace", "test"},
		{"--host", "example"},
		{"--local-root", dir, "--host", "example"},
	} {
		if err := cmdMCPHTTP(globalConfig{}, append([]string{"--auth-dir", dir, "--public-url", "https://example.org"}, args...)); err == nil {
			t.Fatalf("expected failure for %v", args)
		}
	}
}
