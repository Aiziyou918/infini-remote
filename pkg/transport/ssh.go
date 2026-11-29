package transport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// SSHHostEntry represents a host alias discovered from the user's ~/.ssh/config.
type SSHHostEntry struct {
	Alias     string `json:"alias"`
	HostName  string `json:"host_name,omitempty"`
	User      string `json:"user,omitempty"`
	Port      string `json:"port,omitempty"`
	ProxyJump string `json:"proxy_jump,omitempty"`
}

// ParseSSHConfigHosts parses ~/.ssh/config (and Include directives) into host aliases.
func ParseSSHConfigHosts() ([]SSHHostEntry, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(home, ".ssh", "config")
	return ParseSSHConfigFile(cfgPath)
}

func ParseSSHConfigFile(cfgPath string) ([]SSHHostEntry, error) {
	seen := make(map[string]bool)
	var entries []SSHHostEntry
	if err := parseSSHConfigRecursive(cfgPath, seen, &entries); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return entries, nil
}

func parseSSHConfigRecursive(cfgPath string, visited map[string]bool, out *[]SSHHostEntry) error {
	abs, err := filepath.Abs(cfgPath)
	if err != nil {
		return err
	}
	if visited[abs] {
		return nil
	}
	visited[abs] = true

	f, err := os.Open(abs)
	if err != nil {
		return err
	}
	defer f.Close()

	baseDir := filepath.Dir(abs)
	var current []int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := splitSSHConfigLine(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.ToLower(fields[0])
		vals := fields[1:]

		switch key {
		case "include":
			for _, pat := range vals {
				if !filepath.IsAbs(pat) {
					pat = filepath.Join(baseDir, pat)
				}
				matches, _ := filepath.Glob(pat)
				for _, m := range matches {
					_ = parseSSHConfigRecursive(m, visited, out)
				}
			}
		case "host":
			current = nil
			for _, alias := range vals {
				if strings.ContainsAny(alias, "*?!") {
					continue
				}
				*out = append(*out, SSHHostEntry{Alias: alias})
				current = append(current, len(*out)-1)
			}
		case "hostname":
			for _, i := range current {
				e := &(*out)[i]
				if e.HostName == "" {
					e.HostName = vals[0]
				}
			}
		case "user":
			for _, i := range current {
				e := &(*out)[i]
				if e.User == "" {
					e.User = vals[0]
				}
			}
		case "port":
			for _, i := range current {
				e := &(*out)[i]
				if e.Port == "" {
					e.Port = vals[0]
				}
			}
		case "proxyjump":
			for _, i := range current {
				e := &(*out)[i]
				if e.ProxyJump == "" {
					e.ProxyJump = strings.Join(vals, ",")
				}
			}
		}
	}
	return sc.Err()
}

