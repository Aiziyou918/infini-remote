package gui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// The fake CLI records stdin and responds using the invocation's random frame.
// It never connects to a browser or accepts a payload in a command argument.
func fakeEgo(t *testing.T) (b *egoBrowser, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake executable")
	}
	dir = t.TempDir()
	t.Setenv("IR_FAKE", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/bin:/usr/bin")
	path := filepath.Join(dir, "ego-browser")
	script := `#!/bin/sh
[ "$#" -eq 1 ] && [ "$1" = nodejs ] || exit 3
cat > "$IR_FAKE/stdin"
echo nodejs >> "$IR_FAKE/log"
if [ -e "$IR_FAKE/error" ]; then cat "$IR_FAKE/error" >&2; exit 1; fi
echo '[ego-browser:plugins] example banner'
prefix=$(head -1 "$IR_FAKE/stdin" | cut -d '"' -f 2)
printf '%s%s\n' "$prefix" "$(cat "$IR_FAKE/reply")"
echo '[1 "Infini" ready: p1 "Example"]'
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return newEgoBrowser(), dir
}

func TestEgoLifecycle(t *testing.T) {
	b, dir := fakeEgo(t)
	call := func(p protocol.BrowserParams, response string) map[string]any {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "reply"), []byte(response), 0600); err != nil {
			t.Fatal(err)
		}
		data, err := b.call(context.Background(), p)
		var result map[string]any
		if err != nil || json.Unmarshal(data, &result) != nil || result["provider"] != "ego" {
			t.Fatalf("%s: %v %s", p.Action, err, data)
		}
		return result
	}
	reject := func(p protocol.BrowserParams) {
		t.Helper()
		log := filepath.Join(dir, "log")
		before, _ := os.ReadFile(log)
		_, err := b.call(context.Background(), p)
		after, _ := os.ReadFile(log)
		if err == nil || errors.Is(err, errEgoUnavailable) || len(after) != len(before) {
			t.Fatalf("should reject %v locally, got %v", p, err)
		}
	}
	call(protocol.BrowserParams{Action: "status"}, "")
	if _, err := os.Stat(filepath.Join(dir, "stdin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("status launched a browser")
	}
	open := protocol.BrowserParams{Action: "open", URL: "https://example.org/"}
	id := call(open, `{"ok":true,"space":"41"}`)["page_id"].(string)
	if !strings.HasPrefix(id, "ego-") {
		t.Fatal(id)
	}
	read := func() string {
		r := call(protocol.BrowserParams{Action: "read", PageID: id}, `{"ok":true,"url":"https://example.org/","snapshot":"@42 role:textbox[name=\"Title\"]"}`)
		return r["controls"].([]any)[0].(map[string]any)["ref"].(string)
	}
	reject(protocol.BrowserParams{Action: "read", PageID: "ego-someone-else"})
	reject(protocol.BrowserParams{Action: "fill", PageID: id, Ref: "@42"})
	old, fresh := read(), read()
	other := call(open, `{"ok":true,"space":"42"}`)["page_id"].(string)
	reject(protocol.BrowserParams{Action: "fill", PageID: other, Ref: fresh})
	call(protocol.BrowserParams{Action: "close", PageID: other}, `{"ok":true}`)
	reject(protocol.BrowserParams{Action: "fill", PageID: id, Ref: old})
	reject(protocol.BrowserParams{Action: "click", PageID: id, Ref: "css:body"})
	fill := protocol.BrowserParams{Action: "fill", PageID: id, Ref: fresh, Text: "\";\nthrow new Error('unsafe') // \\ \u2028"}
	call(fill, `{"ok":true}`)
	input, _ := os.ReadFile(filepath.Join(dir, "stdin"))
	encoded, _ := json.Marshal(fill.Text)
	if !strings.Contains(string(input), string(encoded)) || strings.Contains(string(input), fill.Text) {
		t.Fatal("text must be carried as a JSON value")
	}
	reject(fill)
	if err := os.WriteFile(filepath.Join(dir, "reply"), []byte(`{"blocked":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.call(t.Context(), protocol.BrowserParams{Action: "read", PageID: id}); err == nil || errors.Is(err, errEgoUnavailable) {
		t.Fatalf("takeover cannot be retried: %v", err)
	}
	reject(protocol.BrowserParams{Action: "close", PageID: id})
	id = call(open, `{"ok":true,"space":"43"}`)["page_id"].(string)
	call(protocol.BrowserParams{Action: "close", PageID: id}, `{"ok":true}`)
	reject(protocol.BrowserParams{Action: "read", PageID: id})
}

func TestEgoDiscovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	b := newEgoBrowser()
	if _, err := b.call(t.Context(), protocol.BrowserParams{Action: "status"}); !errors.Is(err, errEgoUnavailable) {
		t.Fatalf("missing CLI: %v", err)
	}
	if runtime.GOOS != "darwin" {
		return
	}
	dir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ego-browser")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := egoExecutable(); got != path {
		t.Fatalf("expected onboarding path %q, got %q", path, got)
	}
}

