//go:build windows

package platform

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

var (
	kernel32DLL              = windows.NewLazySystemDLL("kernel32.dll")
	procReplaceFileW         = kernel32DLL.NewProc("ReplaceFileW")
)

const (
	replaceFileWriteThrough       = 0x00000001
	errUnableToMoveReplacement    = syscall.Errno(1176)
	errUnableToMoveReplacement2   = syscall.Errno(1177)
	errSharingViolation           = syscall.Errno(32)
	errLockViolation              = syscall.Errno(33)
)

type windowsFileCommitter struct {
	locker *PathLocker
}

func NewFileCommitter() FileCommitter {
	return &windowsFileCommitter{locker: NewPathLocker()}
}

func (c *windowsFileCommitter) Commit(req CommitRequest) (*CommitResult, error) {
	rel, err := ValidateRelPath(req.RelPath)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "Use a relative path strictly inside the workspace root.", nil)
	}
	absRoot, err := filepath.Abs(req.WorkspaceRoot)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, fmt.Sprintf("resolve workspace root: %v", err), "", nil)
	}
	// Windows paths are case-insensitive; normalize lock key to lowercase.
	unlock := c.locker.Lock(strings.ToLower(absRoot + "\x00" + rel))
	defer unlock()

	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, mapWinOSError(err, protocol.SideEffectNone, "open workspace root")
	}
	defer root.Close()

	parentRel := path.Dir(rel)
	if parentRel != "." {
		if req.CreateParents {
			if err := mkdirAllRootWin(root, parentRel); err != nil {
				return nil, mapWinOSError(err, protocol.SideEffectNone, "create parent directories")
			}
		} else {
			st, err := root.Stat(parentRel)
			if err != nil {
				return nil, mapWinOSError(err, protocol.SideEffectNone, "stat parent directory")
			}
			if !st.IsDir() {
				return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "parent path is not a directory", "", nil)
			}
		}
	}

	var existingHash string
	var exists bool
	if lst, err := root.Lstat(rel); err == nil {
		if lst.Mode()&os.ModeSymlink != 0 {
			return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, "refusing to commit through symlink target", "Target the real file path inside the workspace.", nil)
		}
		if lst.IsDir() {
			return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "target path is a directory", "", nil)
		}
		exists = true
		curBytes, err := readAllRootWin(root, rel)
		if err != nil {
			return nil, mapWinOSError(err, protocol.SideEffectNone, "read existing file")
		}
		existingHash = SHA256Hex(curBytes)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, mapWinOSError(err, protocol.SideEffectNone, "stat target file")
	}

	if req.ExpectAbsent && exists {
		return nil, protocol.ConflictError("file already exists", map[string]any{
			"exists":       true,
			"current_hash": existingHash,
			"path":         rel,
		})
	}
	if req.ExpectedHash != "" {
		if !exists {
			return nil, protocol.ConflictError("expected existing file is missing", map[string]any{
				"exists":        false,
				"expected_hash": req.ExpectedHash,
				"path":          rel,
			})
		}
		if existingHash != req.ExpectedHash {
			return nil, protocol.ConflictError("file modified concurrently (hash mismatch)", map[string]any{
				"exists":        true,
				"expected_hash": req.ExpectedHash,
				"current_hash":  existingHash,
				"path":          rel,
			})
		}
	}

	// Write complete payload to same-directory temporary file via os.Root.
	tmpRel := tempRelPathWin(parentRel, path.Base(rel))
	tmpFile, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, mapWinOSError(err, protocol.SideEffectNone, "create temp file")
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = root.Remove(tmpRel)
		}
	}()

	if _, err := tmpFile.Write(req.Data); err != nil {
		_ = tmpFile.Close()
		return nil, mapWinOSError(err, protocol.SideEffectNone, "write temp file")
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return nil, mapWinOSError(err, protocol.SideEffectNone, "sync temp file")
	}
	if err := tmpFile.Close(); err != nil {
		return nil, mapWinOSError(err, protocol.SideEffectNone, "close temp file")
	}

	// Re-verify preconditions right before commit.
	if req.ExpectedHash != "" || req.ExpectAbsent {
		curBytes, err := readAllRootWin(root, rel)
		if req.ExpectAbsent {
			if err == nil {
				return nil, protocol.ConflictError("file appeared concurrently before commit", map[string]any{
					"exists":       true,
					"current_hash": SHA256Hex(curBytes),
					"path":         rel,
				})
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, mapWinOSError(err, protocol.SideEffectNone, "recheck target")
			}
		} else {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil, protocol.ConflictError("file removed concurrently before commit", map[string]any{
						"exists":        false,
						"expected_hash": req.ExpectedHash,
						"path":          rel,
					})
				}
				return nil, mapWinOSError(err, protocol.SideEffectNone, "recheck target")
			}
			recheckHash := SHA256Hex(curBytes)
			if recheckHash != req.ExpectedHash {
				return nil, protocol.ConflictError("file modified concurrently before commit", map[string]any{
					"exists":        true,
					"expected_hash": req.ExpectedHash,
					"current_hash":  recheckHash,
					"path":          rel,
				})
			}
		}
	}

	absTmp := filepath.Join(absRoot, filepath.FromSlash(tmpRel))
	absTarget := filepath.Join(absRoot, filepath.FromSlash(rel))
	newHash := SHA256Hex(req.Data)

	if !exists || req.ExpectAbsent {
		// MoveFileExW without MOVEFILE_REPLACE_EXISTING fails atomically if target already exists.
		fromPtr, err := windows.UTF16PtrFromString(absTmp)
		if err != nil {
			return nil, mapWinOSError(err, protocol.SideEffectNone, "encode temp path")
		}
		toPtr, err := windows.UTF16PtrFromString(absTarget)
		if err != nil {
			return nil, mapWinOSError(err, protocol.SideEffectNone, "encode target path")
		}
		if err := windows.MoveFileEx(fromPtr, toPtr, 0); err != nil {
			if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
				curHash := ""
				if cur, rerr := readAllRootWin(root, rel); rerr == nil {
					curHash = SHA256Hex(cur)
				}
				return nil, protocol.ConflictError("file created concurrently", map[string]any{
					"exists":       true,
					"current_hash": curHash,
					"path":         rel,
				})
			}
			return nil, mapWinOSError(err, protocol.SideEffectNone, "create target file")
		}
		cleanupTmp = false
	} else {
		// Replace existing file atomically via Win32 ReplaceFileW with short retries for transient AV/indexer sharing locks.
		var repErr error
		for attempt := 0; attempt < 4; attempt++ {
			repErr = replaceFileWin(absTarget, absTmp)
			if repErr == nil {
				cleanupTmp = false
				break
			}
			if errors.Is(repErr, errSharingViolation) || errors.Is(repErr, errLockViolation) {
				time.Sleep(time.Duration(25*(attempt+1)) * time.Millisecond)
				continue
			}
			break
		}
		if repErr != nil {
			// For ambiguous replacement errors, read back target to determine actual outcome.
			if errors.Is(repErr, errUnableToMoveReplacement) || errors.Is(repErr, errUnableToMoveReplacement2) {
				if cur, rerr := readAllRootWin(root, rel); rerr == nil {
					curHash := SHA256Hex(cur)
					if curHash == newHash {
						cleanupTmp = false
						return &CommitResult{
							OldSHA256: existingHash,
							NewSHA256: newHash,
							Size:      int64(len(req.Data)),
							Created:   false,
						}, nil
					}
					if curHash == existingHash {
						return nil, protocol.NewError(protocol.ErrPermissionDenied, true, protocol.SideEffectNone, fmt.Sprintf("ReplaceFileW failed while preserving original file: %v", repErr), "Close processes locking the file and retry.", map[string]any{"current_hash": curHash})
					}
					return nil, protocol.OutcomeUnknownError(fmt.Sprintf("ReplaceFileW returned ambiguous error (%v) and target hash changed unexpectedly", repErr), map[string]any{
						"path":          rel,
						"expected_hash": existingHash,
						"new_hash":      newHash,
						"current_hash":  curHash,
					})
				}
				return nil, protocol.OutcomeUnknownError(fmt.Sprintf("ReplaceFileW returned ambiguous error (%v) and read-back failed", repErr), map[string]any{"path": rel})
			}
			if errors.Is(repErr, errSharingViolation) || errors.Is(repErr, errLockViolation) {
				return nil, protocol.NewError(protocol.ErrPermissionDenied, true, protocol.SideEffectNone, fmt.Sprintf("target file is locked by another process: %v", repErr), "Close the application holding the file lock and retry; original file is intact.", map[string]any{"path": rel, "current_hash": existingHash})
			}
			return nil, mapWinOSError(repErr, protocol.SideEffectNone, "ReplaceFileW")
		}
	}

	return &CommitResult{
		OldSHA256: existingHash,
		NewSHA256: newHash,
		Size:      int64(len(req.Data)),
		Created:   !exists,
	}, nil
}

