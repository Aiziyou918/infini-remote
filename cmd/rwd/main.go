package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/infini-remote/infini-remote/internal/core"
	"github.com/infini-remote/infini-remote/internal/gui"
	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func main() {
	if len(os.Args) < 2 {
		if runMacApp() {
			return
		}
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "serve":
		err = cmdServe(args)
	case "connect":
		err = cmdConnect(args)
	case "job-shim":
		err = cmdJobShim(args)
	case "gui-worker":
		err = cmdGUIWorker(args)
	case "doctor":
		err = cmdDoctor(args)
	case "version":
		err = cmdVersion(args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "[FAIL] unknown rwd subcommand: %s\n", sub)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "[FAIL] rwd %s: %v\n", sub, err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: rwd <serve|connect|job-shim|gui-worker|doctor|version> [flags]")
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	stateDir := fs.String("state-dir", "", "state directory (defaults to user state dir)")
	_ = fs.Parse(args)

	srv, err := core.NewServer(*stateDir)
	if err != nil {
		return err
	}
	defer srv.Close()

	ctx, cancel := signalContext()
	defer cancel()
	return srv.Serve(ctx)
}

func cmdConnect(args []string) error {
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	stdio := fs.Bool("stdio", false, "bridge stdin/stdout to local rwd serve IPC")
	stateDir := fs.String("state-dir", "", "state directory")
	encodedStateDir := fs.String("state-dir-base64", "", "state directory encoded as URL-safe base64")
	_ = fs.Parse(args)

	if !*stdio {
		return fmt.Errorf("--stdio flag is required")
	}
	sd, err := decodeStateDir(*stateDir, *encodedStateDir)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	return core.ConnectStdio(ctx, sd, os.Stdin, os.Stdout, os.Stderr)
}

func decodeStateDir(stateDir, encoded string) (string, error) {
	if encoded == "" {
		return stateDir, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || strings.ContainsRune(string(decoded), 0) || stateDir != "" {
		return "", fmt.Errorf("invalid --state-dir-base64 (cannot be combined with --state-dir)")
	}
	return string(decoded), nil
}

func cmdJobShim(args []string) error {
	fs := flag.NewFlagSet("job-shim", flag.ExitOnError)
	jobDir := fs.String("job-dir", "", "path to job directory containing spec.json")
	_ = fs.Parse(args)
	if *jobDir == "" {
		return fmt.Errorf("--job-dir is required")
	}
	return core.RunJobShim(*jobDir)
}

func cmdGUIWorker(args []string) error {
	fs := flag.NewFlagSet("gui-worker", flag.ExitOnError)
	stateDir := fs.String("state-dir", "", "state directory")
	encodedStateDir := fs.String("state-dir-base64", "", "state directory encoded as URL-safe base64")
	install := fs.Bool("install", false, "register on-demand launch for the current desktop user")
	uninstall := fs.Bool("uninstall", false, "remove on-demand launch for the current desktop user")
	background := fs.Bool("background", false, "write worker logs to the state directory")
	var mode string
	var child bool
	if runtime.GOOS == "windows" {
		fs.BoolVar(&child, "child", false, "serve only inside the connected InfiniSession Windows child desktop")
	}
	if runtime.GOOS == "darwin" {
		fs.StringVar(&mode, "desktop-mode", "isolated", "isolated (separate Apple Screen Sharing account) or shared (allow the current desktop)")
	}
	_ = fs.Parse(args)

	if child && (*install || *uninstall) {
		return fmt.Errorf("a child worker must start inside its live child session")
	}
	if runtime.GOOS == "darwin" {
		if fs.NArg() != 0 {
			return fmt.Errorf("unexpected gui-worker arguments")
		}
		if err := gui.SetMacDesktopMode(mode); err != nil {
			return err
		}
	}
	if *install && *uninstall {
		return fmt.Errorf("choose one of --install or --uninstall")
	}
	dir, err := decodeStateDir(*stateDir, *encodedStateDir)
	if err != nil {
		return err
	}
	sd, err := platform.ResolveStateDir(dir)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	if *install || *uninstall {
		return gui.ConfigureWorkerTask(ctx, sd, *install)
	}
	if exe, eerr := os.Executable(); eerr == nil {
		platform.CleanupOldBootstrappedBinaries(exe)
	}
	ep, err := platform.GUIWorkerEndpoint(sd)
	if err != nil {
		return err
	}
	backend := gui.NewPlatformBackend()
	worker := gui.NewWorker(backend, platform.NewLocalIPC())
	if child {
		childBackend, ok := backend.(interface {
			ConnectChild(context.Context, *gui.Worker) (context.Context, error)
		})
		if !ok {
			return fmt.Errorf("Windows child sessions are unavailable")
		}
		ctx, err = childBackend.ConnectChild(ctx, worker)
		if err != nil {
			return err
		}
		ep += "-child"
	}
	var log io.Writer = os.Stderr
	if *background {
		if err := platform.EnsureStateDir(sd); err != nil {
			return err
		}
		name := "gui-worker.log"
		if child {
			name = "gui-child.log"
		}
		f, err := platform.OpenDiagnosticLog(filepath.Join(sd, name))
		if err != nil {
			return err
		}
		defer f.Close()
		log = f
	}
	fmt.Fprintf(log, "%s rwd %s gui-worker starting on %s (epoch=%s)\n", time.Now().Format(time.RFC3339), protocol.BuildVersion, ep, worker.SessionEpoch())
	err = worker.RunDesktop(ctx, ep, *background)
	if err != nil && *background {
		fmt.Fprintln(log, err)
	}
	return err
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	stateDir := fs.String("state-dir", "", "state directory")
	asJSON := fs.Bool("json", false, "output structured JSON")
	_ = fs.Parse(args)

	sd, err := platform.ResolveStateDir(*stateDir)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rep := core.BuildDoctorReport(ctx, sd, time.Now().UTC())
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	fmt.Printf("rwd %s (%s/%s) mode=%s user=%s\n", rep.Info.RWDVersion, rep.Info.OS, rep.Info.Arch, rep.Info.RunMode, rep.Info.User)
	for _, c := range rep.Checks {
		fmt.Printf("[%s] %s: %s\n", c.Status, c.Name, c.Message)
	}
	return nil
}

func cmdVersion(args []string) error {
	fs := flag.NewFlagSet("version", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "output structured JSON")
	_ = fs.Parse(args)
	info := map[string]any{
		"version":          protocol.BuildVersion,
		"protocol_version": protocol.ProtocolVersion,
		"hash":             core.SelfBinaryHash(),
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(info)
	}
	fmt.Printf("rwd %s protocol=%d sha256=%s\n", protocol.BuildVersion, protocol.ProtocolVersion, info["hash"])
	return nil
}
