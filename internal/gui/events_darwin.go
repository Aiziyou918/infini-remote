//go:build darwin && cgo

package gui

/*
#include "desktop_darwin.h"
*/
import "C"

import (
	"runtime/cgo"
	"sync"
	"time"
)

// Events are hints only. Waiters must re-observe before reporting a match,
// and actions must still check the lease and any required value readback.
func (*darwinBackend) watchDesktopChanges(pid uint32) (<-chan struct{}, func()) {
	changes := make(chan struct{}, 1)
	handle := cgo.NewHandle(changes)
	watch := C.ir_watch_desktop_changes(C.int(pid), C.uintptr_t(handle))
	if watch == nil {
		handle.Delete()
		return nil, func() {}
	}
	return changes, sync.OnceFunc(func() {
		C.ir_stop_desktop_changes(watch)
		handle.Delete()
	})
}

//export irDarwinDesktopChanged
func irDarwinDesktopChanged(handle C.uintptr_t) {
	select {
	case cgo.Handle(handle).Value().(chan struct{}) <- struct{}{}:
	default:
	}
}

func takeMacChange(changes <-chan struct{}) bool {
	select {
	case <-changes:
		return true
	default:
		return false
	}
}

// Require a short quiet period after a change so a burst of related events
// does not trigger a capture mid-update. Without events the original deadline
// applies. waitForMacInput checks the lease before each readiness check.
func macQuietAfterChange(changes <-chan struct{}) func() bool {
	var quietAt time.Time
	return func() bool {
		if takeMacChange(changes) {
			quietAt = time.Now().Add(30 * time.Millisecond)
		}
		return !quietAt.IsZero() && !time.Now().Before(quietAt)
	}
}
