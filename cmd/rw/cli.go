package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

func invalidParamsError(msg, hint string) error {
	return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, msg, hint, nil)
}

func isHelpArg(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "-help"
}

func helpUsage(usage string) error {
	fmt.Fprintln(os.Stderr, usage)
	return flag.ErrHelp
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	var out bytes.Buffer
	fs.SetOutput(&out)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = os.Stderr.Write(out.Bytes())
			return flag.ErrHelp
		}
		return invalidParamsError(err.Error(), "")
	}
	return nil
}

func parseFlagsNoExtraArgs(fs *flag.FlagSet, args []string) error {
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return invalidParamsError("unexpected arguments: "+strings.Join(fs.Args(), " "), "")
	}
	return nil
}

func connectHost(ctx context.Context, cfg globalConfig, host string) (*transport.ClientSession, error) {
	return transport.Dial(ctx, cfg.dialOptions(host))
}

func cmdHosts(cfg globalConfig) error {
	hosts, err := transport.ParseSSHConfigHosts()
	if err != nil {
		return err
	}
	var lines []string
	for _, h := range hosts {
		info := h.Alias
		if h.HostName != "" {
			info += " -> " + h.HostName
		}
		if h.User != "" {
			info += " user=" + h.User
		}
		if h.Port != "" {
			info += " port=" + h.Port
		}
		if h.ProxyJump != "" {
			info += " jump=" + h.ProxyJump
		}
		lines = append(lines, info)
	}
	if len(lines) == 0 {
		lines = append(lines, "(no hosts found in ~/.ssh/config)")
	}
	return outputData(cfg, map[string]any{"hosts": hosts}, strings.Join(lines, "\n"))
}

func cmdDoctor(cfg globalConfig, args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		return helpUsage("usage: rw doctor <host>")
	}
	if len(args) != 1 {
		return invalidParamsError("usage: rw doctor <host>", "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	opts := cfg.dialOptions(args[0])
	opts.AllowServeBinaryMismatch = true
	sess, err := transport.Dial(ctx, opts)
	if err != nil {
		return err
	}
	defer sess.Close()

	rep, err := readDoctorReport(ctx, sess)
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "host=%s rwd=%s (%s/%s) mode=%s user=%s", args[0], rep.Info.RWDVersion, rep.Info.OS, rep.Info.Arch, rep.Info.RunMode, rep.Info.User)
	for _, c := range rep.Checks {
		fmt.Fprintf(&b, "\n[%s] %s: %s", c.Status, c.Name, c.Message)
	}
	return outputData(cfg, rep, b.String())
}

func readDoctorReport(ctx context.Context, sess *transport.ClientSession) (*protocol.DoctorReport, error) {
	var rep protocol.DoctorReport
	if err := sess.Call(ctx, "system.doctor", nil, &rep); err != nil {
		return nil, err
	}
	if mismatch := sess.ServeBinaryMismatch; mismatch != nil {
		rep.Checks = append(rep.Checks, protocol.DoctorCheck{
			Name: "serve_binary", Status: "WARN",
			Message: fmt.Sprintf("%s (running %s, expected %s). %s", mismatch.Message,
				sess.Meta.RWDHash, mismatch.Details["expected_rwd_hash"], mismatch.RecoveryHint),
		})
	}
	return &rep, nil
}

func cmdShutdown(cfg globalConfig, args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		return helpUsage("usage: rw shutdown <host>")
	}
	if len(args) != 1 {
		return invalidParamsError("usage: rw shutdown <host>", "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opts := cfg.dialOptions(args[0])
	opts.AllowServeBinaryMismatch = true
	sess, err := transport.Dial(ctx, opts)
	if err != nil {
		return err
	}
	defer sess.Close()
	var out map[string]any
	if err := sess.Call(ctx, "system.shutdown", nil, &out); err != nil {
		return err
	}
	if out == nil {
		out = make(map[string]any)
	}
	if waitForShutdown(ctx, sess) {
		out["stopped"] = true
		return outputData(cfg, out, "[OK] stopped "+args[0])
	}
	return outputData(cfg, out, "[OK] shutdown requested for "+args[0])
}

func waitForShutdown(ctx context.Context, sess *transport.ClientSession) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	select {
	case <-sess.Done():
		return true
	case <-ctx.Done():
		return false
	}
}

