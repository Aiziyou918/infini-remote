package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/infini-remote/infini-remote/internal/core"
	"github.com/infini-remote/infini-remote/internal/gui"
	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func main() {
	if len(os.Args) < 2 {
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
	_ = fs.Parse(args)

	if !*stdio {
		return fmt.Errorf("--stdio flag is required")
	}
	ctx, cancel := signalContext()
	defer cancel()
	return core.ConnectStdio(ctx, *stateDir, os.Stdin, os.Stdout, os.Stderr)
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
	install := fs.Bool("install", false, "register on-demand launch for the current Windows desktop user")
	uninstall := fs.Bool("uninstall", false, "remove on-demand launch for the current Windows desktop user")
	_ = fs.Parse(args)

	if *install && *uninstall {
		return fmt.Errorf("choose one of --install or --uninstall")
	}
	sd, err := platform.ResolveStateDir(*stateDir)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	if *install || *uninstall {
		return gui.ConfigureWorkerTask(ctx, sd, *install)
	}
	ep, err := platform.GUIWorkerEndpoint(sd)
	if err != nil {
		return err
	}
	worker := gui.NewWorker(gui.NewPlatformBackend(), platform.NewLocalIPC())
	fmt.Fprintf(os.Stderr, "[OK] rwd gui-worker listening on %s (epoch=%s)\n", ep, worker.SessionEpoch())
	return worker.Serve(ctx, ep)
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
