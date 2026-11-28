package core

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

const envSentinel = "__RWD_ENV_SNAPSHOT_BEGIN__"

// CaptureWorkspaceEnv runs a workspace's declarative setup script once (e.g., vcvars64.bat, conda, venv, module load)
// and returns the resulting environment variable snapshot to reuse across subsequent job invocations.
func CaptureWorkspaceEnv(ctx context.Context, rootPath string, cfg *protocol.WorkspaceEnvConfig) (map[string]string, error) {
	base := envSliceToMap(os.Environ())
	if cfg == nil {
		return base, nil
	}

	if strings.TrimSpace(cfg.SetupScript) != "" {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			comspec := os.Getenv("COMSPEC")
			if comspec == "" {
				comspec = "cmd.exe"
			}
			// Execute setup script then emit sentinel + full environment via `set`.
			script := fmt.Sprintf(`(%s) && echo %s && set`, cfg.SetupScript, envSentinel)
			cmd = exec.CommandContext(cctx, comspec, "/d", "/s", "/c", script)
		} else {
			shell := cfg.Shell
			if shell == "" {
				shell = os.Getenv("SHELL")
			}
			if shell == "" {
				shell = "/bin/sh"
			}
			script := fmt.Sprintf(`%s && printf '\n%s\n' && env -0`, cfg.SetupScript, envSentinel)
			cmd = exec.CommandContext(cctx, shell, "-c", script)
		}
		cmd.Dir = rootPath
		cmd.Env = envMapToSlice(base)

		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("workspace env setup script failed: %v (stderr: %s)", err, strings.TrimSpace(stderr.String()))
		}

		parsed, err := parseEnvOutput(stdout.Bytes(), runtime.GOOS == "windows")
		if err != nil {
			return nil, err
		}
		if len(parsed) > 0 {
			base = parsed
		}
	}

	for k, v := range cfg.Vars {
		base[k] = v
	}
	return base, nil
}

func parseEnvOutput(out []byte, isWindows bool) (map[string]string, error) {
	idx := bytes.Index(out, []byte(envSentinel))
	if idx < 0 {
		return nil, fmt.Errorf("env setup output missing sentinel")
	}
	body := out[idx+len(envSentinel):]
	body = bytes.TrimLeft(body, "\r\n")

	res := make(map[string]string)
	if !isWindows && bytes.IndexByte(body, 0) >= 0 {
		for _, entry := range bytes.Split(body, []byte{0}) {
			if len(entry) == 0 {
				continue
			}
			s := string(entry)
			if eq := strings.IndexByte(s, '='); eq > 0 {
				res[s[:eq]] = s[eq+1:]
			}
		}
		return res, nil
	}

	for _, line := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		if eq := strings.IndexByte(line, '='); eq > 0 {
			res[line[:eq]] = line[eq+1:]
		}
	}
	return res, nil
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if eq := strings.IndexByte(entry, '='); eq > 0 {
			m[entry[:eq]] = entry[eq+1:]
		}
	}
	return m
}

func envMapToSlice(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

func mergeJobEnv(workspaceEnv map[string]string, overrides map[string]string) []string {
	merged := make(map[string]string)
	if len(workspaceEnv) > 0 {
		for k, v := range workspaceEnv {
			merged[k] = v
		}
	} else {
		merged = envSliceToMap(os.Environ())
	}
	if runtime.GOOS == "windows" {
		for key := range merged {
			for override := range overrides {
				if strings.EqualFold(key, override) {
					delete(merged, key)
					break
				}
			}
		}
	}
	for k, v := range overrides {
		merged[k] = v
	}
	return envMapToSlice(merged)
}
