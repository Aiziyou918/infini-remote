package gui

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// The URL goes to the operating system's HTTP(S) handler. Never type it into
// the foreground window or interpret browser page IDs as desktop references.
type browserURLOpener interface {
	openBrowserURL(value string, checkLease func() error) error
}

type browserScreenResult struct {
	Snapshot *protocol.GUIObserveResult `json:"snapshot"`
	Opened   bool                       `json:"opened"`
	RawImage []byte                     `json:"raw_image"`
}

func (m *Manager) openBrowserScreen(ctx context.Context, url string, allowRealInput bool) (*protocol.GUIObserveResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return nil, false, wrapWorkerConnError("gui_browser", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p := protocol.BrowserParams{Action: "open", URL: url, AllowRealInput: allowRealInput}
	var out browserScreenResult
	if err := m.callWorker(ctx, ep, "gui.browser_screen", p, &out); err != nil {
		var rpcErr *protocol.RPCError
		if errors.As(err, &rpcErr) {
			return nil, rpcErr.Details["navigation_requested"] == true, rpcErr
		}
		return nil, false, protocol.OutcomeUnknownError("desktop worker disconnected during browser open", nil)
	}
	if out.Snapshot == nil || out.Snapshot.ImageToken == "" || len(out.RawImage) == 0 {
		return nil, out.Opened, protocol.OutcomeUnknownError("browser observation missing from desktop worker response",
			map[string]any{"navigation_requested": out.Opened})
	}
	m.storeImage(out.Snapshot, out.RawImage)
	return out.Snapshot, out.Opened, nil
}

func (w *Worker) browserScreen(ctx context.Context, p protocol.BrowserParams) (*browserScreenResult, error) {
	if err := validateBrowserRequest(p); err != nil {
		return nil, err
	}
	if p.Action != "open" || strings.ContainsRune(p.URL, '"') || strings.IndexFunc(p.URL, unicode.IsSpace) >= 0 ||
		strings.IndexFunc(p.URL, unicode.IsControl) >= 0 {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
			"screen navigation requires a valid HTTP(S) URL with special characters percent-encoded", "", nil)
	}
	opener, ok := w.backend.(browserURLOpener)
	if !ok || w.desktopMode() == "child" {
		return nil, protocol.CapabilityUnavailableError("gui_browser", protocol.CapabilityStatus{
			State: protocol.CapUnsupported, Reason: "the current worker cannot open a browser on this desktop"})
	}
	epoch := w.SessionEpoch()
	select {
	case w.actionGate <- struct{}{}:
		defer func() { <-w.actionGate }()
	case <-ctx.Done():
		return nil, checkActionContext(ctx)
	}
	if err := checkActionContext(ctx); err != nil {
		return nil, err
	}
	params := protocol.GUIObserveParams{MaxWidth: 1024, Format: "jpeg", Quality: 75, IncludeControls: true}
	if err := w.checkObservation(params); err != nil {
		return nil, err
	}
	id, err := w.useDesktop("", false)
	if err != nil {
		return nil, err
	}
	background := w.desktopMode() == "background"
	check := func(lease uint64) error {
		if err := checkActionContext(ctx); err != nil {
			return err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if err := w.checkCaptureLocked(id, epoch); err != nil {
			return err
		}
		if background && !w.mainControlLocked() {
			return backgroundInputDenied()
		}
		if lease != 0 && (!w.leaseActive || w.leaseGeneration != lease || !time.Now().Before(w.leaseExpiresAt)) {
			return protocol.StaleGUIRefError("desktop lease ended before browser navigation", nil)
		}
		return nil
	}
	if err := check(0); err != nil {
		return nil, err
	}
	if background && !p.AllowRealInput {
		snap, raw, err := w.captureForUsage(params, id, epoch, nil)
		if err != nil {
			return nil, err
		}
		return &browserScreenResult{Snapshot: snap, RawImage: raw}, nil
	}
	if err := w.checkInputCapability(); err != nil {
		return nil, err
	}
	preflight := func() error {
		if b, ok := w.backend.(interface{ ValidateStandaloneLease() error }); ok {
			if err := b.ValidateStandaloneLease(); err != nil {
				return err
			}
		}
		return check(0)
	}
	if err := preflight(); err != nil {
		return nil, err
	}
	generation, acquired, err := w.acquireLease(ctx, protocol.GUILeaseParams{UsageID: id}, false, preflight)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, protocol.StaleGUIRefError("release the existing desktop lease before opening a new browser", nil)
	}
	guard := func() error {
		if err := w.checkInputCapability(); err != nil {
			return err
		}
		return check(generation)
	}
	err = opener.openBrowserURL(p.URL, guard)
	w.endLease(generation, "")
	if err != nil {
		return nil, err
	}
	// Opening a URL is a side effect even if the page is still loading, the
	// user intervened, or the following capture cannot be returned.
	var snap *protocol.GUIObserveResult
	var raw []byte
	if err = check(0); err == nil {
		snap, raw, err = w.captureForUsage(params, id, epoch, nil)
	}
	if err != nil {
		return nil, partialGUIError(err, "browser navigation was requested but observation failed",
			map[string]any{"navigation_requested": true})
	}
	return &browserScreenResult{Snapshot: snap, Opened: true, RawImage: raw}, nil
}
