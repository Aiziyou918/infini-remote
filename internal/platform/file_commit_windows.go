//go:build windows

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
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

var kernel32DLL = windows.NewLazySystemDLL("kernel32.dll")
var procReOpenFile = kernel32DLL.NewProc("ReOpenFile")

const (
	errSharingViolation = syscall.Errno(32)
	errLockViolation    = syscall.Errno(33)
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

	parent, err := root.OpenRoot(parentRel)
	if err != nil {
		return nil, mapWinOSError(err, protocol.SideEffectNone, "open target directory")
	}
	defer parent.Close()
	name := path.Base(rel)

	var existingHash string
	var exists bool
	if lst, err := parent.Lstat(name); err == nil {
		if lst.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, "refusing to commit through symlink target", "Target the real file path inside the workspace.", nil)
		}
		if lst.IsDir() {
			return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "target path is a directory", "", nil)
		}
		exists = true
		curHash, err := hashCommitTarget(parent, name)
		if err != nil {
			return nil, mapWinOSError(err, protocol.SideEffectNone, "read existing file")
		}
		existingHash = curHash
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
	tmpRel := tempNameWin(name)
	tmpFile, err := parent.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, mapWinOSError(err, protocol.SideEffectNone, "create temp file")
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = parent.Remove(tmpRel)
		}
	}()

	newHash, size, err := writeCommitContent(tmpFile, req)
	if err != nil {
		_ = tmpFile.Close()
		var rpcErr *protocol.RPCError
		if errors.As(err, &rpcErr) {
			return nil, rpcErr
		}
		return nil, mapWinOSError(err, protocol.SideEffectNone, "write temp file")
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return nil, mapWinOSError(err, protocol.SideEffectNone, "sync temp file")
	}
	renameHandle, err := reopenWindowsFile(tmpFile, windows.DELETE)
	if err != nil {
		_ = tmpFile.Close()
		return nil, mapWinOSError(err, protocol.SideEffectNone, "open temporary file for rename")
	}
	defer windows.CloseHandle(renameHandle)
	if exists {
		if err := preserveWindowsDACL(parent, name, tmpFile); err != nil {
			_ = tmpFile.Close()
			if errors.Is(err, os.ErrNotExist) {
				return nil, protocol.ConflictError("file removed concurrently before commit", map[string]any{"exists": false, "path": rel})
			}
			return nil, mapWinOSError(err, protocol.SideEffectNone, "preserve target file permissions")
		}
	}
	if err := tmpFile.Close(); err != nil {
		return nil, mapWinOSError(err, protocol.SideEffectNone, "close temp file")
	}

	// Re-verify preconditions right before commit.
	if req.ExpectedHash != "" || req.ExpectAbsent {
		curHash, err := hashCommitTarget(parent, name)
		if req.ExpectAbsent {
			if err == nil {
				return nil, protocol.ConflictError("file appeared concurrently before commit", map[string]any{
					"exists":       true,
					"current_hash": curHash,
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

	// Rename the opened temporary file within its own pinned directory.
	var renameErr error
	for attempt := 0; attempt < 4; attempt++ {
		renameErr = renameWindowsFile(renameHandle, name, exists && !req.ExpectAbsent)
		if !errors.Is(renameErr, errSharingViolation) && !errors.Is(renameErr, errLockViolation) {
			break
		}
		time.Sleep(time.Duration(25*(attempt+1)) * time.Millisecond)
	}
	if renameErr != nil {
		if !exists && errors.Is(renameErr, os.ErrExist) {
			curHash, _ := hashCommitTarget(parent, name)
			return nil, protocol.ConflictError("file created concurrently", map[string]any{
				"exists": true, "current_hash": curHash, "path": rel,
			})
		}
		return nil, mapWinOSError(renameErr, protocol.SideEffectNone, "rename temporary file")
	}
	cleanupTmp = false

	return &CommitResult{
		OldSHA256: existingHash,
		NewSHA256: newHash,
		Size:      size,
		Created:   !exists,
	}, nil
}

func reopenWindowsFile(file *os.File, access uint32) (windows.Handle, error) {
	fd, _, err := procReOpenFile.Call(file.Fd(), uintptr(access),
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, 0)
	if windows.Handle(fd) == windows.InvalidHandle {
		return windows.InvalidHandle, err
	}
	return windows.Handle(fd), nil
}

func renameWindowsFile(file windows.Handle, name string, replace bool) error {
	dest, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	type renameInformation struct {
		flags  uint32
		root   windows.Handle
		length uint32
		name   [1]uint16
	}
	header := int(unsafe.Offsetof(renameInformation{}.name))
	nameBytes := (len(dest) - 1) * 2
	size := header + nameBytes
	buffer := make([]byte, max(size, int(unsafe.Sizeof(renameInformation{}))))
	info := (*renameInformation)(unsafe.Pointer(&buffer[0]))
	info.length = uint32(nameBytes)
	copy(unsafe.Slice(&info.name[0], len(dest)-1), dest[:len(dest)-1])

	var status windows.IO_STATUS_BLOCK
	if replace {
		const fileRenameInformationEx = 65
		info.flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
		err = windows.NtSetInformationFile(file, &status, &buffer[0], uint32(size), fileRenameInformationEx)
		var ntStatus windows.NTStatus
		if errors.As(err, &ntStatus) {
			err = ntStatus.Errno()
		}
		if !errors.Is(err, windows.ERROR_NOT_SUPPORTED) && !errors.Is(err, windows.ERROR_INVALID_FUNCTION) &&
			!errors.Is(err, windows.ERROR_INVALID_PARAMETER) && !errors.Is(err, windows.ERROR_INVALID_LEVEL) {
			return err
		}
		info.flags = windows.FILE_RENAME_REPLACE_IF_EXISTS
	}
	err = windows.NtSetInformationFile(file, &status, &buffer[0], uint32(size), windows.FileRenameInformation)
	var ntStatus windows.NTStatus
	if errors.As(err, &ntStatus) {
		return ntStatus.Errno()
	}
	return err
}

func preserveWindowsDACL(root *os.Root, rel string, replacement *os.File) error {
	var flags uint32
	if err := windows.GetVolumeInformationByHandle(windows.Handle(replacement.Fd()), nil, 0, nil, nil, &flags, nil, 0); err == nil &&
		flags&windows.FILE_PERSISTENT_ACLS == 0 {
		return nil
	}

	target, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer target.Close()
	existing, err := windows.GetSecurityInfo(windows.Handle(target.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	inherited, err := windows.GetSecurityInfo(windows.Handle(replacement.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if existing.String() == inherited.String() {
		return nil
	}
	dacl, _, err := existing.DACL()
	if err != nil {
		return err
	}
	control, _, err := existing.Control()
	if err != nil {
		return err
	}
	aclFlags := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
	if control&windows.SE_DACL_PROTECTED != 0 {
		aclFlags = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	fd, err := reopenWindowsFile(replacement, windows.WRITE_DAC)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(fd)
	return windows.SetSecurityInfo(fd, windows.SE_FILE_OBJECT, aclFlags, nil, nil, dacl, nil)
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
			if st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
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

func tempNameWin(base string) string {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf(".%s.rwd-tmp-%s", base, hex.EncodeToString(rnd[:]))
}

func mapWinOSError(err error, se protocol.SideEffectState, op string) *protocol.RPCError {
	if err == nil {
		return nil
	}
	retryable := errors.Is(err, errSharingViolation) || errors.Is(err, errLockViolation)
	if errors.Is(err, os.ErrPermission) || errors.Is(err, windows.ERROR_ACCESS_DENIED) || retryable {
		return protocol.NewError(protocol.ErrPermissionDenied, retryable, se, fmt.Sprintf("%s: %v", op, err), "Check file permissions or process locks on Windows target.", nil)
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
