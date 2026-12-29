//go:build darwin && cgo

package gui

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestMacQuietAfterChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		changes := make(chan struct{}, 1)
		changes <- struct{}{}
		takeMacChange(changes) // Activity before input must not count.
		ready := macQuietAfterChange(changes)
		if ready() {
			t.Fatal("settled before a change")
		}
		time.Sleep(40 * time.Millisecond)
		if ready() {
			t.Fatal("stale notification shortened the wait")
		}
		changes <- struct{}{}
		if ready() {
			t.Fatal("settled on the first change")
		}
		time.Sleep(30 * time.Millisecond)
		changes <- struct{}{}
		if ready() {
			t.Fatal("an update at the quiet boundary must restart the wait")
		}
		time.Sleep(29 * time.Millisecond)
		if ready() {
			t.Fatal("settled too soon after the last change")
		}
		time.Sleep(time.Millisecond)
		if !ready() {
			t.Fatal("a quiet target should settle early")
		}
	})
}

func TestMacEventsWithoutDesktopUse(t *testing.T) {
	changes, stop := new(darwinBackend).watchDesktopChanges(0)
	stop()
	stop()
	if changes != nil || macQuietAfterChange(changes)() {
		t.Fatal("inactive desktop should fall back to the original deadline")
	}
}
