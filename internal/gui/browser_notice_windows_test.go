//go:build windows

package gui

import (
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestBrowserNoticeRequiresFreshReadAfterResume(t *testing.T) {
	backend := &mockNoticeBackend{}
	b := &BrowserNotice{backend: backend}
	defer b.Close()
	begin := func(action string) func(BrowserReply) BrowserReply {
		t.Helper()
		done, err := b.Begin(protocol.BrowserParams{Action: action, PageID: "a"})
		if err != nil {
			t.Fatal(err)
		}
		return done
	}
	begin("status")(BrowserReply{})
	if backend.notice != nil {
		t.Fatal("status opened a notice")
	}
	begin("open")(BrowserReply{Data: []byte(`{"page_id":"a","origin":"https://example.org/secret"}`)})
	n := backend.notice
	if v := n.view(); v.site != "example.org" || !v.browser {
		t.Fatalf("unexpected preview: %+v", v)
	}
	begin("read")(BrowserReply{})
	n.toggleHold("paused")
	if _, err := b.Begin(protocol.BrowserParams{Action: "open"}); err == nil {
		t.Fatal("open while paused")
	}
	n.toggleHold("paused")
	if _, err := b.Begin(protocol.BrowserParams{Action: "fill", PageID: "a"}); err == nil {
		t.Fatal("stale page allowed")
	}
	reply := begin("read")
	n.toggleHold("takeover")
	n.toggleHold("takeover")
	if got := reply(BrowserReply{Data: []byte("{}")}); got.Error == "" || got.Data != nil {
		t.Fatal("stale read returned data")
	}
	if _, err := b.Begin(protocol.BrowserParams{Action: "click", PageID: "a"}); err == nil {
		t.Fatal("stale read accepted")
	}
	begin("read")(BrowserReply{})
	begin("click")(BrowserReply{})
	begin("close")(BrowserReply{})
	if backend.OverlayVisible() {
		t.Fatal("notice remained after last page closed")
	}
}
