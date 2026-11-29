//go:build linux || darwin

package platform

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type unixFileCommitter struct {
	locker *PathLocker
}

func NewFileCommitter() FileCommitter {
	return &unixFileCommitter{locker: NewPathLocker()}
}

func (c *unixFileCommitter) Commit(req CommitRequest) (*CommitResult, error) {
	rel, err := ValidateRelPath(req.RelPath)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "Use a relative path strictly inside the workspace root.", nil)
	}
	absRoot, err := filepath.Abs(req.WorkspaceRoot)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, fmt.Sprintf("resolve workspace root: %v", err), "", nil)
	}
	unlock := c.locker.Lock(absRoot + "\x00" + rel)
	defer unlock()

	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, mapOSError(err, protocol.SideEffectNone, "open workspace root")
	}
	defer root.Close()

	parentRel := path.Dir(rel)
	if parentRel != "." {
		if req.CreateParents {
			if err := mkdirAllRoot(root, parentRel); err != nil {
				return nil, mapOSError(err, protocol.SideEffectNone, "create parent directories")
			}
		} else {
			st, err := root.Stat(parentRel)
			if err != nil {
				return nil, mapOSError(err, protocol.SideEffectNone, "stat parent directory")
			}
			if !st.IsDir() {
				return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "parent path is not a directory", "", nil)
			}
		}
	}

	// Reject symlinks on target itself so writes cannot escape via symlink.
	existingMode := os.FileMode(0644)
	if req.Mode != 0 {
		existingMode = req.Mode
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
		if req.Mode == 0 {
			existingMode = lst.Mode().Perm()
		}
		curHash, err := hashCommitTarget(root, rel)
		if err != nil {
			return nil, mapOSError(err, protocol.SideEffectNone, "read existing file")
		}
		existingHash = curHash
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, mapOSError(err, protocol.SideEffectNone, "stat target file")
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
	tmpRel := tempRelPath(parentRel, path.Base(rel))
	tmpFile, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, existingMode)
	if err != nil {
		return nil, mapOSError(err, protocol.SideEffectNone, "create temp file")
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = root.Remove(tmpRel)
		}
	}()

	newHash, size, err := writeCommitContent(tmpFile, req)
	if err != nil {
		_ = tmpFile.Close()
		var rpcErr *protocol.RPCError
		if errors.As(err, &rpcErr) {
			return nil, rpcErr
		}
		return nil, mapOSError(err, protocol.SideEffectNone, "write temp file")
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return nil, mapOSError(err, protocol.SideEffectNone, "sync temp file")
	}
	if err := tmpFile.Chmod(existingMode); err != nil {
		_ = tmpFile.Close()
		return nil, mapOSError(err, protocol.SideEffectNone, "chmod temp file")
	}
	if err := tmpFile.Close(); err != nil {
		return nil, mapOSError(err, protocol.SideEffectNone, "close temp file")
	}

	// Re-verify expected_hash right before swap to narrow external-writer race window.
	if req.ExpectedHash != "" || req.ExpectAbsent {
		curHash, err := hashCommitTarget(root, rel)
		if req.ExpectAbsent {
			if err == nil {
				return nil, protocol.ConflictError("file appeared concurrently before commit", map[string]any{
					"exists":       true,
					"current_hash": curHash,
					"path":         rel,
				})
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, mapOSError(err, protocol.SideEffectNone, "recheck target")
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
				return nil, mapOSError(err, protocol.SideEffectNone, "recheck target")
			}
			if curHash != req.ExpectedHash {
				return nil, protocol.ConflictError("file modified concurrently before commit", map[string]any{
					"exists":        true,
					"expected_hash": req.ExpectedHash,
					"current_hash":  curHash,
					"path":          rel,
				})
			}
		}
	}

	if req.ExpectAbsent {
		// Atomic create-if-absent using hard link + remove tmp so an external creator is never overwritten.
		if err := root.Link(tmpRel, rel); err != nil {
			if errors.Is(err, os.ErrExist) {
				curHash, _ := hashCommitTarget(root, rel)
				return nil, protocol.ConflictError("file created concurrently", map[string]any{
					"exists":       true,
					"current_hash": curHash,
					"path":         rel,
				})
			}
			return nil, mapOSError(err, protocol.SideEffectNone, "link temp file")
		} else {
			_ = root.Remove(tmpRel)
			cleanupTmp = false
		}
	} else {
		if err := root.Rename(tmpRel, rel); err != nil {
			return nil, mapOSError(err, protocol.SideEffectNone, "atomic rename")
		}
		cleanupTmp = false
	}

	// Best-effort fsync parent directory for durability.
	if dir, err := root.Open(parentRel); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}

	return &CommitResult{
		OldSHA256: existingHash,
		NewSHA256: newHash,
		Size:      size,
		Created:   !exists,
	}, nil
}

func mkdirAllRoot(root *os.Root, relDir string) error {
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

func tempRelPath(parentRel, base string) string {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	name := fmt.Sprintf(".%s.rwd-tmp-%s", base, hex.EncodeToString(rnd[:]))
	if parentRel == "." || parentRel == "" {
		return name
	}
	return parentRel + "/" + name
}

func mapOSError(err error, se protocol.SideEffectState, op string) *protocol.RPCError {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrPermission) {
		return protocol.NewError(protocol.ErrPermissionDenied, false, se, fmt.Sprintf("%s: %v", op, err), "Check file or directory permissions on target.", nil)
	}
	if errors.Is(err, os.ErrNotExist) {
		return protocol.NewError(protocol.ErrNotFound, false, se, fmt.Sprintf("%s: %v", op, err), "Verify target path exists or enable create_parents.", nil)
	}
	msg := err.Error()
	if strings.Contains(msg, "escapes from parent") || strings.Contains(msg, "outside") {
		return protocol.NewError(protocol.ErrOutsideWorkspace, false, se, fmt.Sprintf("%s: %v", op, err), "Path or symlink escapes authorized workspace root.", nil)
	}
	return protocol.NewError(protocol.ErrInternal, false, se, fmt.Sprintf("%s: %v", op, err), "", nil)
}