func splitSSHConfigLine(line string) []string {
	// Support both `Key Value` and `Key=Value`.
	line = strings.TrimSpace(line)
	var fields []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if !inQuote && (c == ' ' || c == '\t' || (c == '=' && len(fields) == 0)) {
			if cur.Len() > 0 {
				fields = append(fields, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		fields = append(fields, cur.String())
	}
	return fields
}

// ParseHostPath splits `host:path` while preserving Windows drive letters like `win-dev:D:/code/app`.
func ParseHostPath(spec string) (host, remotePath string, ok bool) {
	idx := strings.IndexByte(spec, ':')
	if idx <= 0 {
		return "", "", false
	}
	// Avoid mistaking local Windows drive paths (`C:\foo` or `D:/bar`) for a 1-letter host name.
	if idx == 1 {
		return "", "", false
	}
	return spec[:idx], spec[idx+1:], true
}

// DialOptions configures how rw connects to a target host.
type DialOptions struct {
	Host                     string
	SSHBin                   string
	SFTPBin                  string
	SSHArgs                  []string
	RemoteRWDBin             string
	LocalRWDBinDir           string // directory containing prebuilt rwd-<os>-<arch>[.exe] binaries for auto-bootstrap
	LocalRWDBinPath          string // explicit rwd binary to upload if remote is missing or mismatched
	BootstrapCacheDir        string // overrides the per-user bootstrap cache location
	StateDir                 string
	DirectCommand            []string // if non-empty, spawns this local command instead of ssh (used for local/testing)
	HandshakeTimeout         time.Duration
	AutoBootstrap            bool
	AllowServeBinaryMismatch bool // for diagnostics and explicit shutdown of the existing serve
}

// Dial connects to a target host via system ssh -T (or DirectCommand), performs handshake, and opens yamux.
func Dial(ctx context.Context, opts DialOptions) (*ClientSession, error) {
	if len(opts.DirectCommand) > 0 {
		sess, err := dialCommand(ctx, opts.DirectCommand[0], opts.DirectCommand[1:], opts.HandshakeTimeout)
		if err != nil {
			return nil, connectError(err)
		}
		expected, err := configuredRWDHash(opts, sess.Meta)
		if err != nil {
			_ = sess.Close()
			return nil, err
		}
		return checkServeBinary(sess, expected, opts.AllowServeBinaryMismatch)
	}
	if err := validateSSHHost(opts.Host); err != nil {
		return nil, err
	}
	sshBin := opts.SSHBin
	if sshBin == "" {
		sshBin = "ssh"
	}
	remoteBin := opts.RemoteRWDBin
	if remoteBin == "" {
		remoteBin = "rwd"
	}
	if strings.IndexFunc(remoteBin, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(`-._:/\`, r))
	}) >= 0 || strings.HasPrefix(remoteBin, "-") {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
			"remote rwd executable must be a shell-safe command or path",
			"Use rwd on the remote PATH or a path without spaces and shell metacharacters.", nil)
	}

	cacheFile := bootstrapCachePath(opts)
	if opts.AutoBootstrap {
		if cached, ok := readBootstrapCache(cacheFile); ok {
			if cached.matchesLocalBinary(opts) {
				cachedBin := bootstrapShellPath(cached.remotePath())
				args := buildSSHConnectArgs(opts.SSHArgs, opts.Host, cachedBin, opts.StateDir)
				sess, err := dialCommand(ctx, sshBin, args, opts.HandshakeTimeout)
				if err == nil {
					return checkServeBinary(sess, cached.Hash, opts.AllowServeBinaryMismatch)
				}
				if !canBootstrap(err, cachedBin) {
					return nil, connectError(err)
				}
				return dialBootstrapped(ctx, opts, sshBin, cacheFile, err)
			}
			// Start the selected version after shutdown even when rwd on PATH
			// still points at the previous version.
			return dialBootstrapped(ctx, opts, sshBin, cacheFile, nil)
		}
	}

	args := buildSSHConnectArgs(opts.SSHArgs, opts.Host, remoteBin, opts.StateDir)
	sess, err := dialCommand(ctx, sshBin, args, opts.HandshakeTimeout)
	if err == nil {
		expected := ""
		if opts.LocalRWDBinPath != "" || opts.LocalRWDBinDir != "" {
			expected, err = configuredRWDHash(opts, sess.Meta)
			if err != nil {
				_ = sess.Close()
				return nil, err
			}
		} else if opts.AutoBootstrap && (opts.RemoteRWDBin == "" || opts.RemoteRWDBin == "rwd") {
			expected, _ = localRWDBinaryHash(opts, sess.Meta.OS, sess.Meta.Arch)
		}
		if mismatch := serveBinaryMismatch(sess.Meta, expected); opts.AutoBootstrap && mismatch != nil {
			_ = sess.Close()
			return dialBootstrapped(ctx, opts, sshBin, cacheFile, mismatch)
		}
		return checkServeBinary(sess, expected, opts.AllowServeBinaryMismatch)
	}
	if !opts.AutoBootstrap || !canBootstrap(err, remoteBin) {
		return nil, connectError(err)
	}

	return dialBootstrapped(ctx, opts, sshBin, cacheFile, err)
}

func configuredRWDHash(opts DialOptions, meta *protocol.HandshakeMeta) (string, error) {
	if opts.LocalRWDBinPath == "" && opts.LocalRWDBinDir == "" {
		return "", nil
	}
	hash, err := localRWDBinaryHash(opts, meta.OS, meta.Arch)
	if err != nil {
		return "", protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
			fmt.Sprintf("cannot verify the selected local rwd executable: %v", err), "Select a readable rwd executable for this target.", nil)
	}
	return hash, nil
}

func dialBootstrapped(ctx context.Context, opts DialOptions, sshBin, cacheFile string, previousErr error) (*ClientSession, error) {
	installed, berr := bootstrapRemoteRWD(ctx, opts)
	if berr != nil {
		if previousErr == nil {
			return nil, connectError(fmt.Errorf("auto-bootstrap failed: %w", berr))
		}
		return nil, connectError(fmt.Errorf("connect failed (%v); auto-bootstrap also failed: %w", previousErr, berr))
	}
	bootstrappedPath := bootstrapShellPath(installed.remotePath())
	args2 := buildSSHConnectArgs(opts.SSHArgs, opts.Host, bootstrappedPath, opts.StateDir)
	sess, err := dialCommand(ctx, sshBin, args2, opts.HandshakeTimeout)
	if err != nil {
		return nil, connectError(err)
	}
	// The executable is already verified. Cache it even when serve is older,
	// so the same connector starts the selected binary after shutdown.
	writeBootstrapCache(cacheFile, installed)
	return checkServeBinary(sess, installed.Hash, opts.AllowServeBinaryMismatch)
}

func serveBinaryMismatch(meta *protocol.HandshakeMeta, expected string) *protocol.RPCError {
	if expected == "" || strings.EqualFold(meta.RWDHash, expected) {
		return nil
	}
	return protocol.NewError(protocol.ErrVersionMismatch, false, protocol.SideEffectNone,
		"the running rwd serve binary does not match the selected rwd executable",
		"Use rw doctor with the same connection options for details. When ready to restart serve, run rw shutdown and reconnect. In MCP, call remote_hosts with action doctor or shutdown and the target host.",
		map[string]any{"running_rwd_version": meta.RWDVersion, "running_rwd_hash": meta.RWDHash, "expected_rwd_hash": expected})
}

func checkServeBinary(sess *ClientSession, expected string, maintenance bool) (*ClientSession, error) {
	if mismatch := serveBinaryMismatch(sess.Meta, expected); mismatch != nil {
		if !maintenance {
			_ = sess.Close()
			return nil, mismatch
		}
		sess.ServeBinaryMismatch = mismatch
	}
	return sess, nil
}

type commandExitError struct {
	cause    error
	exitCode int
	stderr   string
}

func (e *commandExitError) Error() string {
	return fmt.Sprintf("%v (exit %d): %s", e.cause, e.exitCode, e.stderr)
}

func (e *commandExitError) Unwrap() error { return e.cause }

func canBootstrap(err error, remoteBin string) bool {
	var rpcErr *protocol.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == protocol.ErrVersionMismatch {
		return true
	}
	var exit *commandExitError
	if !errors.As(err, &exit) {
		return false
	}
	switch exit.exitCode {
	case 127, 49, 9009: // POSIX command not found or Windows cmd's 9009 with or without truncation.
		return true
	case 1:
		if strings.Contains(exit.stderr, "CommandNotFoundException") {
			return true
		}
		// cmd /c can exit with 1 rather than ERRORLEVEL 9009. The missing
		// executable is the quoted first field even in localized diagnostics.
		stderr := strings.ToLower(exit.stderr)
		bin := strings.ToLower(strings.Trim(remoteBin, `"'`))
		return strings.HasPrefix(stderr, "'"+bin+"'") ||
			strings.Contains(stderr, "is not recognized as an internal or external command") ||
			(strings.Contains(stderr, "'"+bin+"'") && strings.Contains(stderr, "is not recognized as a name of a cmdlet"))
	}
	return false
}

func connectError(err error) error {
	var re *protocol.RPCError
	if err == nil || errors.As(err, &re) {
		return err
	}
	return protocol.NewError(protocol.ErrConnect, true, protocol.SideEffectNone, err.Error(), "Check SSH connectivity and the remote rwd executable.", nil)
}

func validateSSHHost(host string) error {
	if host == "" || strings.HasPrefix(host, "-") || strings.IndexFunc(host, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "host must be a non-empty SSH destination without whitespace, control characters, or a leading hyphen", "Use an SSH host alias or a user@hostname destination.", nil)
	}
	return nil
}

func bootstrapShellPath(path string) string {
	if strings.HasPrefix(path, ".infini-remote/bin/") {
		// The generated path has no spaces. An explicit relative path runs in both cmd and PowerShell.
		return `.\` + strings.ReplaceAll(path, "/", `\`)
	}
	return path
}

func buildSSHConnectArgs(extra []string, host, remoteBin, stateDir string) []string {
	args := make([]string, 0, len(extra)+8)
	args = append(args, "-T", "-o", "BatchMode=yes")
	args = append(args, extra...)
	args = append(args, "--", host)
	remoteCmd := remoteBin + " connect --stdio"
	if stateDir != "" {
		if strings.IndexFunc(stateDir, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(`-._:/`, r))
		}) < 0 {
			remoteCmd += " --state-dir " + stateDir
		} else {
			// Keep arbitrary path bytes literal across cmd, PowerShell and POSIX shells.
			remoteCmd += " --state-dir-base64 " + base64.RawURLEncoding.EncodeToString([]byte(stateDir))
		}
	}
	args = append(args, remoteCmd)
	return args
}

func dialCommand(ctx context.Context, bin string, args []string, timeout time.Duration) (*ClientSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}
	stopCancellation := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stopCancellation()

	meta, br, err := ReadHandshake(stdout, protocol.DefaultMaxHandshakeNoiseBytes, timeout)
	if err != nil {
		_ = stdin.Close()
		var waitErr error
		if errors.Is(err, io.EOF) {
			// Preserve the final SSH exit status before deciding whether to bootstrap.
			wait := make(chan error, 1)
			go func() { wait <- cmd.Wait() }()
			select {
			case waitErr = <-wait:
			case <-time.After(500 * time.Millisecond):
				_ = cmd.Process.Kill()
				waitErr = <-wait
			}
		} else {
			_ = cmd.Process.Kill()
			waitErr = cmd.Wait()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		stderrMsg := strings.TrimSpace(stderrBuf.String())
		var exit *exec.ExitError
		if errors.Is(err, io.EOF) && errors.As(waitErr, &exit) {
			return nil, &commandExitError{cause: err, exitCode: exit.ExitCode(), stderr: stderrMsg}
		}
		if stderrMsg != "" {
			return nil, fmt.Errorf("%w (stderr: %s)", err, stderrMsg)
		}
		return nil, err
	}

	rwc := &BufferedRWC{
		BR: br,
		W:  stdin,
		Closer: &StdioRWC{
			R: stdout,
			W: stdin,
			CloseFn: func() error {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				return cmd.Wait()
			},
		},
	}

	sess, err := NewClientSession(rwc, meta)
	if err != nil {
		_ = rwc.Close()
		return nil, err
	}
	return sess, nil
}

// BootstrapRemoteRWD detects remote OS/arch, uploads a matching single-file rwd binary via sftp
// to a hash-versioned path, verifies SHA-256 on target, and returns the remote executable path.
func BootstrapRemoteRWD(ctx context.Context, opts DialOptions) (string, error) {
	installed, err := bootstrapRemoteRWD(ctx, opts)
	if err != nil {
		return "", err
	}
	return installed.remotePath(), nil
}

func bootstrapRemoteRWD(ctx context.Context, opts DialOptions) (bootstrapTarget, error) {
	if err := validateSSHHost(opts.Host); err != nil {
		return bootstrapTarget{}, err
	}
	sshBin := opts.SSHBin
	if sshBin == "" {
		sshBin = "ssh"
	}
	sftpBin := opts.SFTPBin
	if sftpBin == "" {
		sftpBin = "sftp"
	}

	// Probe remote platform cleanly across POSIX shells and Windows cmd/powershell.
	remoteOS, remoteArch, err := probeRemotePlatform(ctx, sshBin, opts.SSHArgs, opts.Host)
	if err != nil {
		return bootstrapTarget{}, fmt.Errorf("probe remote platform: %w", err)
	}

	localBin, err := resolveLocalRWDBinary(opts, remoteOS, remoteArch)
	if err != nil {
		return bootstrapTarget{}, err
	}
	binBytes, err := os.ReadFile(localBin)
	if err != nil {
		return bootstrapTarget{}, fmt.Errorf("read local rwd binary %s: %w", localBin, err)
	}
	sum := sha256.Sum256(binBytes)
	fullHash := hex.EncodeToString(sum[:])
	installed := bootstrapTarget{OS: remoteOS, Arch: remoteArch, Hash: fullHash}
	remoteDir, remotePath := installed.remoteDir(), installed.remotePath()

	// Check if already present with matching hash.
	if remoteHashMatches(ctx, sshBin, opts.SSHArgs, opts.Host, remoteOS, remotePath, fullHash) {
		return installed, nil
	}

	// Upload via shell-agnostic sftp batch commands (handles both POSIX and Windows OpenSSH servers).
	if strings.ContainsAny(localBin, "\r\n") {
		return bootstrapTarget{}, fmt.Errorf("local rwd binary path contains a line break")
	}
	var batch strings.Builder
	parts := strings.Split(remoteDir, "/")
	cur := ""
	for _, p := range parts {
		if cur == "" {
			cur = p
		} else {
			cur += "/" + p
		}
		batch.WriteString("-mkdir " + cur + "\n")
	}
	localSFTPPath := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(filepath.ToSlash(localBin))
	batch.WriteString(fmt.Sprintf("put \"%s\" \"%s\"\n", localSFTPPath, remotePath))
	if remoteOS != "windows" {
		batch.WriteString(fmt.Sprintf("chmod 755 \"%s\"\n", remotePath))
	}

	sftpArgs := append([]string{"-b", "-", "-o", "BatchMode=yes"}, sftpSSHArgs(opts.SSHArgs)...)
	sftpArgs = append(sftpArgs, "--", opts.Host)
	sftpCmd := exec.CommandContext(ctx, sftpBin, sftpArgs...)
	sftpCmd.Stdin = strings.NewReader(batch.String())
	if out, err := sftpCmd.CombinedOutput(); err != nil {
		return bootstrapTarget{}, fmt.Errorf("sftp upload failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	if !remoteHashMatches(ctx, sshBin, opts.SSHArgs, opts.Host, remoteOS, remotePath, fullHash) {
		return bootstrapTarget{}, fmt.Errorf("uploaded rwd binary failed remote SHA-256 verification (%s)", fullHash)
	}
	return installed, nil
}

func sftpSSHArgs(sshArgs []string) []string {
	args := make([]string, 0, len(sshArgs))
	for i := 0; i < len(sshArgs); i++ {
		arg := sshArgs[i]
		if len(arg) < 2 || arg[0] != '-' || !strings.ContainsRune("BbcDEeFIiJLlmOoQRSWwPp", rune(arg[1])) {
			args = append(args, arg)
			continue
		}
		value := arg[2:]
		if value == "" && i+1 < len(sshArgs) {
			i++
			value = sshArgs[i]
		}
		switch arg[1] {
		case 'p':
			args = append(args, "-P", value)
		case 'l':
			args = append(args, "-o", "User="+value)
		case 'b':
			args = append(args, "-o", "BindAddress="+value)
		case 'B':
			args = append(args, "-o", "BindInterface="+value)
		case 'S':
			args = append(args, "-o", "ControlPath="+value)
		default:
			args = append(args, arg[:2], value)
		}
	}
	return args
}

func probeRemotePlatform(ctx context.Context, sshBin string, extra []string, host string) (string, string, error) {
	// First try POSIX uname.
	args := append([]string{"-T", "-o", "BatchMode=yes"}, extra...)
	args = append(args, "--", host, "uname -s -m")
	if out, err := exec.CommandContext(ctx, sshBin, args...).Output(); err == nil {
		parts := strings.Fields(strings.ToLower(strings.TrimSpace(string(out))))
		if len(parts) >= 2 {
			osName := parts[0]
			if strings.Contains(osName, "linux") {
				return "linux", normalizeArch(parts[1]), nil
			}
			if strings.Contains(osName, "darwin") {
				return "darwin", normalizeArch(parts[1]), nil
			}
		}
	}
	// Fallback: Windows probe (works under cmd.exe and PowerShell).
	argsWin := append([]string{"-T", "-o", "BatchMode=yes"}, extra...)
	argsWin = append(argsWin, "--", host, "cmd /c echo %OS% %PROCESSOR_ARCHITECTURE%")
	out, err := exec.CommandContext(ctx, sshBin, argsWin...).Output()
	if err != nil {
		return "", "", err
	}
	text := strings.ToLower(strings.TrimSpace(string(out)))
	if strings.Contains(text, "windows") {
		arch := "amd64"
		if strings.Contains(text, "arm64") {
			arch = "arm64"
		}
		return "windows", arch, nil
	}
	return "", "", fmt.Errorf("unrecognized remote platform probe output: %q", text)
}

func normalizeArch(a string) string {
	switch a {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return a
	}
}

func resolveLocalRWDBinary(opts DialOptions, targetOS, targetArch string) (string, error) {
	if opts.LocalRWDBinPath != "" {
		return opts.LocalRWDBinPath, nil
	}
	ext := ""
	if targetOS == "windows" {
		ext = ".exe"
	}
	name := fmt.Sprintf("rwd-%s-%s%s", targetOS, targetArch, ext)
	var candidates []string
	if opts.LocalRWDBinDir != "" {
		candidates = append(candidates, filepath.Join(opts.LocalRWDBinDir, name))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "share", "infini-remote", "bin", name))
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), name))
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("no prebuilt local %s binary found (checked %v)", name, candidates)
}

func remoteHashMatches(ctx context.Context, sshBin string, extra []string, host, remoteOS, remotePath, wantHash string) bool {
	var checkCmd string
	if remoteOS == "windows" {
		winPath := strings.ReplaceAll(remotePath, "/", `\`)
		checkCmd = fmt.Sprintf(`certutil -hashfile "%s" SHA256`, winPath)
	} else {
		checkCmd = fmt.Sprintf(`(sha256sum "%s" 2>/dev/null || shasum -a 256 "%s")`, remotePath, remotePath)
	}
	args := append([]string{"-T", "-o", "BatchMode=yes"}, extra...)
	args = append(args, "--", host, checkCmd)
	out, err := exec.CommandContext(ctx, sshBin, args...).Output()
	if err != nil {
		return false
	}
	normalized := strings.ToLower(strings.ReplaceAll(string(out), " ", ""))
	return strings.Contains(normalized, strings.ToLower(wantHash))
}