func TestEgoUnknownDeliveryConsumesRefs(t *testing.T) {
	b, dir := fakeEgo(t)
	p := &egoPage{space: "123", url: "https://example.org/", readAt: time.Now()}
	b.pages["ego-example"] = p
	ref := p.controls("  @7 role:button[name=\"Save\"]")[0]["ref"]
	req := protocol.BrowserParams{Action: "click", PageID: "ego-example", Ref: ref}
	if err := os.WriteFile(filepath.Join(dir, "reply"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, code := range []protocol.ErrorCode{protocol.ErrOutcomeUnknown, protocol.ErrStaleGUIRef} {
		_, err := b.call(t.Context(), req)
		var rpc *protocol.RPCError
		if !errors.As(err, &rpc) || rpc.Code != code {
			t.Fatalf("expected %v, got %v", code, err)
		}
	}
}

func TestEgoDoesNotRetryAmbiguousFailures(t *testing.T) {
	b, dir := fakeEgo(t)
	open := protocol.BrowserParams{Action: "open", URL: "https://example.org/"}
	for _, tc := range []struct {
		stderr      string
		unavailable bool
	}{
		{"Failed to start ego lite", true},
		{"EGO_TASK_SPACE_USER_CONTROL", false},
		{"Failed to connect", false},
		{"Permission denied", false},
		{"Page error: Failed to start ego lite", false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "error"), []byte(tc.stderr), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := b.call(context.Background(), open)
		if err == nil || errors.Is(err, errEgoUnavailable) != tc.unavailable {
			t.Fatalf("%s: %v", tc.stderr, err)
		}
	}
}

// Opt in on a target with an onboarded Ego. The only URL opened is an
// ephemeral loopback test page. No existing task or user tab is selected.
func TestEgoLocalPage(t *testing.T) {
	if os.Getenv("INFINI_TEST_EGO") != "1" {
		t.Skip("set INFINI_TEST_EGO=1 for the local browser smoke test")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<!doctype html><title>Infini Remote local check</title>
<label>Order<input id="order"></label>
<button onclick="document.querySelector('output').textContent='Saved '+document.querySelector('input').value">Apply</button>
<output></output>`)
	}))
	defer server.Close()
	b := newEgoBrowser()
	id := ""
	call := func(action, ref, text string) map[string]any {
		t.Helper()
		response, err := b.call(t.Context(), protocol.BrowserParams{Action: action, URL: server.URL, PageID: id, Ref: ref, Text: text})
		var result map[string]any
		if err != nil || json.Unmarshal(response, &result) != nil {
			t.Fatalf("%s: %v", action, err)
		}
		t.Logf("%s: %s", action, response)
		return result
	}
	id = call("open", "", "")["page_id"].(string)
	find := func(name string) string {
		t.Helper()
		r := call("read", "", "")
		for _, item := range r["controls"].([]any) {
			control := item.(map[string]any)
			if strings.Contains(control["name"].(string), name) {
				return control["ref"].(string)
			}
		}
		t.Fatalf("missing control %s", name)
		return ""
	}
	call("fill", find("Order"), "IR-42")
	call("click", find("Apply"), "")
	if !strings.Contains(call("read", "", "")["snapshot"].(string), "Saved IR-42") {
		t.Fatal("local page did not receive the input")
	}
	call("close", "", "")
}
