package test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

func buildBinaries(t *testing.T) (rwBin, rwdBin string) {
	t.Helper()
	dir := t.TempDir()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	rwBin = filepath.Join(dir, "rw"+ext)
	rwdBin = filepath.Join(dir, "rwd"+ext)

	if out, err := exec.Command("go", "build", "-o", rwdBin, "../cmd/rwd").CombinedOutput(); err != nil {
		t.Fatalf("build rwd: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("go", "build", "-o", rwBin, "../cmd/rw").CombinedOutput(); err != nil {
		t.Fatalf("build rw: %v\n%s", err, string(out))
	}
	return rwBin, rwdBin
}

func TestSelectedRWDBinaryRequiresExplicitServeRestart(t *testing.T) {
	rwBinary, oldBinary := buildBinaries(t)
	newBinary := filepath.Join(t.TempDir(), filepath.Base(oldBinary))
	const newVersion = "upgrade-regression-v2"
	build := exec.Command("go", "build", "-ldflags",
		"-X github.com/infini-remote/infini-remote/pkg/protocol.BuildVersion="+newVersion, "-o", newBinary, "../cmd/rwd")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build second rwd: %v\n%s", err, out)
	}
	newBytes, err := os.ReadFile(newBinary)
	if err != nil {
		t.Fatal(err)
	}
	newHash := fmt.Sprintf("%x", sha256.Sum256(newBytes))
	stateDir := t.TempDir()
	options := func(binary string) transport.DialOptions {
		return transport.DialOptions{LocalRWDBinPath: binary, DirectCommand: []string{binary, "connect", "--stdio", "--state-dir", stateDir}}
	}
	shutdown := options(newBinary)
	shutdown.AllowServeBinaryMismatch = true
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if sess, err := transport.Dial(ctx, shutdown); err == nil {
			_ = sess.Call(ctx, "system.shutdown", nil, nil)
			_ = sess.Close()
			time.Sleep(220 * time.Millisecond)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	old, err := transport.Dial(ctx, options(oldBinary))
	if err != nil {
		t.Fatal(err)
	}
	oldHash := old.Meta.RWDHash
	_ = old.Close()

	_, err = transport.Dial(ctx, options(newBinary))
	var mismatch *protocol.RPCError
	if !errors.As(err, &mismatch) || mismatch.Code != protocol.ErrVersionMismatch ||
		mismatch.Details["running_rwd_hash"] != oldHash || mismatch.Details["expected_rwd_hash"] != newHash {
		t.Fatalf("new connector silently accepted old serve: %v", err)
	}
	direct := fmt.Sprintf("%s connect --stdio --state-dir %s", newBinary, stateDir)
	doctor := runRWJSON(t, rwBinary, direct, "--local-rwd-bin", newBinary, "doctor", "local")
	doctorJSON, _ := json.Marshal(doctor)
	if doctor["ok"] != true || !bytes.Contains(doctorJSON, []byte(`"name":"serve_binary","status":"WARN"`)) ||
		!bytes.Contains(doctorJSON, []byte(newHash)) {
		t.Fatalf("doctor did not explain why the old serve was running: %s", doctorJSON)
	}
	hosts, err := json.Marshal(map[string][]string{"local": options(newBinary).DirectCommand})
	if err != nil {
		t.Fatal(err)
	}
	mcp := exec.CommandContext(ctx, rwBinary, "--local-rwd-bin", newBinary, "mcp-serve", "--direct-hosts-json", string(hosts))
	in, err := mcp.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := mcp.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := mcp.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in.Close()
		_ = mcp.Wait()
	}()
	encoder, decoder := json.NewEncoder(in), json.NewDecoder(out)
	id := 0
	call := func(tool, action string, wantError bool) string {
		t.Helper()
		id++
		if err := encoder.Encode(map[string]any{
			"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{
				"name": tool, "arguments": map[string]any{"host": "local", "action": action},
			},
		}); err != nil {
			t.Fatal(err)
		}
		var response struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := decoder.Decode(&response); err != nil {
			t.Fatalf("%s/%s: %v", tool, action, err)
		}
		if response.Result.IsError != wantError || len(response.Result.Content) != 1 {
			t.Fatalf("unexpected %s/%s result: %+v", tool, action, response.Result)
		}
		return response.Result.Content[0].Text
	}
	if msg := call("remote_workspace", "list", true); !strings.Contains(msg, "E_VERSION_MISMATCH") || !strings.Contains(msg, "remote_hosts") {
		t.Fatalf("MCP mismatch did not explain the recovery path: %s", msg)
	}
	if msg := call("remote_hosts", "doctor", false); !strings.Contains(msg, "serve_binary") || !strings.Contains(msg, oldHash) || !strings.Contains(msg, newHash) {
		t.Fatalf("MCP doctor did not report the old and selected binary hashes: %s", msg)
	}
	if msg := call("remote_hosts", "shutdown", false); !strings.Contains(msg, `"stopped":true`) {
		t.Fatalf("MCP did not report the old runtime had stopped: %s", msg)
	}
	call("remote_workspace", "list", false)
	if msg := call("remote_hosts", "doctor", false); !strings.Contains(msg, newVersion) || strings.Contains(msg, "serve_binary") {
		t.Fatalf("the MCP session did not switch to the selected version: %s", msg)
	}
}

