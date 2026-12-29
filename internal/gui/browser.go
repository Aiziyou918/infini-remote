package gui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Chrome extension responses are distinct from the task-scoped Ego adapter.
type BrowserReply struct {
	ID      string          `json:"id"`
	Data    json.RawMessage `json:"data,omitempty"`
	Error   string          `json:"error,omitempty"`
	Unknown bool            `json:"unknown,omitempty"`
}

func BrowserEndpoint(stateDir string) (string, error) {
	ep, err := platform.GUIWorkerEndpoint(stateDir)
	return ep + "-chrome", err
}

func validateBrowserRequest(p protocol.BrowserParams) error {
	bad := func(msg string) error {
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, msg, "", nil)
	}
	if len(p.URL) > 8192 || len(p.Text) > 16384 || len(p.PageID) > 80 || len(p.Ref) > 80 {
		return bad("browser parameter too long")
	}
	if p.AllowRealInput && p.Action != "open" {
		return bad("allow_real_input is only valid for the screen fallback of open")
	}
	switch p.Action {
	case "status":
	case "open":
		u, err := url.Parse(p.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || strings.Contains(p.URL, "\\") {
			return bad("use an approved HTTP or HTTPS URL without credentials")
		}
	case "read", "close", "click", "fill":
		if p.PageID == "" || ((p.Action == "click" || p.Action == "fill") && p.Ref == "") {
			return bad("pass the returned page_id and a fresh element ref for click or fill")
		}
	default:
		return bad("unknown browser action")
	}
	return nil
}

var errChromeUnavailable = errors.New("no connected Chrome extension on this target")

type browserCall func(context.Context, protocol.BrowserParams) (json.RawMessage, error)

// Only negotiate on a fresh open or a read-only status request. A page ID is
// permanently bound to its original provider. Neither a takeover nor an
// uncertain delivery may be retried through a different input channel.
func routeBrowser(ctx context.Context, p protocol.BrowserParams, ego, chrome, screen browserCall) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateBrowserRequest(p); err != nil {
		return nil, err
	}
	if p.Action != "open" && p.Action != "status" {
		call := chrome
		if strings.HasPrefix(p.PageID, "ego-") {
			call = ego
		}
		data, err := call(ctx, p)
		if errors.Is(err, errChromeUnavailable) || errors.Is(err, errEgoUnavailable) {
			return nil, protocol.StaleGUIRefError("the original browser provider is unavailable", nil)
		}
		return data, err
	}
	if data, err := ego(ctx, p); !errors.Is(err, errEgoUnavailable) {
		return data, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if data, err := chrome(ctx, p); !errors.Is(err, errChromeUnavailable) {
		return data, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return screen(ctx, p)
}

// Ego and the Chrome bridge work without a desktop worker. If one is
// present, respect its local stop state even for background operations.
func (m *Manager) checkBrowserHold(ctx context.Context) error {
	ep, err := platform.GUIWorkerEndpoint(m.stateDir)
	if err != nil {
		return err
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var status protocol.GUILeaseStatus
	err = m.callWorker(probe, ep, "gui.status", protocol.GUILeaseParams{}, &status)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return wrapWorkerConnError("gui_browser", err)
	}
	if status.NoticeMode == "paused" || status.NoticeMode == "takeover" {
		return localHoldError()
	}
	if status.UsageEndedByUser {
		return desktopUsageEnded()
	}
	return nil
}

func (m *Manager) Browser(ctx context.Context, p protocol.BrowserParams) (json.RawMessage, error) {
	return routeBrowser(ctx, p, m.ego.call, m.chromeBrowser, m.screenBrowser)
}

func (m *Manager) screenBrowser(ctx context.Context, p protocol.BrowserParams) (json.RawMessage, error) {
	if !SupportsOnDemandWorker() {
		return nil, protocol.CapabilityUnavailableError("gui_browser", protocol.CapabilityStatus{
			State: protocol.CapUnsupported, Reason: "Ego, the Chrome extension and native screen control are unavailable on this target"})
	}
	if p.Action == "status" {
		return json.RawMessage(`{"provider":"screen","connected":false,"requires_desktop":true}`), nil
	}
	snap, opened, err := m.openBrowserScreen(ctx, p.URL, p.AllowRealInput)
	if err != nil {
		return nil, err
	}
	next := "Inspect the new screen, then use GUI actions with its snapshot_id. Re-observe if the page is still loading. End desktop use when finished."
	if !opened {
		next = "No navigation was attempted. Check the screen and local input permission before using GUI actions to navigate."
	}
	return json.Marshal(protocol.BrowserScreenResult{Provider: "screen", Snapshot: snap, NavigationPending: !opened, Next: next})
}

func (m *Manager) chromeBrowser(ctx context.Context, p protocol.BrowserParams) (json.RawMessage, error) {
	if runtime.GOOS != "windows" {
		return nil, errChromeUnavailable
	}
	if p.Action != "status" {
		if err := m.checkBrowserHold(ctx); err != nil {
			return nil, err
		}
	}
	ep, err := BrowserEndpoint(m.stateDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := m.dialWorker(ctx, ep)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errChromeUnavailable
		}
		return nil, protocol.CapabilityUnavailableError("gui_browser", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: "connect Infini Remote in the intended Chrome profile and allow the site locally"})
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	var reply BrowserReply
	p.AllowRealInput = false
	if json.NewEncoder(conn).Encode(p) != nil || json.NewDecoder(io.LimitReader(conn, 1<<20)).Decode(&reply) != nil {
		return nil, protocol.OutcomeUnknownError("Chrome disconnected; inspect the page before retrying", nil)
	}
	if reply.Unknown {
		return nil, protocol.OutcomeUnknownError(reply.Error, nil)
	}
	if reply.Error != "" {
		return nil, protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone, reply.Error, "Check the extension and read the background page again. Do not switch to physical input.", nil)
	}
	if len(reply.Data) == 0 {
		return nil, protocol.OutcomeUnknownError("empty Chrome reply", nil)
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(reply.Data, &result) != nil || result == nil {
		return nil, protocol.OutcomeUnknownError("invalid Chrome reply", nil)
	}
	result["provider"] = json.RawMessage(`"chrome"`)
	return json.Marshal(result)
}
