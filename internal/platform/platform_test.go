package platform

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestFileCommitterLifecycleAndSafety(t *testing.T) {
	ws := t.TempDir()
	fc := NewFileCommitter()

	// 1. Create new file with ExpectAbsent + CreateParents.
	res1, err := fc.Commit(CommitRequest{
		WorkspaceRoot: ws,
		RelPath:       "sub/hello.txt",
		Data:          []byte("line1\nline2\n"),
		ExpectAbsent:  true,
		CreateParents: true,
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if !res1.Created || res1.NewSHA256 != SHA256Hex([]byte("line1\nline2\n")) {
		t.Fatalf("unexpected create result: %+v", res1)
	}

	// 2. ExpectAbsent on existing file -> E_CONFLICT (original intact).
	_, err = fc.Commit(CommitRequest{
		WorkspaceRoot: ws,
		RelPath:       "sub/hello.txt",
		Data:          []byte("overwrite"),
		ExpectAbsent:  true,
	})
	var rpcErr *protocol.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrConflict || rpcErr.SideEffectState != protocol.SideEffectNone {
		t.Fatalf("expected E_CONFLICT on ExpectAbsent, got: %v", err)
	}

	// 3. Stale ExpectedHash -> E_CONFLICT (original intact).
	_, err = fc.Commit(CommitRequest{
		WorkspaceRoot: ws,
		RelPath:       "sub/hello.txt",
		Data:          []byte("bad update"),
		ExpectedHash:  "0000000000000000000000000000000000000000000000000000000000000000",
	})
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrConflict {
		t.Fatalf("expected E_CONFLICT on stale hash, got: %v", err)
	}

	// 4. Valid replace with ExpectedHash.
	res2, err := fc.Commit(CommitRequest{
		WorkspaceRoot: ws,
		RelPath:       "sub/hello.txt",
		Data:          []byte("line1\nline2-updated\n"),
		ExpectedHash:  res1.NewSHA256,
	})
	if err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	if res2.Created || res2.OldSHA256 != res1.NewSHA256 {
		t.Fatalf("unexpected replace result: %+v", res2)
	}

	// 5. Concurrent commits against same expected hash: exactly one succeeds, rest get E_CONFLICT.
	const workers = 6
	var wg sync.WaitGroup
	var okCount, conflictCount int
	var mu sync.Mutex
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, cerr := fc.Commit(CommitRequest{
				WorkspaceRoot: ws,
				RelPath:       "sub/hello.txt",
				Data:          []byte(strings.Repeat("x", idx+1)),
				ExpectedHash:  res2.NewSHA256,
			})
			mu.Lock()
			defer mu.Unlock()
			if cerr == nil {
				okCount++
			} else {
				var re *protocol.RPCError
				if errors.As(cerr, &re) && re.Code == protocol.ErrConflict {
					conflictCount++
				} else {
					t.Errorf("unexpected error in concurrent commit: %v", cerr)
				}
			}
		}(i)
	}
	wg.Wait()
	if okCount != 1 || conflictCount != workers-1 {
		t.Fatalf("expected 1 success and %d conflicts, got ok=%d conflict=%d", workers-1, okCount, conflictCount)
	}

	// 6. Path traversal rejected -> E_OUTSIDE_WORKSPACE.
	_, err = fc.Commit(CommitRequest{
		WorkspaceRoot: ws,
		RelPath:       "../escape.txt",
		Data:          []byte("nope"),
		ExpectAbsent:  true,
	})
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrOutsideWorkspace {
		t.Fatalf("expected E_OUTSIDE_WORKSPACE, got: %v", err)
	}

	// 7. No leftover temp files in directory.
	entries, err := os.ReadDir(filepath.Join(ws, "sub"))
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".rwd-tmp-") {
			t.Fatalf("leftover temp file found: %s", e.Name())
		}
	}
}

