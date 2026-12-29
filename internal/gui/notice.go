package gui

import (
	"sync"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// This control surface belongs to a single usage ID. Only native UI events
// can change its state. Remote calls may inspect the mode but cannot resume.
type noticeBackend interface {
	startNotice(*usageNotice) error
}

type noticeView struct {
	windowID         uint32
	windowPID        uint32
	watch            bool
	hold             string
	activity         string
	image            []byte
	version          uint64
	markerX, markerY float64
	markedUntil      time.Time
	browser          bool
	mainDesktop      bool
	mainControl      bool
	site             string
	holdGeneration   uint64
}

func (v noticeView) mode() string {
	if v.hold != "" {
		return v.hold
	}
	if v.watch {
		return "watch"
	}
	return "silent"
}

type usageNotice struct {
	mu            sync.Mutex
	state         noticeView
	target        *StoredSnapshot
	closed        bool
	done          chan struct{}
	onHold        func(string)
	onMainControl func(bool)
	onEnd         func()
}

func newNotice(end func()) *usageNotice {
	return &usageNotice{done: make(chan struct{}), onEnd: end, state: noticeView{activity: "等待首次观察"}}
}

func (n *usageNotice) view() noticeView {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.state
}

func (n *usageNotice) close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.closed {
		n.closed = true
		n.target = nil
		n.state.windowID, n.state.windowPID = 0, 0
		n.state.image = nil
		close(n.done)
	}
}

// Fence new calls before posting teardown. Joining the UI thread inside a
// mouse callback would deadlock the native message loop.
func (n *usageNotice) endLocally() {
	n.close()
	if n.onEnd != nil {
		go n.onEnd()
	}
}

func (n *usageNotice) watch(enabled bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	n.state.watch = enabled
	n.state.version++
	if !enabled {
		n.state.image = nil
	}
}

func (n *usageNotice) toggleHold(mode string) {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	if n.state.hold == mode {
		mode = ""
	}
	n.state.hold = mode
	n.state.mainControl = false
	n.state.holdGeneration++
	n.state.version++
	n.state.markedUntil = time.Time{}
	n.state.image = nil
	n.state.windowID, n.state.windowPID = 0, 0
	n.target = nil
	n.state.activity = "等待重新观察"
	n.mu.Unlock()
	if n.onHold != nil {
		n.onHold(mode)
	}
}

// Discard the previous preview before AX lookup. A slow or failed lookup
// must not keep capturing the old window or accept an in-flight frame.
func (n *usageNotice) beginControlsOnly() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || n.state.hold != "" {
		return
	}
	n.target = nil
	n.state.image = nil
	n.state.windowID, n.state.windowPID = 0, 0
	n.state.markedUntil = time.Time{}
	n.state.activity = "正在读取控件 · 无截图"
	n.state.version++
}

func (n *usageNotice) observed(s *StoredSnapshot) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || n.state.hold != "" {
		return
	}
	if n.target == nil || n.target.Captured.WindowHandle != s.Captured.WindowHandle {
		n.state.markedUntil = time.Time{}
	}
	n.target = s
	if time.Now().After(n.state.markedUntil) {
		// An immediate follow-up desktop capture keeps the action marker
		// even if the system has already restored the old keyboard focus.
		if nativeDarwinDesktop {
			n.state.windowID, n.state.windowPID = uint32(s.Captured.WindowHandle), s.Captured.WindowProcessID
			if n.state.windowID == 0 && s.observeParams.IncludeControls {
				n.state.windowID = uint32(s.Captured.ForegroundWindow)
			}
			if s.Captured.WindowMinimized || n.state.windowID == 0 {
				n.state.windowID, n.state.windowPID = 0, 0
			}
		}
		n.state.activity = "正在观察桌面"
		if s.Captured.WindowHandle != 0 {
			n.state.activity = "正在观察窗口"
		}
	}
	if s.Captured.WindowMinimized {
		n.state.activity = "目标窗口已最小化"
	}
	if s.observeParams.ControlsOnly {
		n.state.activity = "正在读取控件 · 无截图"
	}
	if n.state.watch {
		n.state.image = s.Captured.ImageBytes
	}
	n.state.version++
}

func (n *usageNotice) action(s *StoredSnapshot, p protocol.GUIActParams) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || n.state.hold != "" {
		return
	}
	if n.target != s {
		n.state.image = nil
	}
	n.target = s
	n.state.activity = map[string]string{
		"set_text": "填写控件", "type": "输入文字", "key": "发送快捷键", "invoke": "操作控件",
		"click": "单击", "right_click": "右键单击", "double_click": "双击", "scroll": "滚动",
		"focus": "切换窗口", "move": "移动指针", "maximize": "最大化窗口", "restore": "还原窗口",
	}[p.Action]
	if n.state.activity == "" {
		n.state.activity = "操作桌面"
	}
	n.state.version++
	n.state.markedUntil = time.Time{}
	x, y := -1, -1
	if p.ControlRef != "" {
		for _, ctrl := range s.Captured.Controls {
			if ctrl.Public.Ref == p.ControlRef {
				b := ctrl.Public.Bounds
				x, y = b.X+b.W/2, b.Y+b.H/2
				break
			}
		}
	} else if p.X != nil && p.Y != nil {
		x, y = *p.X, *p.Y
	}
	width, height := s.Captured.ImageWidth, s.Captured.ImageHeight
	if x >= 0 && y >= 0 && x < width && y < height {
		n.state.markerX, n.state.markerY = float64(x)/float64(width), float64(y)/float64(height)
		n.state.markedUntil = time.Now().Add(2 * time.Second)
	}
}