func replaceFileWin(replacedPath, replacementPath string) error {
	replacedPtr, err := windows.UTF16PtrFromString(replacedPath)
	if err != nil {
		return err
	}
	replacementPtr, err := windows.UTF16PtrFromString(replacementPath)
	if err != nil {
		return err
	}
	r1, _, e1 := procReplaceFileW.Call(
		uintptr(unsafe.Pointer(replacedPtr)),
		uintptr(unsafe.Pointer(replacementPtr)),
		0, // lpBackupFileName
		uintptr(replaceFileWriteThrough),
		0,
		0,
	)
	if r1 == 0 {
		if e1 != nil && e1 != syscall.Errno(0) {
			return e1
		}
		return fmt.Errorf("ReplaceFileW failed with unknown error")
	}
	return nil
}

func mkdirAllRootWin(root *os.Root, relDir string) error {
	parts := strings.Split(relDir, "/")
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = cur + "/" + p
		}
		st, err := root.Lstat(cur)
		if err == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("path component %q is a symlink", cur)
			}
			if !st.IsDir() {
				return fmt.Errorf("path component %q is not a directory", cur)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := root.Mkdir(cur, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

func readAllRootWin(root *os.Root, rel string) ([]byte, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func tempRelPathWin(parentRel, base string) string {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	name := fmt.Sprintf(".%s.rwd-tmp-%s", base, hex.EncodeToString(rnd[:]))
	if parentRel == "." || parentRel == "" {
		return name
	}
	return parentRel + "/" + name
}

func mapWinOSError(err error, se protocol.SideEffectState, op string) *protocol.RPCError {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, errSharingViolation) || errors.Is(err, errLockViolation) {
		return protocol.NewError(protocol.ErrPermissionDenied, false, se, fmt.Sprintf("%s: %v", op, err), "Check file permissions or process locks on Windows target.", nil)
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return protocol.NewError(protocol.ErrNotFound, false, se, fmt.Sprintf("%s: %v", op, err), "Verify target path exists or enable create_parents.", nil)
	}
	msg := err.Error()
	if strings.Contains(msg, "escapes from parent") || strings.Contains(msg, "outside") || strings.Contains(msg, "invalid path") {
		return protocol.NewError(protocol.ErrOutsideWorkspace, false, se, fmt.Sprintf("%s: %v", op, err), "Path or symlink escapes authorized workspace root.", nil)
	}
	return protocol.NewError(protocol.ErrInternal, false, se, fmt.Sprintf("%s: %v", op, err), "", nil)
}
