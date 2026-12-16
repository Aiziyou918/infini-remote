package gui

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// The bridge has no browser-wide scripting, cookies, arbitrary tab IDs, or
// fallback to desktop input. Page and element references come from the extension.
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

func (m *Manager) Browser(ctx context.Context, p protocol.BrowserParams) (json.RawMessage, error) {
	bad := func(msg string) error {
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, msg, "", nil)
	}
	if runtime.GOOS != "windows" {
		return nil, protocol.CapabilityUnavailableError("gui_browser", protocol.CapabilityStatus{State: protocol.CapUnsupported, Reason: "the Chrome bridge requires a Windows target"})
	}
	if len(p.URL) > 8192 || len(p.Text) > 16384 || len(p.PageID) > 80 || len(p.Ref) > 80 {
		return nil, bad("browser parameter too long")
	}
	switch p.Action {
	case "status":
	case "open":
		u, err := url.Parse(p.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || strings.Contains(p.URL, "\\") {
			return nil, bad("use an approved HTTP or HTTPS URL without credentials")
		}
	case "read", "close", "click", "fill":
		if p.PageID == "" || ((p.Action == "click" || p.Action == "fill") && p.Ref == "") {
			return nil, bad("pass the returned page_id and a fresh element ref for click or fill")
		}
	default:
		return nil, bad("unknown browser action")
	}
	ep, err := BrowserEndpoint(m.stateDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := m.dialWorker(ctx, ep)
	if err != nil {
		return nil, protocol.CapabilityUnavailableError("gui_browser", protocol.CapabilityStatus{State: protocol.CapSessionUnavailable, Reason: "connect Infini Remote in the intended Chrome profile and allow the site locally"})
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	var reply BrowserReply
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
	return reply.Data, nil
}
