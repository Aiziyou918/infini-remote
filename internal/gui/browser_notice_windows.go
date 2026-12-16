//go:build windows

package gui

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// BrowserNotice lives in the Chrome native host. It never opens a desktop
// lease, activates a tab, or reads cookies, page text or screenshots.
type BrowserNotice struct {
	mu      sync.Mutex
	backend interface {
		noticeBackend
		StopUsage()
	}
	end    func()
	n      *usageNotice
	pages  map[string]browserPage
	timer  *time.Timer
	closed bool
}

type browserPage struct {
	site       string
	generation uint64
	fresh      bool
}

func NewBrowserNotice(end func()) *BrowserNotice {
	return &BrowserNotice{backend: NewPlatformBackend().(*windowsBackend), end: end}
}

func (b *BrowserNotice) stopLocked() {
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	if b.n != nil {
		b.n.close()
		b.backend.StopUsage()
		b.n = nil
		b.pages = nil
	}
}

func (b *BrowserNotice) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.stopLocked()
}

func (b *BrowserNotice) scheduleLocked() {
	if b.timer != nil {
		b.timer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(desktopUsageTimeout, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.timer != timer || b.n == nil {
			return
		}
		if b.n.view().hold != "" {
			b.scheduleLocked()
			return
		}
		b.stopLocked()
	})
	b.timer = timer
}

// The native host serializes exchanges. A hold during an in-flight read
// discards the result, even if the user has already resumed.
func (b *BrowserNotice) Begin(p protocol.BrowserParams) (func(BrowserReply) BrowserReply, error) {
	if p.Action == "status" {
		return func(r BrowserReply) BrowserReply { return r }, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, fmt.Errorf("browser connection closed")
	}
	if b.n == nil {
		n := newNotice(b.end)
		n.state.browser = true
		if err := b.backend.startNotice(n); err != nil {
			n.close()
			return nil, fmt.Errorf("browser use notice unavailable: %w", err)
		}
		b.n = n
		b.pages = make(map[string]browserPage)
	}
	n := b.n
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || n.state.hold != "" {
		return nil, fmt.Errorf("browser use paused locally, wait for the user to resume")
	}
	b.scheduleLocked()
	gen := n.state.holdGeneration
	page := b.pages[p.PageID]
	if (p.Action == "click" || p.Action == "fill") && (!page.fresh || page.generation != gen) {
		return nil, fmt.Errorf("read this page again before using a control")
	}
	if page.fresh {
		page.fresh = false
		b.pages[p.PageID] = page
	}
	label := map[string]string{"open": "打开后台标签页", "read": "读取页面", "click": "点击控件", "fill": "填写控件", "close": "关闭后台标签页"}[p.Action]
	n.state.activity = label + " · 进行中"
	n.state.site = page.site
	n.state.version++
	return func(reply BrowserReply) BrowserReply {
		b.mu.Lock()
		defer b.mu.Unlock()
		n.mu.Lock()
		if b.n != n || n.closed || n.state.holdGeneration != gen {
			n.mu.Unlock()
			return BrowserReply{ID: reply.ID, Error: "browser use interrupted locally, read again after resume", Unknown: p.Action != "read"}
		}
		n.state.version++
		n.state.activity = label + " · 已完成"
		if reply.Error != "" {
			n.state.activity = label + " · 未完成"
		} else {
			switch p.Action {
			case "open":
				var data struct {
					PageID string `json:"page_id"`
					Origin string `json:"origin"`
				}
				if json.Unmarshal(reply.Data, &data) == nil && data.PageID != "" {
					if u, err := url.Parse(data.Origin); err == nil {
						n.state.site = u.Hostname()
					}
					b.pages[data.PageID] = browserPage{site: n.state.site}
				}
			case "read":
				var data struct {
					Origin string `json:"origin"`
				}
				if json.Unmarshal(reply.Data, &data) == nil && data.Origin != "" {
					if u, err := url.Parse(data.Origin); err == nil && u.Hostname() != "" {
						page.site = u.Hostname()
						n.state.site = page.site
					}
				}
				page.fresh = true
				page.generation = gen
				b.pages[p.PageID] = page
			case "close":
				delete(b.pages, p.PageID)
			}
		}
		n.mu.Unlock()
		if len(b.pages) == 0 {
			b.stopLocked()
		}
		return reply
	}, nil
}