func TestLocalIPCLoopbackAndPeerAuth(t *testing.T) {
	stateDir := t.TempDir()
	ep, err := ServeEndpoint(stateDir)
	if err != nil {
		t.Fatalf("ServeEndpoint: %v", err)
	}
	ipc := NewLocalIPC()
	ln, err := ipc.Listen(ep)
	if err != nil {
		t.Fatalf("Listen(%s): %v", ep, err)
	}
	defer ln.Close()

	errCh := make(chan error, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			errCh <- aerr
			return
		}
		defer conn.Close()
		buf := make([]byte, 5)
		if _, rerr := io.ReadFull(conn, buf); rerr != nil {
			errCh <- rerr
			return
		}
		_, werr := conn.Write(bytes.ToUpper(buf))
		errCh <- werr
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client, err := ipc.Dial(ctx, ep)
	if err != nil {
		t.Fatalf("Dial(%s): %v", ep, err)
	}
	defer client.Close()

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp := make([]byte, 5)
	if _, err := io.ReadFull(client, resp); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(resp) != "HELLO" {
		t.Fatalf("got %q want HELLO", string(resp))
	}
	if err := <-errCh; err != nil {
		t.Fatalf("server goroutine error: %v", err)
	}
}

func TestManagedProcessAndKillTree(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var cmdStr string
	if runtime.GOOS == "windows" {
		cmdStr = "echo HELLO_PROC"
	} else {
		cmdStr = "echo HELLO_PROC"
	}
	mp, err := StartManagedProcess(ProcessConfig{
		Command: cmdStr,
		Stdout:  &stdout,
		Stderr:  &stderr,
	})
	if err != nil {
		t.Fatalf("StartManagedProcess: %v", err)
	}
	defer mp.Close()
	code, err := mp.Wait()
	if err != nil || code != 0 {
		t.Fatalf("Wait: code=%d err=%v stderr=%s", code, err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "HELLO_PROC") {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}

	// Kill a long-running process quickly.
	var sleepCmd string
	if runtime.GOOS == "windows" {
		sleepCmd = "ping -n 30 127.0.0.1 >nul"
	} else {
		sleepCmd = "sleep 30"
	}
	mp2, err := StartManagedProcess(ProcessConfig{
		Command: sleepCmd,
		Stdout:  io.Discard,
		Stderr:  io.Discard,
	})
	if err != nil {
		t.Fatalf("StartManagedProcess sleep: %v", err)
	}
	defer mp2.Close()
	time.Sleep(150 * time.Millisecond)
	if err := mp2.KillTree(); err != nil {
		t.Fatalf("KillTree: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = mp2.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("process did not exit promptly after KillTree")
	}
}

func TestManagedProcessPTY(t *testing.T) {
	info := ProbeHostService()
	if info.PTY.State != protocol.CapAvailable {
		t.Skipf("PTY unavailable: %s", info.PTY.Reason)
	}
	var cmdStr string
	if runtime.GOOS == "windows" {
		cmdStr = "echo PTY_OK"
	} else {
		cmdStr = "echo PTY_OK"
	}
	mp, err := StartManagedProcess(ProcessConfig{
		Command: cmdStr,
		PTY:     true,
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("StartManagedProcess PTY: %v", err)
	}
	defer mp.Close()

	var out bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 1024)
		for {
			n, rerr := mp.PTY.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
				if strings.Contains(out.String(), "PTY_OK") {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	code, err := mp.Wait()
	if err != nil || code != 0 {
		t.Fatalf("PTY Wait: code=%d err=%v", code, err)
	}
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
	}
	_ = mp.PTY.Close()
	if !strings.Contains(out.String(), "PTY_OK") {
		t.Fatalf("expected PTY_OK in output, got %q", out.String())
	}
}

func TestCleanupOldBootstrappedBinaries(t *testing.T) {
	// Windows-style .infini-remote/bin
	winDir := filepath.Join(t.TempDir(), ".infini-remote", "bin")
	if err := os.MkdirAll(winDir, 0700); err != nil {
		t.Fatal(err)
	}
	currentWin := filepath.Join(winDir, "rwd-abcdef012345.exe")
	oldWin1 := filepath.Join(winDir, "rwd-111111111111.exe")
	oldWin2 := filepath.Join(winDir, "rwd-222222222222.exe")
	keepNamed := filepath.Join(winDir, "rwd-windows-amd64.exe")
	keepPlain := filepath.Join(winDir, "rwd.exe")
	keepNote := filepath.Join(winDir, "notes.txt")
	for _, f := range []string{currentWin, oldWin1, oldWin2, keepNamed, keepPlain, keepNote} {
		if err := os.WriteFile(f, []byte("bin"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if removed := CleanupOldBootstrappedBinaries(currentWin); removed != 2 {
		t.Fatalf("expected 2 old Windows rwd binaries removed, got %d", removed)
	}
	for _, gone := range []string{oldWin1, oldWin2} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, err=%v", gone, err)
		}
	}
	for _, kept := range []string{currentWin, keepNamed, keepPlain, keepNote} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to remain, err=%v", kept, err)
		}
	}

	// Unix-style .local/share/infini-remote/bin
	unixDir := filepath.Join(t.TempDir(), ".local", "share", "infini-remote", "bin")
	if err := os.MkdirAll(unixDir, 0700); err != nil {
		t.Fatal(err)
	}
	currentUnix := filepath.Join(unixDir, "rwd-fedcba987654")
	oldUnix := filepath.Join(unixDir, "rwd-000000000000")
	keepUnix := filepath.Join(unixDir, "rwd-linux-amd64")
	for _, f := range []string{currentUnix, oldUnix, keepUnix} {
		if err := os.WriteFile(f, []byte("bin"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if removed := CleanupOldBootstrappedBinaries(currentUnix); removed != 1 {
		t.Fatalf("expected 1 old Unix rwd binary removed, got %d", removed)
	}
	if _, err := os.Stat(oldUnix); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed", oldUnix)
	}
	if _, err := os.Stat(currentUnix); err != nil {
		t.Fatalf("expected %s to remain", currentUnix)
	}
	if _, err := os.Stat(keepUnix); err != nil {
		t.Fatalf("expected %s to remain", keepUnix)
	}

	// Unrelated directory must never be touched.
	otherDir := filepath.Join(t.TempDir(), "custom", "bin")
	if err := os.MkdirAll(otherDir, 0700); err != nil {
		t.Fatal(err)
	}
	curOther := filepath.Join(otherDir, "rwd-abcdef012345.exe")
	oldOther := filepath.Join(otherDir, "rwd-111111111111.exe")
	for _, f := range []string{curOther, oldOther} {
		if err := os.WriteFile(f, []byte("bin"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if removed := CleanupOldBootstrappedBinaries(curOther); removed != 0 {
		t.Fatalf("expected 0 removed outside bootstrapped dir, got %d", removed)
	}
	if _, err := os.Stat(oldOther); err != nil {
		t.Fatalf("file outside bootstrapped dir was removed")
	}
}

func TestMacBootstrapCleanupKeepsOpenBinary(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS lsof-based cleanup")
	}
	dir := filepath.Join(t.TempDir(), "infini-remote", "bin")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "rwd-111111111111")
	current := filepath.Join(dir, "rwd-222222222222")
	for _, path := range []string{old, current} {
		if err := os.WriteFile(path, []byte("fixture"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	open, err := os.Open(old)
	if err != nil {
		t.Fatal(err)
	}
	if removed := CleanupOldBootstrappedBinaries(current); removed != 0 {
		_ = open.Close()
		t.Fatalf("cleanup removed %d files while the previous binary was open", removed)
	}
	if err := open.Close(); err != nil {
		t.Fatal(err)
	}
	if removed := CleanupOldBootstrappedBinaries(current); removed != 1 {
		t.Fatalf("cleanup removed %d files after the previous binary closed, want 1", removed)
	}
}
