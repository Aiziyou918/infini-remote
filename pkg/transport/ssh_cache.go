package transport

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type bootstrapTarget struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
	Hash string `json:"sha256"`
}

func (target bootstrapTarget) remoteDir() string {
	if target.OS == "windows" {
		return ".infini-remote/bin"
	}
	return ".local/share/infini-remote/bin"
}

func (target bootstrapTarget) remotePath() string {
	name := "rwd-" + target.Hash[:12]
	if target.OS == "windows" {
		name += ".exe"
	}
	return path.Join(target.remoteDir(), name)
}

func (target bootstrapTarget) matchesLocalBinary(opts DialOptions) bool {
	hash, err := localRWDBinaryHash(opts, target.OS, target.Arch)
	if err != nil {
		return opts.LocalRWDBinPath == "" && opts.LocalRWDBinDir == ""
	}
	return hash == target.Hash
}

func localRWDBinaryHash(opts DialOptions, targetOS, targetArch string) (string, error) {
	file, err := resolveLocalRWDBinary(opts, targetOS, targetArch)
	if err != nil {
		return "", err
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func bootstrapCachePath(opts DialOptions) string {
	if !opts.AutoBootstrap {
		return ""
	}
	dir := opts.BootstrapCacheDir
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(base, "infini-remote", "ssh-bootstrap")
	}
	key, _ := json.Marshal(append([]string{opts.Host, opts.SSHBin, opts.RemoteRWDBin, opts.LocalRWDBinPath, opts.LocalRWDBinDir}, opts.SSHArgs...))
	return filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256(key)))
}

func readBootstrapCache(file string) (target bootstrapTarget, ok bool) {
	if file == "" {
		return target, false
	}
	f, err := os.Open(file)
	if err != nil {
		return target, false
	}
	defer f.Close()
	if err := json.NewDecoder(io.LimitReader(f, 4096)).Decode(&target); err != nil {
		return target, false
	}
	if target.OS != "windows" && target.OS != "linux" && target.OS != "darwin" {
		return target, false
	}
	if target.Arch == "" || strings.ContainsAny(target.Arch, `/\`) {
		return target, false
	}
	_, err = hex.DecodeString(target.Hash)
	return target, err == nil && len(target.Hash) == 64 && target.Hash == strings.ToLower(target.Hash)
}

func writeBootstrapCache(file string, target bootstrapTarget) {
	if file == "" {
		return
	}
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".rwd-*.tmp")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	writeErr := json.NewEncoder(f).Encode(target)
	closeErr := f.Close()
	if writeErr == nil && closeErr == nil {
		_ = os.Rename(f.Name(), file)
	}
}
