//go:build darwin && cgo

package gui

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMacAppLaunchLeavesRegistrationAlone(t *testing.T) {
	if IsMacApp() {
		t.Fatal("a standalone test executable must keep command-line behavior")
	}
	dir := t.TempDir()
	path := macWorkerPlist(dir)
	if started, err := StartRegisteredMacApp(t.Context(), dir); started || err != nil {
		t.Fatalf("expected temporary isolated launch, got started=%v, err=%v", started, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Finder launch unexpectedly created a registration: %v", err)
	}

	// Neither a standalone rwd nor another bundle can be silently replaced.
	for _, executable := range []string{filepath.Join(dir, "rwd"), filepath.Join(dir, "Original.app", "Contents", "MacOS", "rwd")} {
		plist := macWorkerPlistData("test", executable, dir)
		if err := os.WriteFile(path, []byte(plist), 0600); err != nil {
			t.Fatal(err)
		}
		started, err := StartRegisteredMacApp(t.Context(), dir)
		if started || err == nil || !strings.Contains(err.Error(), executable) {
			t.Fatalf("expected an explanation for %s, got started=%v, err=%v", executable, started, err)
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != plist {
			t.Fatalf("existing registration changed: %v", err)
		}
	}
}

// Requires a graphical login for NSApplication. All permission checks and
// native UI events are simulated inside the test bundle.
func TestMacAppMenu(t *testing.T) {
	if os.Getenv("INFINI_TEST_MAC_MENU") != "1" {
		t.Skip("set INFINI_TEST_MAC_MENU=1 in an Aqua login to test the menu")
	}
	contents := filepath.Join(t.TempDir(), "MenuTest.app", "Contents")
	exe := filepath.Join(contents, "MacOS", "rwd")
	if err := os.MkdirAll(filepath.Dir(exe), 0700); err != nil {
		t.Fatal(err)
	}
	plist, err := os.ReadFile("../../macos/Info.plist")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(contents, "Info.plist"), plist, 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []*exec.Cmd{
		exec.Command("clang", "-fobjc-arc", "-fblocks", "-Wall", "-Werror", "-mmacosx-version-min=14.0", "testdata/app_menu.m", "-framework", "AppKit", "-framework", "Carbon", "-framework", "QuartzCore", "-o", exe),
		exec.Command(exe),
	} {
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", cmd.Path, err, output)
		}
	}
}