func cmdWorkspace(cfg globalConfig, args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		if len(args) > 0 && isHelpArg(args[0]) {
			return helpUsage("usage: rw workspace <add|list|remove|reload-env> <host> ...")
		}
		return invalidParamsError("usage: rw workspace <add|list|remove|reload-env> <host> ...", "")
	}
	action := args[0]
	if len(args) == 2 && isHelpArg(args[1]) {
		return helpUsage("usage: rw workspace <add|list|remove|reload-env> <host> ...")
	}
	if len(args) < 2 {
		return invalidParamsError("usage: rw workspace <add|list|remove|reload-env> <host> ...", "")
	}
	host := args[1]
	rest := args[2:]

	switch action {
	case "add":
		fs := flag.NewFlagSet("workspace add", flag.ContinueOnError)
		setupScript := fs.String("setup-script", "", "one-time environment setup script (vcvars/conda/venv)")
		shell := fs.String("shell", "", "shell for setup script")
		if err := parseFlags(fs, rest); err != nil {
			return err
		}
		pos := fs.Args()
		if len(pos) != 2 {
			return invalidParamsError("usage: rw workspace add <host> [--setup-script ...] <name> <root_path>", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		p := protocol.WorkspaceRegisterParams{Name: pos[0], RootPath: pos[1]}
		if *setupScript != "" {
			p.EnvConfig = &protocol.WorkspaceEnvConfig{SetupScript: *setupScript, Shell: *shell}
		}
		var out protocol.WorkspaceInfo
		if err := sess.Call(ctx, "workspace.register", p, &out); err != nil {
			return err
		}
		return outputData(cfg, out, fmt.Sprintf("[OK] workspace %s -> %s (env=%d)", out.Name, out.RootPath, out.EnvCount))
	case "list":
		fs := flag.NewFlagSet("workspace list", flag.ContinueOnError)
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.WorkspaceListResult
		if err := sess.Call(ctx, "workspace.list", nil, &out); err != nil {
			return err
		}
		var lines []string
		for _, w := range out.Workspaces {
			lines = append(lines, fmt.Sprintf("%s\t%s\tenv=%d", w.Name, w.RootPath, w.EnvCount))
		}
		return outputData(cfg, out, strings.Join(lines, "\n"))
	case "remove":
		if len(rest) > 0 && isHelpArg(rest[0]) {
			return helpUsage("usage: rw workspace remove <host> <name>")
		}
		if len(rest) < 1 {
			return invalidParamsError("usage: rw workspace remove <host> <name>", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out map[string]any
		if err := sess.Call(ctx, "workspace.remove", protocol.WorkspaceRemoveParams{Name: rest[0]}, &out); err != nil {
			return err
		}
		return outputData(cfg, out, "[OK] removed workspace "+rest[0])
	case "reload-env":
		if len(rest) > 0 && isHelpArg(rest[0]) {
			return helpUsage("usage: rw workspace reload-env <host> <name>")
		}
		if len(rest) < 1 {
			return invalidParamsError("usage: rw workspace reload-env <host> <name>", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.WorkspaceInfo
		if err := sess.Call(ctx, "workspace.env_reload", protocol.WorkspaceEnvReloadParams{Name: rest[0]}, &out); err != nil {
			return err
		}
		return outputData(cfg, out, fmt.Sprintf("[OK] reloaded env for %s (env=%d)", out.Name, out.EnvCount))
	default:
		return invalidParamsError(fmt.Sprintf("unknown workspace action: %s", action), "")
	}
}

func cmdRead(cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	offset := fs.Int("offset", 1, "start line (1-based)")
	limit := fs.Int("limit", 200, "max lines")
	maxBytes := fs.Int("max-bytes", 65536, "max bytes")
	encoding := fs.String("encoding", "", "text encoding override, e.g. iso-8859-1")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 3 {
		return invalidParamsError("usage: rw read [--offset N --limit N] <host> <workspace> <path>", "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess, err := connectHost(ctx, cfg, pos[0])
	if err != nil {
		return err
	}
	defer sess.Close()

	var out protocol.FSReadResult
	err = sess.Call(ctx, "fs.read", protocol.FSReadParams{
		Workspace: pos[1],
		Path:      pos[2],
		Offset:    *offset,
		Limit:     *limit,
		MaxBytes:  *maxBytes,
		Encoding:  *encoding,
	}, &out)
	if err != nil {
		return err
	}
	compact := fmt.Sprintf("# %s (lines %d-%d/%d sha256=%s enc=%s eol=%s truncated=%v)\n%s",
		out.Path, out.StartLine, out.EndLine, out.TotalLines, out.SHA256[:min(12, len(out.SHA256))], out.Encoding, out.EOL, out.Truncated, out.Content)
	return outputData(cfg, out, compact)
}

func cmdEdit(cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("edit", flag.ContinueOnError)
	expectedHash := fs.String("hash", "", "expected file sha256")
	oldText := fs.String("old", "", "exact text to match")
	newText := fs.String("new", "", "replacement text")
	replaceAll := fs.Bool("replace-all", false, "replace all occurrences")
	encoding := fs.String("encoding", "", "text encoding override, e.g. iso-8859-1")
	reqID := fs.String("request-id", "", "idempotency request_id")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 3 {
		return invalidParamsError("usage: rw edit --hash <sha256> --old <text> --new <text> <host> <workspace> <path>", "")
	}
	if *reqID == "" {
		*reqID = "req-" + uuid.NewString()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess, err := connectHost(ctx, cfg, pos[0])
	if err != nil {
		return err
	}
	defer sess.Close()

	var out protocol.FSEditResult
	err = sess.Call(ctx, "fs.edit", protocol.FSEditParams{
		RequestID:    *reqID,
		Workspace:    pos[1],
		Path:         pos[2],
		ExpectedHash: *expectedHash,
		Encoding:     *encoding,
		OldText:      *oldText,
		NewText:      *newText,
		ReplaceAll:   *replaceAll,
	}, &out)
	if err != nil {
		return err
	}
	return outputData(cfg, out, fmt.Sprintf("[OK] edited %s replacements=%d sha256=%s", out.Path, out.Replacements, out.NewSHA256))
}

func cmdWrite(cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("write", flag.ContinueOnError)
	content := fs.String("content", "", "content to write")
	fromFile := fs.String("from-file", "", "read content from local file")
	expectedHash := fs.String("hash", "", "expected existing sha256")
	expectAbsent := fs.Bool("expect-absent", false, "fail if file already exists")
	createParents := fs.Bool("create-parents", false, "create parent directories")
	reqID := fs.String("request-id", "", "idempotency request_id")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 3 {
		return invalidParamsError("usage: rw write [--content ... | --from-file ...] <host> <workspace> <path>", "")
	}
	body := *content
	if *fromFile != "" {
		b, err := os.ReadFile(*fromFile)
		if err != nil {
			return err
		}
		body = string(b)
	}
	if *reqID == "" {
		*reqID = "req-" + uuid.NewString()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess, err := connectHost(ctx, cfg, pos[0])
	if err != nil {
		return err
	}
	defer sess.Close()

	var out protocol.FSWriteResult
	err = sess.Call(ctx, "fs.write", protocol.FSWriteParams{
		RequestID:     *reqID,
		Workspace:     pos[1],
		Path:          pos[2],
		Content:       body,
		ExpectedHash:  *expectedHash,
		ExpectAbsent:  *expectAbsent,
		CreateParents: *createParents,
	}, &out)
	if err != nil {
		return err
	}
	return outputData(cfg, out, fmt.Sprintf("[OK] wrote %s bytes=%d created=%v sha256=%s", out.Path, out.Size, out.Created, out.NewSHA256))
}

func cmdSearch(cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	subPath := fs.String("path", "", "subpath inside workspace")
	regex := fs.Bool("regex", false, "treat query as regex")
	caseSensitive := fs.Bool("case-sensitive", false, "case sensitive search")
	maxMatches := fs.Int("max-matches", 100, "max matches")
	maxLineBytes := fs.Int("max-line-bytes", 300, "max bytes per match line")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 3 {
		return invalidParamsError("usage: rw search [flags] <host> <workspace> <query>", "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := connectHost(ctx, cfg, pos[0])
	if err != nil {
		return err
	}
	defer sess.Close()

	var out protocol.FSSearchResult
	err = sess.Call(ctx, "fs.search", protocol.FSSearchParams{
		Workspace:     pos[1],
		Path:          *subPath,
		Query:         pos[2],
		Regex:         *regex,
		CaseSensitive: *caseSensitive,
		MaxMatches:    *maxMatches,
		MaxLineBytes:  *maxLineBytes,
	}, &out)
	if err != nil {
		return err
	}
	var lines []string
	for _, m := range out.Matches {
		suffix := ""
		if m.Truncated {
			suffix = " [truncated]"
		}
		lines = append(lines, fmt.Sprintf("%s:%d:%d: %s%s", m.Path, m.Line, m.Column, m.Text, suffix))
	}
	return outputData(cfg, out, strings.Join(lines, "\n"))
}

func cmdGlob(cfg globalConfig, args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		return helpUsage("usage: rw glob <host> <workspace> <pattern>")
	}
	if len(args) < 3 {
		return invalidParamsError("usage: rw glob <host> <workspace> <pattern>", "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess, err := connectHost(ctx, cfg, args[0])
	if err != nil {
		return err
	}
	defer sess.Close()

	var out protocol.FSGlobResult
	if err := sess.Call(ctx, "fs.glob", protocol.FSGlobParams{Workspace: args[1], Pattern: args[2]}, &out); err != nil {
		return err
	}
	return outputData(cfg, out, strings.Join(out.Paths, "\n"))
}

func cmdRun(cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	ws := fs.String("workspace", "", "workspace name")
	cwd := fs.String("cwd", "", "relative or absolute cwd")
	var env map[string]string
	fs.Func("env", "override a job environment variable (NAME=VALUE, repeatable)", func(value string) error {
		name, setting, ok := strings.Cut(value, "=")
		if !ok || name == "" || strings.ContainsRune(value, 0) {
			return fmt.Errorf("expected NAME=VALUE")
		}
		if env == nil {
			env = make(map[string]string)
		}
		env[name] = setting
		return nil
	})
	usePTY := fs.Bool("pty", false, "allocate PTY")
	waitMs := fs.Int64("wait-ms", 15000, "wait_timeout_ms (0 for immediate async return)")
	execTimeoutMs := fs.Int64("exec-timeout-ms", 0, "execution_timeout_ms")
	reqID := fs.String("request-id", "", "idempotency request_id")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 2 {
		return invalidParamsError("usage: rw run [flags] <host> <command...>", "")
	}
	host := pos[0]
	cmdStr := strings.Join(pos[1:], " ")
	if *reqID == "" {
		*reqID = "req-" + uuid.NewString()
	}

	timeout := 30 * time.Second
	if *waitMs > 0 {
		timeout = time.Duration(*waitMs)*time.Millisecond + 10*time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	sess, err := connectHost(ctx, cfg, host)
	if err != nil {
		return err
	}
	defer sess.Close()

	var out protocol.JobStartResult
	err = sess.Call(ctx, "job.start", protocol.JobStartParams{
		RequestID:          *reqID,
		Workspace:          *ws,
		Command:            cmdStr,
		Cwd:                *cwd,
		Env:                env,
		PTY:                *usePTY,
		WaitTimeoutMs:      *waitMs,
		ExecutionTimeoutMs: *execTimeoutMs,
	}, &out)
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "job=%s state=%s", out.Job.JobID, out.Job.State)
	if out.Job.ExitCode != nil {
		fmt.Fprintf(&b, " exit=%d", *out.Job.ExitCode)
	}
	if out.StdoutTail != "" {
		fmt.Fprintf(&b, "\n--- stdout ---\n%s", out.StdoutTail)
	}
	if out.StderrTail != "" {
		fmt.Fprintf(&b, "\n--- stderr ---\n%s", out.StderrTail)
	}
	if out.PTYTail != "" {
		fmt.Fprintf(&b, "\n--- pty ---\n%s", out.PTYTail)
	}
	return outputData(cfg, out, b.String())
}

func cmdJob(cfg globalConfig, args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		if len(args) > 0 && isHelpArg(args[0]) {
			return helpUsage("usage: rw job <inspect|list|wait|logs|cancel|input> <host> [args...]")
		}
		return invalidParamsError("usage: rw job <inspect|list|wait|logs|cancel|input> <host> [args...]", "")
	}
	action := args[0]
	if len(args) == 2 && isHelpArg(args[1]) {
		return helpUsage("usage: rw job <inspect|list|wait|logs|cancel|input> <host> [args...]")
	}
	if len(args) < 2 {
		return invalidParamsError("usage: rw job <inspect|list|wait|logs|cancel|input> <host> [args...]", "")
	}
	host := args[1]
	rest := args[2:]

	switch action {
	case "inspect":
		if len(rest) > 0 && isHelpArg(rest[0]) {
			return helpUsage("usage: rw job inspect <host> <job_id>")
		}
		if len(rest) < 1 {
			return invalidParamsError("usage: rw job inspect <host> <job_id>", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.JobInfo
		if err := sess.Call(ctx, "job.inspect", protocol.JobInspectParams{JobID: rest[0]}, &out); err != nil {
			return err
		}
		return outputData(cfg, out, fmt.Sprintf("job=%s state=%s pid=%d stdout=%dB stderr=%dB", out.JobID, out.State, out.PID, out.StdoutSize, out.StderrSize))
	case "list":
		fs := flag.NewFlagSet("job list", flag.ContinueOnError)
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.JobListResult
		if err := sess.Call(ctx, "job.list", protocol.JobListParams{Limit: 30}, &out); err != nil {
			return err
		}
		var lines []string
		for _, j := range out.Jobs {
			lines = append(lines, fmt.Sprintf("%s\t%s\t%s", j.JobID, j.State, j.Command))
		}
		return outputData(cfg, out, strings.Join(lines, "\n"))
	case "wait":
		fs := flag.NewFlagSet("job wait", flag.ContinueOnError)
		waitMs := fs.Int64("wait-ms", 30000, "wait timeout ms")
		if err := parseFlags(fs, rest); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return invalidParamsError("usage: rw job wait <host> [--wait-ms N] <job_id>", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.JobStartResult
		if err := sess.Call(ctx, "job.wait", protocol.JobWaitParams{JobID: fs.Arg(0), WaitTimeoutMs: *waitMs}, &out); err != nil {
			return err
		}
		return outputData(cfg, out, fmt.Sprintf("job=%s state=%s", out.Job.JobID, out.Job.State))
	case "logs":
		fs := flag.NewFlagSet("job logs", flag.ContinueOnError)
		stream := fs.String("stream", "", "stdout|stderr|pty")
		cursor := fs.Int64("cursor", 0, "byte offset cursor")
		maxBytes := fs.Int("max-bytes", 65536, "max bytes")
		if err := parseFlags(fs, rest); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return invalidParamsError("usage: rw job logs <host> [--stream stdout --cursor 0] <job_id>", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.JobLogsResult
		if err := sess.Call(ctx, "job.logs", protocol.JobLogsParams{
			JobID: fs.Arg(0), Stream: *stream, Cursor: *cursor, MaxBytes: *maxBytes,
		}, &out); err != nil {
			return err
		}
		return outputData(cfg, out, fmt.Sprintf("# %s %s cursor=%d->%d eof=%v state=%s\n%s", out.JobID, out.Stream, out.Cursor, out.NextCursor, out.EOF, out.JobState, out.Data))
	case "cancel":
		if len(rest) > 0 && isHelpArg(rest[0]) {
			return helpUsage("usage: rw job cancel <host> <job_id>")
		}
		if len(rest) < 1 {
			return invalidParamsError("usage: rw job cancel <host> <job_id>", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.JobInfo
		if err := sess.Call(ctx, "job.cancel", protocol.JobCancelParams{JobID: rest[0]}, &out); err != nil {
			return err
		}
		return outputData(cfg, out, fmt.Sprintf("[OK] cancelled %s state=%s", out.JobID, out.State))
	case "input":
		if len(rest) > 0 && isHelpArg(rest[0]) {
			return helpUsage("usage: rw job input <host> <job_id> <text>")
		}
		if len(rest) < 2 {
			return invalidParamsError("usage: rw job input <host> <job_id> <text>", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out map[string]any
		if err := sess.Call(ctx, "job.input", protocol.JobInputParams{JobID: rest[0], Data: rest[1]}, &out); err != nil {
			return err
		}
		return outputData(cfg, out, "[OK] sent input")
	default:
		return invalidParamsError(fmt.Sprintf("unknown job action: %s", action), "")
	}
}

func cmdUpload(cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("upload", flag.ContinueOnError)
	resume := fs.Bool("resume", false, "resume partial upload")
	createParents := fs.Bool("create-parents", true, "create parent dirs")
	reqID := fs.String("request-id", "", "request_id for resumable staging")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 4 {
		return invalidParamsError("usage: rw upload [flags] <host> <workspace> <remote_path> <local_path>", "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sess, err := connectHost(ctx, cfg, pos[0])
	if err != nil {
		return err
	}
	defer sess.Close()
	ack, err := transport.UploadFile(ctx, sess, pos[1], pos[2], pos[3], *reqID, *resume, *createParents)
	if err != nil {
		return err
	}
	return outputData(cfg, ack, fmt.Sprintf("[OK] uploaded %s -> %s:%s (%dB sha256=%s)", pos[3], pos[0], pos[2], ack.Size, ack.SHA256))
}

func cmdDownload(cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("download", flag.ContinueOnError)
	resume := fs.Bool("resume", false, "resume partial download")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 4 {
		return invalidParamsError("usage: rw download [--resume] <host> <workspace> <remote_path> <local_path>", "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sess, err := connectHost(ctx, cfg, pos[0])
	if err != nil {
		return err
	}
	defer sess.Close()
	res, err := transport.DownloadFile(ctx, sess, pos[1], pos[2], pos[3], *resume)
	if err != nil {
		return err
	}
	return outputData(cfg, res, fmt.Sprintf("[OK] downloaded %s:%s -> %s (%dB sha256=%s)", pos[0], pos[2], pos[3], res.Size, res.SHA256))
}

func cmdArtifact(cfg globalConfig, args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		if len(args) > 0 && isHelpArg(args[0]) {
			return helpUsage("usage: rw artifact <register|list|get> <host> ...")
		}
		return invalidParamsError("usage: rw artifact <register|list|get> <host> ...", "")
	}
	if len(args) == 2 && isHelpArg(args[1]) {
		return helpUsage("usage: rw artifact <register|list|get> <host> ...")
	}
	if len(args) < 2 {
		return invalidParamsError("usage: rw artifact <register|list|get> <host> ...", "")
	}
	action, host, rest := args[0], args[1], args[2:]

	switch action {
	case "register":
		if len(rest) > 0 && isHelpArg(rest[0]) {
			return helpUsage("usage: rw artifact register <host> <workspace> <rel_path> [job_id]")
		}
		if len(rest) < 2 {
			return invalidParamsError("usage: rw artifact register <host> <workspace> <rel_path> [job_id]", "")
		}
		jobID := ""
		if len(rest) >= 3 {
			jobID = rest[2]
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.ArtifactInfo
		if err := sess.Call(ctx, "artifact.register", protocol.ArtifactRegisterParams{Workspace: rest[0], Path: rest[1], JobID: jobID}, &out); err != nil {
			return err
		}
		return outputData(cfg, out, fmt.Sprintf("[OK] artifact=%s size=%d sha256=%s", out.ArtifactID, out.Size, out.SHA256))
	case "list":
		fs := flag.NewFlagSet("artifact list", flag.ContinueOnError)
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.ArtifactListResult
		if err := sess.Call(ctx, "artifact.list", protocol.ArtifactListParams{}, &out); err != nil {
			return err
		}
		var lines []string
		for _, a := range out.Artifacts {
			lines = append(lines, fmt.Sprintf("%s\t%s\t%dB\t%s", a.ArtifactID, a.Path, a.Size, a.SHA256[:min(12, len(a.SHA256))]))
		}
		return outputData(cfg, out, strings.Join(lines, "\n"))
	case "get":
		if len(rest) > 0 && isHelpArg(rest[0]) {
			return helpUsage("usage: rw artifact get <host> <artifact_id> <local_path>")
		}
		if len(rest) < 2 {
			return invalidParamsError("usage: rw artifact get <host> <artifact_id> <local_path>", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		res, err := transport.DownloadArtifact(ctx, sess, rest[0], rest[1], true)
		if err != nil {
			return err
		}
		return outputData(cfg, res, fmt.Sprintf("[OK] verified artifact %s -> %s (%dB sha256=%s)", rest[0], rest[1], res.Size, res.SHA256))
	default:
		return invalidParamsError(fmt.Sprintf("unknown artifact action: %s", action), "")
	}
}

func cmdForward(cfg globalConfig, args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		return helpUsage("usage: rw forward <host> <local_addr> <remote_addr>")
	}
	if len(args) < 3 {
		return invalidParamsError("usage: rw forward <host> <local_addr> <remote_addr>", "")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	sess, err := connectHost(ctx, cfg, args[0])
	if err != nil {
		return err
	}
	defer sess.Close()
	pf, err := transport.StartPortForward(ctx, sess, args[1], args[2])
	if err != nil {
		return err
	}
	defer pf.Close()
	fmt.Printf("[OK] forwarding %s -> %s (%s); press Ctrl+C to stop\n", pf.ListenAddr, args[0], pf.RemoteAddr)
	<-pf.Done()
	return nil
}

func parseGUIObserveFlags(args []string) (protocol.GUIObserveParams, string, error) {
	fs := flag.NewFlagSet("gui observe", flag.ContinueOnError)
	var p protocol.GUIObserveParams
	fs.StringVar(&p.Desktop, "desktop", "", "Windows only: background or child")
	fs.StringVar(&p.WindowTitle, "window", "", "window title substring")
	fs.BoolVar(&p.IncludeControls, "controls", true, "include interactive controls")
	fs.BoolVar(&p.ControlsOnly, "controls-only", false, "macOS: inspect a single window using Accessibility without screenshots")
	outFile := fs.String("out", "", "save screenshot to local file")
	fs.StringVar(&p.UsageID, "usage-id", "", "continue a specific desktop use")
	fs.StringVar(&p.Format, "format", "", "screenshot format (png or jpeg)")
	fs.IntVar(&p.MaxWidth, "max-width", 0, "maximum image width in pixels (0 uses the worker default)")
	fs.Func("quality", "JPEG quality from 1 to 100 (default 75, implies jpeg)", func(value string) error {
		q, err := strconv.Atoi(value)
		if err != nil || q < 1 || q > 100 {
			return fmt.Errorf("quality must be an integer between 1 and 100")
		}
		p.Quality = q
		return nil
	})
	if err := parseFlagsNoExtraArgs(fs, args); err != nil {
		return p, "", err
	}
	if p.ControlsOnly {
		if !p.IncludeControls || *outFile != "" {
			return p, "", invalidParamsError("--controls-only cannot be combined with --controls=false or --out", "")
		}
		return p, "", p.ValidateControlsOnly()
	}
	if p.MaxWidth < 0 {
		return p, "", invalidParamsError("max-width cannot be negative", "")
	}
	switch strings.ToLower(p.Format) {
	case "":
		if p.Quality != 0 {
			p.Format = "jpeg"
		}
	case "jpg", "jpeg":
		p.Format = "jpeg"
		if p.Quality == 0 {
			p.Quality = 75
		}
	case "png":
		p.Format = "png"
		if p.Quality != 0 {
			return p, "", invalidParamsError("quality applies only to JPEG", "Use --format jpeg or omit --quality.")
		}
	default:
		return p, "", invalidParamsError("format must be png or jpeg", "")
	}
	return p, *outFile, nil
}

func parseGUIBatchFlags(args []string) (protocol.GUIBatchParams, error) {
	var p protocol.GUIBatchParams
	fs := flag.NewFlagSet("gui batch", flag.ContinueOnError)
	fs.StringVar(&p.SnapshotID, "snapshot", "", "snapshot_id shared by every step")
	fs.StringVar(&p.SessionEpoch, "epoch", "", "session_epoch")
	fs.StringVar(&p.RequestID, "request-id", "", "one idempotency key for the whole batch")
	fs.Int64Var(&p.TimeoutMs, "timeout-ms", protocol.DefaultGUIBatchTimeoutMs, "batch deadline in ms (up to 30000)")
	fs.BoolVar(&p.ObserveAfter, "observe-after", false, "observe once after the last step")
	actions := fs.String("actions", "", "JSON array of actions, or - to read JSON from stdin")
	if err := parseFlagsNoExtraArgs(fs, args); err != nil {
		return p, err
	}
	if p.RequestID == "" {
		p.RequestID = "req-" + uuid.NewString()
	}
	raw := []byte(*actions)
	if *actions == "-" {
		const limit = 2 << 20
		data, err := io.ReadAll(io.LimitReader(os.Stdin, limit+1))
		if err != nil {
			return p, err
		}
		if len(data) > limit {
			return p, invalidParamsError("actions exceeds 2 MiB", "")
		}
		raw = data
	}
	if err := decodeGUIActions(raw, &p.Actions); err != nil {
		return p, err
	}
	return p, p.Validate()
}

func decodeGUIActions(raw []byte, actions *[]protocol.GUIActParams) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(actions); err != nil {
		return invalidParamsError("invalid GUI actions: "+err.Error(), "Pass a JSON array of actions.")
	}
	if dec.Decode(new(any)) != io.EOF {
		return invalidParamsError("unexpected data after the actions array", "")
	}
	return nil
}

func guiActDisplay(out protocol.GUIActResult, observeAfter bool) string {
	display := fmt.Sprintf("delivered=%v mechanism=%s real_input=%v", out.Delivered, out.Mechanism, out.UsedRealInput)
	if out.TextRunesInjected != nil {
		display += fmt.Sprintf(" text_runes_injected=%d", *out.TextRunesInjected)
	}
	if out.TextRunesConfirmed != nil {
		display += fmt.Sprintf(" text_runes_confirmed=%d", *out.TextRunesConfirmed)
	}
	if out.TextVerification != "" {
		display += fmt.Sprintf(" text_verification=%s", out.TextVerification)
	}
	if out.FocusRestoreFailed {
		display += " focus_restore_failed=true"
	}
	if out.HumanYielded {
		display += " human_yielded=true"
	}
	if obs := out.ObservedAfter; obs != nil {
		display += fmt.Sprintf(" snapshot=%s epoch=%s usage=%s", obs.SnapshotID, obs.SessionEpoch, obs.UsageID)
	} else if observeAfter && out.Warning == "" {
		display += "\n[WARN] No follow-up snapshot was returned."
	}
	if out.Warning != "" {
		display += "\n[WARN] " + out.Warning
	}
	return display
}

func cmdGUI(cfg globalConfig, args []string) error {
	const guiUsage = "usage: rw gui <status|begin|end|observe|act|batch|wait|lease-acquire|lease-release|browser> <host> ..."
	if len(args) == 0 {
		return invalidParamsError("missing GUI action or host", guiUsage)
	}
	if isHelpArg(args[0]) {
		return helpUsage(guiUsage)
	}
	if len(args) == 2 && isHelpArg(args[1]) {
		// Allow `rw gui observe --help` to display subcommand flag help without dialing.
		args = []string{args[0], "", args[1]}
	} else if len(args) < 2 {
		return invalidParamsError("missing GUI action or host", guiUsage)
	}
	action, host, rest := args[0], args[1], args[2:]

	switch action {
	case "browser":
		fs := flag.NewFlagSet("gui browser", flag.ContinueOnError)
		var p protocol.BrowserParams
		fs.StringVar(&p.Action, "action", "status", "status, open, read, click, fill, close")
		fs.StringVar(&p.URL, "url", "", "approved HTTP or HTTPS URL")
		fs.StringVar(&p.PageID, "page-id", "", "page_id returned by open")
		fs.StringVar(&p.Ref, "ref", "", "control reference from read")
		fs.StringVar(&p.Text, "text", "", "non-sensitive text to fill")
		fs.BoolVar(&p.AllowRealInput, "allow-real-input", false, "allow navigation on the Windows main desktop when falling back to screen control")
		outFile := fs.String("out", "", "save the screenshot when open falls back to screen control")
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		if p.Action != "open" && (*outFile != "" || p.AllowRealInput) {
			return invalidParamsError("--out and --allow-real-input require --action open", "")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out json.RawMessage
		if err := sess.Call(ctx, "gui.browser", p, &out); err != nil {
			return err
		}
		if *outFile != "" {
			var screen protocol.BrowserScreenResult
			if json.Unmarshal(out, &screen) == nil && screen.Provider == "screen" && screen.Snapshot != nil {
				data, _, err := transport.DownloadGUIImageContext(ctx, sess, screen.Snapshot.ImageToken)
				if err == nil {
					err = os.WriteFile(*outFile, data, 0600)
				}
				if err != nil {
					// Navigation may have succeeded. Preserve the snapshot ID and
					// usage ID so a local file error never encourages a second open.
					fmt.Fprintln(os.Stderr, "[WARN] could not save screen image:", err)
				}
			}
		}
		return outputData(cfg, out, string(out))
	case "status":
		fs := flag.NewFlagSet("gui status", flag.ContinueOnError)
		desktop := fs.String("desktop", "", "Windows only: background or child")
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.GUILeaseStatus
		if err := sess.Call(ctx, "gui.status", protocol.GUILeaseParams{Desktop: *desktop}, &out); err != nil {
			return err
		}
		display := fmt.Sprintf("epoch=%s usage=%s lease=%v human_yielded=%v", out.SessionEpoch, out.UsageID, out.Active, out.HumanYielded)
		if out.NoticeMode != "" {
			display += " notice=" + out.NoticeMode
		}
		if out.MainControlAllowed {
			display += " main_control_allowed=true"
		}
		if out.DesktopMode != "" {
			display += " desktop_mode=" + out.DesktopMode
		}
		return outputData(cfg, out, display)
	case "begin", "end":
		fs := flag.NewFlagSet("gui "+action, flag.ContinueOnError)
		desktop := fs.String("desktop", "", "Windows only: background or child")
		id := fs.String("usage-id", "", "end only the matching desktop use")
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		method := "gui.use_begin"
		if action == "end" {
			method = "gui.use_end"
		}
		var out protocol.GUILeaseStatus
		if err := sess.Call(ctx, method, protocol.GUILeaseParams{Desktop: *desktop, UsageID: *id}, &out); err != nil {
			return err
		}
		if action == "end" && out.UsageID == "" {
			return outputData(cfg, out, "[OK] desktop use ended")
		}
		return outputData(cfg, out, fmt.Sprintf("usage=%s", out.UsageID))
	case "observe":
		p, outFile, err := parseGUIObserveFlags(rest)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.GUIObserveResult
		if err := sess.Call(ctx, p.Method(), p, &out); err != nil {
			return err
		}
		if outFile != "" && out.ImageToken != "" {
			imgBytes, _, derr := transport.DownloadGUIImage(sess, out.ImageToken)
			if derr != nil {
				return derr
			}
			if werr := os.WriteFile(outFile, imgBytes, 0644); werr != nil {
				return werr
			}
		} else if outFile != "" && out.ImageBase64 != "" {
			if b, derr := base64.StdEncoding.DecodeString(out.ImageBase64); derr == nil {
				_ = os.WriteFile(outFile, b, 0644)
			}
		}
		display := fmt.Sprintf("snapshot=%s epoch=%s usage=%s", out.SnapshotID, out.SessionEpoch, out.UsageID)
		if out.MainControlAllowed {
			display += " main_control_allowed=true"
		}
		if out.DesktopMode != "" {
			display += " desktop_mode=" + out.DesktopMode
		}
		if out.ControlsOnly {
			display += fmt.Sprintf(" controls_only=true controls=%d", len(out.Controls))
			for _, c := range out.Controls {
				display += fmt.Sprintf("\n%s %s %q enabled=%t", c.Ref, c.Role, c.Name, c.Enabled)
			}
		} else if out.WindowMinimized {
			display += " window_minimized=true"
		} else {
			display += fmt.Sprintf(" %dx%d controls=%d", out.ImageWidth, out.ImageHeight, len(out.Controls))
		}
		return outputData(cfg, out, display)
	case "act":
		fs := flag.NewFlagSet("gui act", flag.ContinueOnError)
		snap := fs.String("snapshot", "", "snapshot_id")
		epoch := fs.String("epoch", "", "session_epoch")
		act := fs.String("action", "click", "action name, such as click, invoke, type, set_text, restore, or maximize")
		ctrl := fs.String("control", "", "control ref")
		x := fs.Int("x", -1, "image x")
		y := fs.Int("y", -1, "image y")
		text := fs.String("text", "", "text to type/set")
		keys := fs.String("keys", "", "key name")
		allowReal := fs.Bool("allow-real-input", false, "request keyboard or mouse input if the local desktop allows it")
		observeAfter := fs.Bool("observe-after", false, "return a fresh snapshot after the action")
		leaseMs := fs.Int64("lease-ms", 0, "keep the action lease for a follow-up step, up to 3000 ms")
		reqID := fs.String("request-id", "", "idempotency request_id")
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		if *reqID == "" {
			*reqID = "req-" + uuid.NewString()
		}
		p := protocol.GUIActParams{
			RequestID:       *reqID,
			SnapshotID:      *snap,
			SessionEpoch:    *epoch,
			Action:          *act,
			ControlRef:      *ctrl,
			Text:            *text,
			Keys:            *keys,
			AllowRealInput:  *allowReal,
			ObserveAfter:    *observeAfter,
			LeaseDurationMs: *leaseMs,
		}
		if *x >= 0 {
			xv := *x
			p.X = &xv
		}
		if *y >= 0 {
			yv := *y
			p.Y = &yv
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.GUIActResult
		if err := sess.Call(ctx, "gui.act", p, &out); err != nil {
			return err
		}
		return outputData(cfg, out, guiActDisplay(out, p.ObserveAfter))
	case "batch":
		p, err := parseGUIBatchFlags(rest)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(p.TimeoutMs)*time.Millisecond+30*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.GUIBatchResult
		if err := sess.Call(ctx, "gui.batch", p, &out); err != nil {
			return err
		}
		display := fmt.Sprintf("completed=%d request_id=%s", out.Completed, p.RequestID)
		if after := out.ObservedAfter; after != nil {
			display += fmt.Sprintf(" snapshot=%s epoch=%s usage=%s", after.SnapshotID, after.SessionEpoch, after.UsageID)
		}
		for i, step := range out.Results {
			if step.Warning != "" {
				display += fmt.Sprintf("\n[WARN] actions[%d] %s", i, step.Warning)
			}
		}
		return outputData(cfg, out, display)
	case "wait":
		fs := flag.NewFlagSet("gui wait", flag.ContinueOnError)
		desktop := fs.String("desktop", "", "Windows only: background or child")
		window := fs.String("window", "", "window title substring")
		control := fs.String("control", "", "control name substring")
		only := fs.Bool("controls-only", false, "macOS: wait for a named window or control without screenshots")
		poll := fs.Int64("poll-ms", 0, "fallback interval in ms for missing notifications")
		timeout := fs.Int64("timeout-ms", 10000, "condition wait in milliseconds")
		usageID := fs.String("usage-id", "", "continue a specific desktop use")
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		p := protocol.GUIWaitParams{Desktop: *desktop, UsageID: *usageID, WindowTitle: *window,
			ControlName: *control, TimeoutMs: *timeout, PollMs: *poll, ControlsOnly: *only}
		if err := p.Validate(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second+time.Duration(*timeout)*time.Millisecond)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.GUIWaitResult
		if err := sess.Call(ctx, p.Method(), p, &out); err != nil {
			return err
		}
		if out.Snapshot == nil {
			return outputData(cfg, out, "matched=false")
		}
		return outputData(cfg, out, fmt.Sprintf("matched=true snapshot=%s epoch=%s usage=%s", out.Snapshot.SnapshotID, out.Snapshot.SessionEpoch, out.Snapshot.UsageID))
	case "lease-acquire":
		fs := flag.NewFlagSet("gui lease-acquire", flag.ContinueOnError)
		desktop := fs.String("desktop", "", "Windows only: background or child")
		usageID := fs.String("usage-id", "", "current desktop use, required for Windows main desktop control")
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.GUILeaseStatus
		if err := sess.Call(ctx, "gui.lease_acquire", protocol.GUILeaseParams{Desktop: *desktop, UsageID: *usageID}, &out); err != nil {
			return err
		}
		return outputData(cfg, out, fmt.Sprintf("[OK] lease active=%v epoch=%s", out.Active, out.SessionEpoch))
	case "lease-release":
		fs := flag.NewFlagSet("gui lease-release", flag.ContinueOnError)
		desktop := fs.String("desktop", "", "Windows only: background or child")
		if err := parseFlagsNoExtraArgs(fs, rest); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		sess, err := connectHost(ctx, cfg, host)
		if err != nil {
			return err
		}
		defer sess.Close()
		var out protocol.GUILeaseStatus
		if err := sess.Call(ctx, "gui.lease_release", protocol.GUILeaseParams{Desktop: *desktop}, &out); err != nil {
			return err
		}
		display := fmt.Sprintf("[OK] lease released active=%v", out.Active)
		if out.Warning != "" {
			display += "\n[WARN] " + out.Warning
		}
		return outputData(cfg, out, display)
	default:
		return invalidParamsError(fmt.Sprintf("unknown gui action: %s", action), guiUsage)
	}
}