// Preview frames stay local. No controls, extra RPC snapshots, image tokens,
// recordings or lease renewals. Never substitute a different window or desktop.
func (n *usageNotice) preview(backend Backend) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-n.done:
			return
		case <-tick.C:
			n.refreshFrame(backend)
		}
	}
}

func (n *usageNotice) refreshFrame(backend Backend) {
	n.mu.Lock()
	s, version := n.target, n.state.version
	enabled := !n.closed && n.state.watch && n.state.hold == ""
	n.mu.Unlock()
	if !enabled || s == nil || s.Captured.WindowMinimized || s.observeParams.ControlsOnly {
		return
	}
	if ok, _ := backend.Available(); !ok {
		n.publish(version, nil)
		return
	}
	params := protocol.GUIObserveParams{WindowTitle: s.observeParams.WindowTitle, Format: "jpeg", MaxWidth: 800}
	var next *CapturedSnapshot
	var err error
	if local, ok := backend.(interface {
		previewSnapshot(protocol.GUIObserveParams, *CapturedSnapshot) (*CapturedSnapshot, error)
	}); ok {
		next, err = local.previewSnapshot(params, s.Captured)
	} else {
		next, err = backend.Observe(params)
	}
	if err != nil || next == nil || next.WindowMinimized || next.WindowHandle != s.Captured.WindowHandle ||
		(next.WindowHandle != 0 && next.WindowProcessID != s.Captured.WindowProcessID) || next.macGeneration != s.Captured.macGeneration {
		n.publish(version, nil)
		return
	}
	n.publish(version, next.ImageBytes)
}

func (n *usageNotice) publish(version uint64, data []byte) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || version != n.state.version || !n.state.watch || n.state.hold != "" || (len(data) == 0 && len(n.state.image) == 0) {
		return
	}
	n.state.image = data
	n.state.version++
}

// Called only from the local desktop notice. Change the authorization and
// invalidate all previous snapshots atomically, including captures in flight.
func (w *Worker) setMainControl(id string, allow bool) {
	w.mu.Lock()
	n := w.notice
	if n == nil || w.usageID != id || w.usageBlocked || w.desktopMode() != "background" {
		w.mu.Unlock()
		return
	}
	n.mu.Lock()
	if n.closed || n.state.hold != "" || n.state.mainControl == allow {
		n.mu.Unlock()
		w.mu.Unlock()
		return
	}
	n.state.mainControl = allow
	w.backgroundOnly = !allow
	n.state.activity = "等待重新观察"
	n.state.markedUntil = time.Time{}
	n.state.image, n.target = nil, nil
	n.state.version++
	w.invalidateSnapshotsLocked()
	active, generation := w.leaseActive, w.leaseGeneration
	n.mu.Unlock()
	w.mu.Unlock()
	if active {
		go w.endLease(generation, "")
	}
}

// Caller holds w.mu. Only the live main desktop notice can enable input.
func (w *Worker) mainControlLocked() bool {
	n := w.notice
	if n == nil || w.usageBlocked || w.usageID == "" {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.closed && n.state.mainDesktop && n.state.mainControl && n.state.hold == ""
}

// Called under w.mu. Never wait for UI or for the lease monitor here.
func (w *Worker) heldLocked() bool {
	n := w.notice
	if n == nil {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.closed || n.state.hold != ""
}

func (w *Worker) setLocalHold(id, mode string) {
	w.mu.Lock()
	if w.usageID != id || w.usageBlocked {
		w.mu.Unlock()
		return
	}
	w.invalidateSnapshotsLocked()
	w.humanYielded = mode != ""
	w.yieldReason = mode
	active, generation := w.leaseActive, w.leaseGeneration
	w.mu.Unlock()
	// Stop the generation that was current at the click. The epoch and
	// reason have already changed synchronously above.
	if active || mode == "" {
		go func() {
			w.leaseMu.Lock()
			defer w.leaseMu.Unlock()
			if active {
				w.stopLease(generation, "")
			}
			if mode == "" {
				w.mu.Lock()
				current := w.usageID == id && !w.usageBlocked && !w.heldLocked()
				w.mu.Unlock()
				if current {
					w.scheduleExpiry(id)
				}
			}
		}()
	}
}

func localHoldError() error {
	return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone,
		"desktop use paused by the local user", "Wait for local resume and observe again. Do not retry input or start another desktop.", map[string]any{"human_yielded": true})
}
