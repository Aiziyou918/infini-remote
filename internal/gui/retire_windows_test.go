package gui

import (
	"os"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"golang.org/x/sys/windows"
)

func TestChildDemandOnlyFreshRequests(t *testing.T) {
	child := protocol.GUILeaseParams{Desktop: "child"}
	for _, tt := range []struct {
		method string
		params any
		wake   bool
	}{
		{"gui.use_begin", child, true},
		{"gui.observe", protocol.GUIObserveParams{Desktop: "child"}, true},
		{"gui.wait", protocol.GUIWaitParams{Desktop: "child"}, true},
		{"gui.status", child, false},
		{"gui.lease_acquire", child, false},
		{"gui.lease_release", child, false},
		{"gui.use_end", child, false},
		{"gui.act", protocol.GUIActParams{SnapshotID: "child-stale"}, false},
		{"gui.observe", protocol.GUIObserveParams{Desktop: "background"}, false},
		{"gui.observe", protocol.GUIObserveParams{Desktop: "child", UsageID: "child-old"}, false},
		{"gui.use_begin", protocol.GUILeaseParams{Desktop: "child", UsageID: "child-old"}, false},
		{"gui.wait", protocol.GUIWaitParams{Desktop: "child", UsageID: "child-old"}, false},
	} {
		if got := freshChildRequest(tt.method, tt.params); got != tt.wake {
			t.Errorf("%s %+v: wake=%t", tt.method, tt.params, got)
		}
	}
}

func TestChildIdleGrace(t *testing.T) {
	start := time.Now()
	c := childLink{policy: 'A'}
	if c.due(start, false) || c.due(start.Add(119*time.Second), false) || !c.due(start.Add(120*time.Second), false) {
		t.Fatal("idle grace")
	}
	if c.due(start, true) || c.due(start.Add(time.Hour), false) {
		t.Fatal("busy did not reset timer")
	}
	c.policy = 'K'
	if c.due(start.Add(3*time.Hour), false) || !c.idleSince.IsZero() {
		t.Fatal("visible, manual, or unowned desktop must stay open")
	}
	c.policy = 'U'
	if c.due(start, false) || !c.due(start.Add(10*time.Second), false) || c.due(start.Add(time.Minute), true) {
		t.Fatal("UU migration must expedite idle release without interrupting use")
	}
	c.policy = 'L'
	if !c.due(start, false) || c.due(start, true) {
		t.Fatal("local release must still wait for work")
	}
}

func TestChildReleaseRespectsActiveWork(t *testing.T) {
	for _, policy := range []byte{'L', 'A', 'U'} {
		c := childLink{policy: policy}
		w := &Worker{}
		w.childGate.RLock()
		if c.releaseIfIdle(w, time.Now()) != 'B' {
			t.Fatal("in-flight request")
		}
		w.childGate.RUnlock()
		w.usageID = "child-in-use"
		if c.releaseIfIdle(w, time.Now()) != 'B' || w.draining != (policy == 'L') {
			t.Fatal("active use")
		}
		w.usageID = ""
		w.leaseActive = true
		if c.releaseIfIdle(w, time.Now()) != 'B' {
			t.Fatal("active lease")
		}
	}
}

func TestChildBackgroundProcesses(t *testing.T) {
	for _, name := range []string{"cmd.exe", "pwsh.exe", "notepad.exe", "chrome.exe", "rwd.exe", "conhost.exe", "unrecognized.exe"} {
		if backgroundComponent(name) {
			t.Errorf("unsafe exemption for %s", name)
		}
	}
	if !backgroundComponent("GameViewerServer.EXE") {
		t.Fatal("UU service should not block release")
	}
	var id uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &id); err != nil {
		t.Fatal(err)
	}
	if got := childProcessBlocker(id, nil); got == "process enumeration" || got == "incomplete process snapshot" {
		t.Fatalf("invalid process query: %s", got)
	}
	if childProcessBlocker(^uint32(0), nil) == "" {
		t.Fatal("must find our own worker in the requested session")
	}
}