func runRWJSON(t *testing.T, rwBin string, directCmd string, args ...string) map[string]any {
	t.Helper()
	full := append([]string{"--json", "--direct-cmd", directCmd}, args...)
	out, err := exec.Command(rwBin, full...).CombinedOutput()
	var parsed map[string]any
	if uerr := json.Unmarshal(out, &parsed); uerr != nil {
		t.Fatalf("rw %v non-JSON output (err=%v): %s", args, err, string(out))
	}
	return parsed
}

// TestEndToEndEditBuildRecoverArtifact verifies the full P0/P1 workflow using real compiled rw + rwd binaries:
// register workspace -> read -> edit -> compile Go program -> disconnect -> reconnect by job_id -> download verified artifact.
func TestEndToEndEditBuildRecoverArtifact(t *testing.T) {
	rwBin, rwdBin := buildBinaries(t)
	stateDir := t.TempDir()
	wsDir := t.TempDir()
	outDir := t.TempDir()

	// Create a tiny Go program inside the target workspace.
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module demoapp\n\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "main.go"), []byte("package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"VERSION_OLD\")\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	directCmd := fmt.Sprintf("%s connect --stdio --state-dir %s", rwdBin, stateDir)

	// Make sure we cleanly stop the auto-started rwd serve daemon so Windows can clean up temp binaries.
	defer func() {
		_ = exec.Command(rwBin, "--direct-cmd", directCmd, "shutdown", "local").Run()
		time.Sleep(250 * time.Millisecond)
	}()

	// 1. Verify --help exits cleanly (not E_INTERNAL) and unknown GUI flags return E_INVALID_PARAMS.
	if out, err := exec.Command(rwBin, "run", "--help").CombinedOutput(); err != nil || strings.Contains(string(out), "E_INTERNAL") {
		t.Fatalf("rw run --help failed: err=%v out=%s", err, string(out))
	}
	badGUI := runRWJSON(t, rwBin, directCmd, "gui", "observe", "local", "--unknown-flag", "800")
	if badGUI["ok"] != false || badGUI["error"].(map[string]any)["code"] != "E_INVALID_PARAMS" {
		t.Fatalf("expected E_INVALID_PARAMS on unknown gui observe flag, got %+v", badGUI)
	}

	// 1b. rw doctor (auto-starts rwd serve via rwd connect --stdio!).
	doc := runRWJSON(t, rwBin, directCmd, "doctor", "local")
	if doc["ok"] != true {
		t.Fatalf("rw doctor failed: %+v", doc)
	}

	// 2. Register workspace.
	reg := runRWJSON(t, rwBin, directCmd, "workspace", "add", "local", "demo", wsDir)
	if reg["ok"] != true {
		t.Fatalf("workspace add failed: %+v", reg)
	}
	localUpload := filepath.Join(outDir, "upload.txt")
	if err := os.WriteFile(localUpload, []byte("round-trip upload\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if upload := runRWJSON(t, rwBin, directCmd, "upload", "local", "demo", "upload.txt", localUpload); upload["ok"] != true {
		t.Fatalf("rw upload failed: %+v", upload)
	}
	localDownload := filepath.Join(outDir, "download.txt")
	if download := runRWJSON(t, rwBin, directCmd, "download", "local", "demo", "upload.txt", localDownload); download["ok"] != true {
		t.Fatalf("rw download failed: %+v", download)
	}
	if data, err := os.ReadFile(localDownload); err != nil || string(data) != "round-trip upload\n" {
		t.Fatalf("upload/download content = %q, %v", data, err)
	}

	// 3. Read main.go and obtain sha256.
	rd := runRWJSON(t, rwBin, directCmd, "read", "local", "demo", "main.go")
	if rd["ok"] != true {
		t.Fatalf("read failed: %+v", rd)
	}
	sha := rd["result"].(map[string]any)["sha256"].(string)

	// 4. Edit main.go guarded by sha256.
	ed := runRWJSON(t, rwBin, directCmd, "edit", "--hash", sha, "--old", "VERSION_OLD", "--new", "VERSION_NEW_E2E", "local", "demo", "main.go")
	if ed["ok"] != true {
		t.Fatalf("edit failed: %+v", ed)
	}

	// 5. Run real `go build` as an async job (--wait-ms 0), then reconnect in a NEW rw process to wait + read logs!
	artifactName := "demoapp"
	if runtime.GOOS == "windows" {
		artifactName = "demoapp.exe"
	}
	runRes := runRWJSON(t, rwBin, directCmd, "run", "--workspace", "demo", "--wait-ms", "0", "local", "go", "build", "-o", artifactName, ".")
	if runRes["ok"] != true {
		t.Fatalf("rw run failed: %+v", runRes)
	}
	jobID := runRes["result"].(map[string]any)["job"].(map[string]any)["job_id"].(string)

	// Reconnect via fresh `rw` invocation using original job_id!
	waitRes := runRWJSON(t, rwBin, directCmd, "job", "wait", "local", "--wait-ms", "30000", jobID)
	if waitRes["ok"] != true {
		t.Fatalf("rw job wait failed: %+v", waitRes)
	}
	jobState := waitRes["result"].(map[string]any)["job"].(map[string]any)["state"].(string)
	if jobState != "succeeded" {
		t.Fatalf("expected build succeeded, got %s: %+v", jobState, waitRes)
	}

	// 6. Register and download verified build artifact, then execute it locally to verify!
	artReg := runRWJSON(t, rwBin, directCmd, "artifact", "register", "local", "demo", artifactName, jobID)
	if artReg["ok"] != true {
		t.Fatalf("artifact register failed: %+v", artReg)
	}
	artID := artReg["result"].(map[string]any)["artifact_id"].(string)
	localArtifact := filepath.Join(outDir, artifactName)
	artGet := runRWJSON(t, rwBin, directCmd, "artifact", "get", "local", artID, localArtifact)
	if artGet["ok"] != true {
		t.Fatalf("artifact get failed: %+v", artGet)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(localArtifact, 0755)
	}
	out, err := exec.Command(localArtifact).CombinedOutput()
	if err != nil {
		t.Fatalf("run downloaded artifact failed: %v (%s)", err, string(out))
	}
	if !strings.Contains(string(out), "VERSION_NEW_E2E") {
		t.Fatalf("artifact output mismatch: got %q", string(out))
	}
}

// TestMultiHostMCPSession proves a single `rw mcp-serve` session orchestrates TWO independent target hosts
// concurrently (edit on host-a, run & port-forward on host-b, search without ripgrep).
func TestMultiHostMCPSession(t *testing.T) {
	rwBin, rwdBin := buildBinaries(t)
	stateA, stateB := t.TempDir(), t.TempDir()
	wsA, wsB := t.TempDir(), t.TempDir()

	if err := os.WriteFile(filepath.Join(wsA, "hello.txt"), []byte("from host A: OLD\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "notes.txt"), []byte("target token: HOST_B_SECRET\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Start a local echo server to test remote_forward through MCP.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, aerr := echoLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 64)
				n, _ := conn.Read(buf)
				_, _ = conn.Write(bytes.ToUpper(buf[:n]))
			}(c)
		}
	}()

	directHosts := map[string][]string{
		"host-a": {rwdBin, "connect", "--stdio", "--state-dir", stateA},
		"host-b": {rwdBin, "connect", "--stdio", "--state-dir", stateB},
	}
	directJSON, _ := json.Marshal(directHosts)

	cmd := exec.Command(rwBin, "mcp-serve", "--direct-hosts-json", string(directJSON))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start mcp-serve: %v", err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = exec.Command(rwBin, "--direct-cmd", fmt.Sprintf("%s connect --stdio --state-dir %s", rwdBin, stateA), "shutdown", "host-a").Run()
		_ = exec.Command(rwBin, "--direct-cmd", fmt.Sprintf("%s connect --stdio --state-dir %s", rwdBin, stateB), "shutdown", "host-b").Run()
		time.Sleep(250 * time.Millisecond)
	}()

	reader := bufio.NewScanner(stdout)
	reader.Buffer(make([]byte, 64*1024), 4*1024*1024)
	nextID := 0
	sendMCP := func(method string, params any) int {
		nextID++
		req := map[string]any{"jsonrpc": "2.0", "id": nextID, "method": method, "params": params}
		b, _ := json.Marshal(req)
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			t.Fatalf("send MCP %s: %v", method, err)
		}
		return nextID
	}
	readMCP := func() map[string]any {
		if !reader.Scan() {
			t.Fatalf("mcp-serve EOF (stderr: %s)", stderrBuf.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(reader.Bytes(), &resp); err != nil {
			t.Fatalf("invalid mcp response: %v (%s)", err, reader.Text())
		}
		return resp
	}
	callMCP := func(method string, params any) map[string]any {
		sendMCP(method, params)
		return readMCP()
	}
	toolResult := func(name string, resp map[string]any) map[string]any {
		res := resp["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); isErr {
			t.Fatalf("tool %s returned error: %+v", name, res)
		}
		txt := res["content"].([]any)[0].(map[string]any)["text"].(string)
		var out map[string]any
		if err := json.Unmarshal([]byte(txt), &out); err != nil {
			t.Fatalf("decode tool %s JSON: %v (%s)", name, err, txt)
		}
		return out
	}
	callTool := func(name string, args map[string]any) map[string]any {
		return toolResult(name, callMCP("tools/call", map[string]any{"name": name, "arguments": args}))
	}

	// Initialize + list tools.
	initResp := callMCP("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	if initResp["error"] != nil {
		t.Fatalf("initialize failed: %+v", initResp)
	}
	listResp := callMCP("tools/list", map[string]any{})
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) < 10 {
		t.Fatalf("expected full toolset, got %d tools", len(tools))
	}

	// Register workspaces on BOTH host-a and host-b within the SAME MCP session!
	callTool("remote_workspace", map[string]any{"host": "host-a", "action": "register", "name": "wa", "root_path": wsA})
	callTool("remote_workspace", map[string]any{"host": "host-b", "action": "register", "name": "wb", "root_path": wsB})

	// The run can finish only after a second request on the same MCP and target connection writes its marker.
	waitForMarker := `for i in 1 2 3 4 5 6; do if test -f r4-ready.txt; then echo R4_PARALLEL_OK; exit 0; fi; sleep 1; done; exit 1`
	if runtime.GOOS == "windows" {
		waitForMarker = `for /L %i in (1,1,6) do @if exist r4-ready.txt (echo R4_PARALLEL_OK & exit /b 0) else ping -n 2 127.0.0.1 >nul`
	}
	runID := sendMCP("tools/call", map[string]any{"name": "remote_run", "arguments": map[string]any{
		"host": "host-a", "workspace": "wa", "command": waitForMarker, "wait_timeout_ms": 5000,
	}})
	writeID := sendMCP("tools/call", map[string]any{"name": "remote_write", "arguments": map[string]any{
		"host": "host-a", "workspace": "wa", "path": "r4-ready.txt", "expect_absent": true, "content": "ready",
	}})
	responses := make(map[int]map[string]any, 2)
	for range 2 {
		response := readMCP()
		responses[int(response["id"].(float64))] = response
	}
	toolResult("remote_write", responses[writeID])
	parallelRun := toolResult("remote_run", responses[runID])
	if output, _ := parallelRun["stdout_tail"].(string); !strings.Contains(output, "R4_PARALLEL_OK") {
		t.Fatalf("parallel tool call did not unblock the run: %+v", parallelRun)
	}

	// Read & edit on host-a.
	rdA := callTool("remote_read", map[string]any{"host": "host-a", "workspace": "wa", "path": "hello.txt"})
	edA := callTool("remote_edit", map[string]any{
		"host": "host-a", "workspace": "wa", "path": "hello.txt",
		"expected_hash": rdA["sha256"].(string), "old_text": "OLD", "new_text": "UPDATED_BY_MCP",
	})
	if edA["replacements"].(float64) != 1 {
		t.Fatalf("unexpected edit result: %+v", edA)
	}

	// Search & run on host-b in the SAME session!
	searchB := callTool("remote_search", map[string]any{"host": "host-b", "workspace": "wb", "query": "HOST_B_SECRET"})
	if len(searchB["matches"].([]any)) != 1 {
		t.Fatalf("expected 1 match on host-b, got %+v", searchB)
	}
	runB := callTool("remote_run", map[string]any{"host": "host-b", "workspace": "wb", "command": "echo MULTI_HOST_OK", "wait_timeout_ms": 5000})
	if !strings.Contains(runB["stdout_tail"].(string), "MULTI_HOST_OK") {
		t.Fatalf("unexpected host-b run output: %+v", runB)
	}

	// Open port forward on host-b via MCP and verify live TCP traffic!
	fwd := callTool("remote_forward", map[string]any{"host": "host-b", "action": "open", "listen_addr": "127.0.0.1:0", "remote_addr": echoLn.Addr().String()})
	listenAddr := fwd["listen_addr"].(string)
	conn, err := net.DialTimeout("tcp", listenAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial MCP forwarded port %s: %v", listenAddr, err)
	}
	_, _ = conn.Write([]byte("ping-mcp"))
	buf := make([]byte, 8)
	_, _ = conn.Read(buf)
	_ = conn.Close()
	if string(buf) != "PING-MCP" {
		t.Fatalf("forwarded TCP echo mismatch: got %q", string(buf))
	}
	callTool("remote_forward", map[string]any{"action": "close", "forward_id": fwd["forward_id"].(string)})

	// Confirm remote_hosts reports both host-a and host-b connected!
	hostsOut := callTool("remote_hosts", map[string]any{})
	connected := hostsOut["connected"].([]any)
	if len(connected) < 2 {
		t.Fatalf("expected >= 2 connected hosts in single MCP session, got %+v", connected)
	}
}
