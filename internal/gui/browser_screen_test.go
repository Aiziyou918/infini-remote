package gui

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type screenBrowserBackend struct {
	mockNoticeBackend
	mode         string
	inputDenied  bool
	captureFails bool
	beforeLaunch func()
	afterLaunch  func()
	launches     []string
	captures     []protocol.GUIObserveParams
}

func (b *screenBrowserBackend) desktopMode() string { return b.mode }

func (b *screenBrowserBackend) inputCapability() protocol.CapabilityStatus {
	if b.inputDenied {
		return protocol.CapabilityStatus{State: protocol.CapPermissionRequired}
	}
	return protocol.CapabilityStatus{State: protocol.CapAvailable}
}

func (b *screenBrowserBackend) openBrowserURL(value string, guard func() error) error {
	if b.beforeLaunch != nil {
		b.beforeLaunch()
	}
	if err := guard(); err != nil {
		return err
	}
	b.launches = append(b.launches, value)
	if b.afterLaunch != nil {
		b.afterLaunch()
	}
	return nil
}

func (b *screenBrowserBackend) Observe(p protocol.GUIObserveParams) (*CapturedSnapshot, error) {
	b.captures = append(b.captures, p)
	if b.captureFails {
		return nil, protocol.StaleGUIRefError("capture interrupted", nil)
	}
	s, err := b.mockGUIBackend.Observe(p)
	s.ImageMime, s.ImageBytes = "image/jpeg", []byte("test-jpeg")
	return s, err
}

type screenBrowserIPC struct {
	platform.LocalIPC
	worker *Worker
}

func (ipc *screenBrowserIPC) Dial(_ context.Context, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	go ipc.worker.handleConn(context.Background(), server, false, nil)
	return client, nil
}

func TestBrowserScreenRequiresWindowsOptInAndStoresObservation(t *testing.T) {
	b := &screenBrowserBackend{mode: "background"}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	m := NewManager(t.TempDir(), &screenBrowserIPC{worker: w})
	const link = "https://example.org/?name=a&value=b"
	for _, allow := range []bool{false, true} {
		snap, opened, err := m.openBrowserScreen(t.Context(), link, allow)
		if err != nil || snap == nil || opened != allow || snap.LeaseActive || !snap.MainControlAllowed {
			t.Fatalf("allow=%v, opened=%v, snapshot=%+v, err=%v", allow, opened, snap, err)
		}
		data, mime, _, ok := m.GetImage(snap.ImageToken)
		if !ok || string(data) != "test-jpeg" || mime != "image/jpeg" {
			t.Fatal("missing screen image")
		}
		if !allow && (len(b.launches) > 0 || b.leaseStarts != 0) {
			t.Fatal("an observation started navigation without explicit opt-in")
		}
	}
	if len(b.launches) != 1 || b.launches[0] != link || b.leaseStarts != 1 || len(b.captures) != 2 {
		t.Fatalf("unexpected navigation: %+v", b)
	}
	for _, p := range b.captures {
		if p.Format != "jpeg" || !p.IncludeControls || p.MaxWidth != 1024 || p.WindowTitle != "" {
			t.Fatalf("wrong capture options: %+v", p)
		}
	}
	b.notice.onMainControl(false)
	if _, _, err := m.openBrowserScreen(t.Context(), link, true); err == nil || len(b.launches) != 1 || len(b.captures) != 2 {
		t.Fatal("local revocation was ignored")
	}
}

func TestBrowserScreenRejectsInvalidURLBeforeStartingDesktop(t *testing.T) {
	b := &screenBrowserBackend{mode: "shared"}
	w := NewWorker(b, nil)
	defer w.shutdownUsage()
	for _, link := range []string{"file:///tmp/x", "https://name@host/path", "http://", "https://example.org/\x00", "https://example.org/\"a", "https://example.org/a b"} {
		_, err := w.browserScreen(t.Context(), protocol.BrowserParams{Action: "open", URL: link})
		if err == nil || w.Status().UsageID != "" || len(b.launches) != 0 {
			t.Fatalf("invalid URL accepted: %q", link)
		}
	}
}

func TestBrowserScreenHonorsHoldsAndReportsPartialNavigation(t *testing.T) {
	for _, mode := range []string{"denied", "paused", "cancelled", "resumed", "capture-failed", "takeover", "yielded"} {
		t.Run(mode, func(t *testing.T) {
			b := &screenBrowserBackend{mode: "isolated"}
			w := NewWorker(b, nil)
			defer w.shutdownUsage()
			if _, err := w.useDesktop("", true); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opened := false
			switch mode {
			case "denied":
				b.inputDenied = true
			case "paused":
				b.notice.toggleHold("paused")
			case "cancelled":
				b.beforeLaunch = cancel
			case "resumed":
				b.beforeLaunch = func() {
					b.notice.toggleHold("paused")
					b.notice.toggleHold("paused")
				}
			case "capture-failed":
				b.captureFails, opened = true, true
			case "takeover":
				opened = true
				b.afterLaunch = func() { b.notice.toggleHold("takeover") }
			case "yielded":
				opened = true
				b.afterLaunch = func() { b.onHumanYield("physical input") }
			}
			_, err := w.browserScreen(ctx, protocol.BrowserParams{Action: "open", URL: "https://example.org/"})
			var re *protocol.RPCError
			if !errors.As(err, &re) || re.Retryable || w.Status().Active {
				t.Fatalf("expected terminal error and released lease: %+v", err)
			}
			if opened {
				if len(b.launches) != 1 || re.SideEffectState != protocol.SideEffectApplied || re.Details["navigation_requested"] != true || re.Details["partial"] != true {
					t.Fatalf("lost partial navigation: %+v, launches %v", re, b.launches)
				}
			} else if len(b.launches) != 0 || re.SideEffectState != protocol.SideEffectNone {
				t.Fatalf("unexpected navigation: %+v, launches %v", re, b.launches)
			}
			if mode != "capture-failed" && len(b.captures) != 0 {
				t.Fatal("captured the desktop after interruption")
			}
		})
	}
}
