package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// DefaultStateDir returns the per-user state directory for rwd.
func DefaultStateDir() (string, error) {
	if v := strings.TrimSpace(os.Getenv("RWD_STATE_DIR")); v != "" {
		return filepath.Clean(v), nil
	}
	id, err := CurrentUserIdentity()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "windows":
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			return filepath.Join(localAppData, "infini-remote"), nil
		}
		return filepath.Join(id.HomeDir, "AppData", "Local", "infini-remote"), nil
	case "darwin":
		return filepath.Join(id.HomeDir, "Library", "Application Support", "infini-remote"), nil
	default:
		if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
			return filepath.Join(xdg, "infini-remote"), nil
		}
		return filepath.Join(id.HomeDir, ".local", "state", "infini-remote"), nil
	}
}

// ResolveStateDir resolves overrides before the runtime or worker changes its working directory.
func ResolveStateDir(stateDir string) (string, error) {
	if stateDir == "" {
		var err error
		stateDir, err = DefaultStateDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Abs(stateDir)
}

// DefaultRuntimeDir returns the 0700 user-private runtime directory for Unix sockets.
func DefaultRuntimeDir(stateDir string) (string, error) {
	if runtime.GOOS == "windows" {
		return stateDir, nil
	}
	if stateDir != "" {
		return filepath.Join(stateDir, "run"), nil
	}
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		return filepath.Join(xdg, "infini-remote"), nil
	}
	id, err := CurrentUserIdentity()
	if err != nil {
		return "", err
	}
	return filepath.Join(os.TempDir(), "infini-remote-"+id.UserID), nil
}

func stateNamespace(stateDir string) string {
	clean := filepath.Clean(stateDir)
	sum := sha256.Sum256([]byte(strings.ToLower(clean)))
	return hex.EncodeToString(sum[:6])
}

// ServeEndpoint returns the user-private LocalIPC endpoint for `rwd serve`.
func ServeEndpoint(stateDir string) (string, error) {
	if runtime.GOOS == "windows" {
		id, err := CurrentUserIdentity()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(`\\.\pipe\infini-remote-%s-%s-serve`, sanitizeForPipe(id.UserID), stateNamespace(stateDir)), nil
	}
	runDir, err := DefaultRuntimeDir(stateDir)
	if err != nil {
		return "", err
	}
	// Keep Unix socket path short (< 100 bytes for macOS/Linux sun_path limit).
	sockPath := filepath.Join(runDir, "serve.sock")
	if len(sockPath) > 95 {
		id, _ := CurrentUserIdentity()
		sockPath = filepath.Join(os.TempDir(), fmt.Sprintf("rwd-%s-%s.sock", id.UserID, stateNamespace(stateDir)))
	}
	return sockPath, nil
}

// JobControlEndpoint returns the user-private LocalIPC endpoint for a specific job-shim.
func JobControlEndpoint(stateDir, jobID string) (string, error) {
	if runtime.GOOS == "windows" {
		id, err := CurrentUserIdentity()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(`\\.\pipe\infini-remote-%s-%s-job-%s`, sanitizeForPipe(id.UserID), stateNamespace(stateDir), sanitizeForPipe(jobID)), nil
	}
	runDir, err := DefaultRuntimeDir(stateDir)
	if err != nil {
		return "", err
	}
	sockPath := filepath.Join(runDir, "jobs", jobID+".sock")
	if len(sockPath) > 95 {
		id, _ := CurrentUserIdentity()
		sum := sha256.Sum256([]byte(stateDir + ":" + jobID))
		sockPath = filepath.Join(os.TempDir(), fmt.Sprintf("rwdj-%s-%s.sock", id.UserID, hex.EncodeToString(sum[:8])))
	}
	return sockPath, nil
}

// GUIWorkerEndpoint returns the user-private LocalIPC endpoint for `rwd gui-worker`.
func GUIWorkerEndpoint(stateDir string) (string, error) {
	if runtime.GOOS == "windows" {
		id, err := CurrentUserIdentity()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(`\\.\pipe\infini-remote-%s-%s-gui`, sanitizeForPipe(id.UserID), stateNamespace(stateDir)), nil
	}
	runDir, err := DefaultRuntimeDir(stateDir)
	if err != nil {
		return "", err
	}
	sockPath := filepath.Join(runDir, "gui.sock")
	if len(sockPath) > 95 {
		id, _ := CurrentUserIdentity()
		sockPath = filepath.Join(os.TempDir(), fmt.Sprintf("rwdg-%s-%s.sock", id.UserID, stateNamespace(stateDir)))
	}
	return sockPath, nil
}

func sanitizeForPipe(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// ValidateRelPath ensures relPath is a clean relative path strictly inside the workspace root.
func ValidateRelPath(relPath string) (string, error) {
	if relPath == "" {
		return "", fmt.Errorf("empty relative path")
	}
	if strings.ContainsRune(relPath, 0) {
		return "", fmt.Errorf("path contains NUL byte")
	}
	norm := strings.ReplaceAll(relPath, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return "", fmt.Errorf("absolute path not allowed: %s", relPath)
	}
	if len(norm) >= 2 && ((norm[0] >= 'a' && norm[0] <= 'z') || (norm[0] >= 'A' && norm[0] <= 'Z')) && norm[1] == ':' {
		return "", fmt.Errorf("drive-qualified path not allowed: %s", relPath)
	}
	cleaned := filepath.ToSlash(filepath.Clean(norm))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("path escapes workspace root: %s", relPath)
	}
	return cleaned, nil
}
