package gui

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestBrowserProviderSelection(t *testing.T) {
	open := protocol.BrowserParams{Action: "open", URL: "https://example.org/", AllowRealInput: true}
	denied := egoDenied("local refusal")
	unknown := egoUnknown()
	for _, tc := range []struct {
		name              string
		p                 protocol.BrowserParams
		egoErr, chromeErr error
		want              []string
		fail              bool
	}{
		{"prefer Ego", open, nil, nil, []string{"ego"}, false},
		{"bridge", open, errEgoUnavailable, nil, []string{"ego", "chrome"}, false},
		{"screen", open, errEgoUnavailable, errChromeUnavailable, []string{"ego", "chrome", "screen"}, false},
		{"status", protocol.BrowserParams{Action: "status"}, errEgoUnavailable, errChromeUnavailable, []string{"ego", "chrome", "screen"}, false},
		{"Ego takeover", open, denied, nil, []string{"ego"}, true},
		{"Ego uncertain", open, unknown, nil, []string{"ego"}, true},
		{"Chrome denied", open, errEgoUnavailable, denied, []string{"ego", "chrome"}, true},
		{"Chrome uncertain", open, errEgoUnavailable, unknown, []string{"ego", "chrome"}, true},
		{"pinned Ego", protocol.BrowserParams{Action: "click", PageID: "ego-1", Ref: "fresh"}, errEgoUnavailable, nil, []string{"ego"}, true},
		{"pinned Chrome", protocol.BrowserParams{Action: "read", PageID: "tab1"}, nil, errChromeUnavailable, []string{"chrome"}, true},
		{"pinned close", protocol.BrowserParams{Action: "close", PageID: "tab1"}, nil, nil, []string{"chrome"}, false},
		{"missing ref", protocol.BrowserParams{Action: "fill", PageID: "tab1"}, nil, nil, nil, true},
		{"unsafe url", protocol.BrowserParams{Action: "open", URL: "file:///folder/file"}, nil, nil, nil, true},
		{"credentials", protocol.BrowserParams{Action: "open", URL: "https://name@example.org"}, nil, nil, nil, true},
		{"non-open opt-in", protocol.BrowserParams{Action: "read", PageID: "ego-1", AllowRealInput: true}, nil, nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			provider := func(name string, err error) browserCall {
				return func(_ context.Context, p protocol.BrowserParams) (json.RawMessage, error) {
					if p != tc.p {
						t.Fatalf("request changed: %+v", p)
					}
					calls = append(calls, name)
					return json.RawMessage(`{"provider":"` + name + `"}`), err
				}
			}
			out, err := routeBrowser(t.Context(), tc.p, provider("ego", tc.egoErr), provider("chrome", tc.chromeErr), provider("screen", nil))
			if !slices.Equal(calls, tc.want) || (err != nil) != tc.fail || (!tc.fail && !strings.Contains(string(out), calls[len(calls)-1])) {
				t.Fatalf("got %v, %s %v", calls, out, err)
			}
		})
	}
}

func TestBrowserCancellationStopsNegotiation(t *testing.T) {
	for stop := 0; stop < 3; stop++ {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		if stop == 0 {
			cancel()
		}
		call := func(context.Context, protocol.BrowserParams) (json.RawMessage, error) {
			calls++
			if calls == stop {
				cancel()
			}
			if calls == 1 {
				return nil, errEgoUnavailable
			}
			return nil, errChromeUnavailable
		}
		_, err := routeBrowser(ctx, protocol.BrowserParams{Action: "open", URL: "https://example.org/"}, call, call, call)
		cancel()
		if !errors.Is(err, context.Canceled) || calls != stop {
			t.Fatalf("stop %d got %d calls: %v", stop, calls, err)
		}
	}
}

func TestBrowserMacFallbackThroughWorker(t *testing.T) {
	if !nativeDarwinDesktop {
		t.Skip("native Mac fallback")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	b := &screenBrowserBackend{mode: "shared"}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	m := NewManager(dir, &screenBrowserIPC{worker: w})
	data, err := m.Browser(t.Context(), protocol.BrowserParams{Action: "status"})
	if err != nil || !strings.Contains(string(data), `"provider":"screen"`) || w.Status().UsageID != "" || len(b.captures) != 0 {
		t.Fatalf("status triggered desktop use: %s %v", data, err)
	}
	p := protocol.BrowserParams{Action: "open", URL: "https://example.org/"}
	data, err = m.Browser(t.Context(), p)
	var out protocol.BrowserScreenResult
	if err != nil || json.Unmarshal(data, &out) != nil || out.Provider != "screen" || out.Snapshot == nil || out.NavigationPending || len(b.launches) != 1 {
		t.Fatalf("screen open failed: %s %v", data, err)
	}
	if _, _, _, ok := m.GetImage(out.Snapshot.ImageToken); !ok {
		t.Fatal("missing image for screen fallback")
	}
	b.notice.toggleHold("paused")
	if _, err := m.Browser(t.Context(), p); err == nil || len(b.launches) != 1 {
		t.Fatal("ignored local pause")
	}
	if err := w.endUsage(out.Snapshot.UsageID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Browser(t.Context(), p); err == nil || len(b.launches) != 1 {
		t.Fatal("ignored end of use")
	}
}

func TestBrowserPausedDesktopBlocksEgoBeforeLaunch(t *testing.T) {
	if !nativeDarwinDesktop {
		t.Skip("native Mac hold check")
	}
	_, dir := fakeEgo(t)
	b := &screenBrowserBackend{mode: "shared"}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	m := NewManager(dir, &screenBrowserIPC{worker: w})
	id, err := w.useDesktop("", true)
	if err != nil {
		t.Fatal(err)
	}
	p := protocol.BrowserParams{Action: "open", URL: "https://example.org/"}
	for _, mode := range []string{"paused", "takeover", "ended"} {
		if mode == "ended" {
			if err := w.endUsage(id, true); err != nil {
				t.Fatal(err)
			}
		} else {
			b.notice.toggleHold(mode)
		}
		_, err := m.Browser(t.Context(), p)
		var rpc *protocol.RPCError
		if !errors.As(err, &rpc) || rpc.SideEffectState != protocol.SideEffectNone || len(b.launches) != 0 {
			t.Fatalf("%s failed to stop Ego: %v", mode, err)
		}
	}
}
