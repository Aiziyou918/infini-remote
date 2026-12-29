package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

type globalConfig struct {
	JSON          bool
	SSHBin        string
	SFTPBin       string
	RemoteRWDBin  string
	LocalRWDBin   string
	LocalRWDDir   string
	StateDir      string
	AutoBootstrap bool
	DirectCmd     []string
}

func main() {
	cfg, rest := parseGlobalFlags(os.Args[1:])
	if len(rest) == 0 {
		printUsage()
		os.Exit(2)
	}

	sub := rest[0]
	args := rest[1:]

	var err error
	switch sub {
	case "version":
		err = outputData(cfg, map[string]any{"version": protocol.BuildVersion, "protocol_version": protocol.ProtocolVersion},
			fmt.Sprintf("rw %s protocol=%d", protocol.BuildVersion, protocol.ProtocolVersion))
	case "hosts":
		err = cmdHosts(cfg)
	case "doctor":
		err = cmdDoctor(cfg, args)
	case "shutdown":
		err = cmdShutdown(cfg, args)
	case "workspace":
		err = cmdWorkspace(cfg, args)
	case "read":
		err = cmdRead(cfg, args)
	case "edit":
		err = cmdEdit(cfg, args)
	case "write":
		err = cmdWrite(cfg, args)
	case "search":
		err = cmdSearch(cfg, args)
	case "glob":
		err = cmdGlob(cfg, args)
	case "run":
		err = cmdRun(cfg, args)
	case "job":
		err = cmdJob(cfg, args)
	case "upload":
		err = cmdUpload(cfg, args)
	case "download":
		err = cmdDownload(cfg, args)
	case "artifact":
		err = cmdArtifact(cfg, args)
	case "forward":
		err = cmdForward(cfg, args)
	case "gui":
		err = cmdGUI(cfg, args)
	case "mac-session":
		err = cmdMacSession(args)
	case "mcp-serve":
		err = cmdMCPServe(cfg, args)
	case "mcp-http":
		err = cmdMCPHTTP(cfg, args)
	case "mcp-pair":
		err = cmdMCPPair(args)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		err = invalidParamsError(fmt.Sprintf("unknown command %q", sub), "Run rw --help to list supported commands.")
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		emitError(cfg, err)
		os.Exit(1)
	}
}

func parseGlobalFlags(args []string) (globalConfig, []string) {
	cfg := globalConfig{
		SSHBin:        "ssh",
		SFTPBin:       "sftp",
		RemoteRWDBin:  "rwd",
		AutoBootstrap: true,
	}
	i := 0
	for i < len(args) {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch {
		case a == "--json":
			cfg.JSON = true
			i++
		case a == "--no-bootstrap":
			cfg.AutoBootstrap = false
			i++
		case a == "--ssh-bin" && i+1 < len(args):
			cfg.SSHBin = args[i+1]
			i += 2
		case a == "--sftp-bin" && i+1 < len(args):
			cfg.SFTPBin = args[i+1]
			i += 2
		case a == "--rwd-bin" && i+1 < len(args):
			cfg.RemoteRWDBin = args[i+1]
			i += 2
		case a == "--local-rwd-bin" && i+1 < len(args):
			cfg.LocalRWDBin = args[i+1]
			i += 2
		case a == "--local-rwd-dir" && i+1 < len(args):
			cfg.LocalRWDDir = args[i+1]
			i += 2
		case a == "--state-dir" && i+1 < len(args):
			cfg.StateDir = args[i+1]
			i += 2
		case a == "--direct-cmd" && i+1 < len(args):
			cfg.DirectCmd = strings.Fields(args[i+1])
			i += 2
		default:
			return cfg, args[i:]
		}
	}
	return cfg, args[i:]
}

func (c globalConfig) dialOptions(host string) transport.DialOptions {
	return transport.DialOptions{
		Host:            host,
		SSHBin:          c.SSHBin,
		SFTPBin:         c.SFTPBin,
		RemoteRWDBin:    c.RemoteRWDBin,
		LocalRWDBinPath: c.LocalRWDBin,
		LocalRWDBinDir:  c.LocalRWDDir,
		StateDir:        c.StateDir,
		DirectCommand:   c.DirectCmd,
		AutoBootstrap:   c.AutoBootstrap,
	}
}

func outputData(cfg globalConfig, data any, compact string) error {
	if cfg.JSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"ok": true, "result": data})
	}
	if compact != "" {
		fmt.Println(compact)
	}
	return nil
}

func emitError(cfg globalConfig, err error) {
	var re *protocol.RPCError
	if !errors.As(err, &re) {
		re = protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectUnknown, err.Error(), "", nil)
	}
	if cfg.JSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"ok": false, "error": re})
		return
	}
	fmt.Fprintf(os.Stderr, "[FAIL] %s\n", re.Error())
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `Infini Remote CLI (rw)

Global flags (before subcommand):
  --json                 Structured JSON output matching MCP semantics
  --state-dir <dir>      Remote rwd state directory
  --rwd-bin <path>       Remote rwd command/path
  --local-rwd-dir <dir>  Directory of prebuilt rwd-<os>-<arch> binaries for auto-bootstrap
  --direct-cmd "<cmd>"   Connect to local command instead of ssh (testing)
  --no-bootstrap         Disable auto-upload bootstrap

Commands:
  hosts                  List SSH hosts from ~/.ssh/config
  doctor <host>          Inspect target runtime capabilities and health
  workspace ...          Register, list, remove, or reload-env workspaces
  read / edit / write / search / glob
  run / job ...          Execute commands and manage persistent jobs
  upload / download / artifact ...
  forward <host> <local_addr> <remote_addr>
  gui ...                Desktop observe, act, batch, wait, leases and browser (Ego, Chrome, screen)
  mac-session --user NAME  Hold a separate local macOS Screen Sharing login (requires agent-desktop)
  mcp-serve              Start multi-host MCP server on stdio
  mcp-http               Serve one project over OAuth-protected Streamable HTTP
  mcp-pair               Issue a local Gemini pairing code or revoke access
  version                Print version`)
}
