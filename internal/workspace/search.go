package workspace

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Search runs ripgrep when available and falls back to the built-in scanner with identical ignore & truncation limits.
func (m *Manager) Search(ctx context.Context, wsRoot string, params protocol.FSSearchParams) (*protocol.FSSearchResult, error) {
	if params.Query == "" {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "search query must not be empty", "", nil)
	}
	maxMatches := params.MaxMatches
	if maxMatches <= 0 {
		maxMatches = DefaultMaxMatches
	}
	maxLineBytes := params.MaxLineBytes
	if maxLineBytes <= 0 {
		maxLineBytes = protocol.DefaultSearchLineLimitBytes
	}

	root, absRoot, err := openBoundedRoot(wsRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	subRel := "."
	if params.Path != "" && params.Path != "." {
		subRel, err = platform.ValidateRelPath(params.Path)
		if err != nil {
			return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
		if _, serr := root.Stat(subRel); serr != nil {
			return nil, mapWorkspaceErr(serr, "stat search path "+subRel)
		}
	}

	if !params.PreferBuiltinScan {
		if rgPath, err := exec.LookPath("rg"); err == nil {
			res, rerr := searchWithRipgrep(ctx, rgPath, absRoot, subRel, params, maxMatches, maxLineBytes)
			if rerr == nil {
				return res, nil
			}
		}
	}

	return searchBuiltin(ctx, root, subRel, params, maxMatches, maxLineBytes)
}

func searchWithRipgrep(ctx context.Context, rgPath, absRoot, subRel string, params protocol.FSSearchParams, maxMatches, maxLineBytes int) (*protocol.FSSearchResult, error) {
	args := []string{"--no-config", "--json", "--line-number", "--column", "--color", "never"}
	if !params.Regex {
		args = append(args, "--fixed-strings")
	}
	if !params.CaseSensitive {
		args = append(args, "--ignore-case")
	}
	for _, g := range params.Globs {
		args = append(args, "--glob", g)
	}
	args = append(args, "--", params.Query, subRel)

	cmd := exec.CommandContext(ctx, rgPath, args...)
	cmd.Dir = absRoot
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	type rgEvent struct {
		Type string `json:"type"`
		Data struct {
			Path struct {
				Text string `json:"text"`
			} `json:"path"`
			Lines struct {
				Text string `json:"text"`
			} `json:"lines"`
			LineNumber int `json:"line_number"`
			Submatches []struct {
				Start int `json:"start"`
			} `json:"submatches"`
		} `json:"data"`
	}

	var matches []protocol.SearchMatch
	truncated := false
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var ev rgEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			continue
		}
		if ev.Type != "match" {
			continue
		}
		if len(matches) >= maxMatches {
			truncated = true
			_ = cmd.Process.Kill()
			break
		}
		lineText := strings.TrimRight(ev.Data.Lines.Text, "\r\n")
		cut, lineTrunc := TruncateUTF8Bytes(lineText, maxLineBytes)
		col := 1
		if len(ev.Data.Submatches) > 0 {
			col = ev.Data.Submatches[0].Start + 1
		}
		relPath := strings.TrimPrefix(filepath.ToSlash(ev.Data.Path.Text), "./")
		matches = append(matches, protocol.SearchMatch{
			Path:      relPath,
			Line:      ev.Data.LineNumber,
			Column:    col,
			Text:      cut,
			Truncated: lineTrunc,
		})
	}
	if err := sc.Err(); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	waitErr := cmd.Wait()
	// rg exit code 1 means "no matches", which is not an error.
	if waitErr != nil && !truncated {
		var exitErr *exec.ExitError
		if !(errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 1) {
			return nil, waitErr
		}
	}
	return &protocol.FSSearchResult{
		Engine:    "rg",
		Matches:   matches,
		Truncated: truncated,
	}, nil
}

func searchBuiltin(ctx context.Context, root *os.Root, subRel string, params protocol.FSSearchParams, maxMatches, maxLineBytes int) (*protocol.FSSearchResult, error) {
	var re *regexp.Regexp
	var queryLower string
	if params.Regex {
		pat := params.Query
		if !params.CaseSensitive {
			pat = "(?i)" + pat
		}
		var err error
		re, err = regexp.Compile(pat)
		if err != nil {
			return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "invalid regex: "+err.Error(), "", nil)
		}
	} else if !params.CaseSensitive {
		queryLower = strings.ToLower(params.Query)
	}

	ignorer := loadGitIgnore(root)
	rootFS := root.FS()
	var matches []protocol.SearchMatch
	truncated := false

	walkErr := fs.WalkDir(rootFS, subRel, func(p string, d fs.DirEntry, werr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if werr != nil {
			return nil
		}
		norm := filepath.ToSlash(p)
		if d.IsDir() {
			if p != "." && (isDefaultIgnoredDir(d.Name()) || ignorer.Match(norm, true)) {
				return fs.SkipDir
			}
			return nil
		}
		if ignorer.Match(norm, false) {
			return nil
		}
		if len(params.Globs) > 0 && !matchesAnyGlob(params.Globs, norm) {
			return nil
		}

		info, ierr := d.Info()
		if ierr != nil || !info.Mode().IsRegular() || info.Size() > 16*1024*1024 {
			return nil
		}
		f, ferr := root.Open(norm)
		if ferr != nil {
			return nil
		}
		defer f.Close()

		// Quick binary check on first 8KB.
		head := make([]byte, 8192)
		n, _ := f.Read(head)
		if n > 0 && isLikelyBinary(head[:n]) && !(n >= 2 && head[0] == 0xFF && head[1] == 0xFE) {
			return nil
		}
		if _, serr := f.Seek(0, 0); serr != nil {
			return nil
		}

		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		lineNum := 0
		for sc.Scan() {
			lineNum++
			line := strings.TrimRight(sc.Text(), "\r")
			col := 0
			matched := false
			if re != nil {
				if loc := re.FindStringIndex(line); loc != nil {
					matched = true
					col = loc[0] + 1
				}
			} else if params.CaseSensitive {
				if idx := strings.Index(line, params.Query); idx >= 0 {
					matched = true
					col = idx + 1
				}
			} else {
				if idx := strings.Index(strings.ToLower(line), queryLower); idx >= 0 {
					matched = true
					col = idx + 1
				}
			}
			if matched {
				if len(matches) >= maxMatches {
					truncated = true
					return fs.SkipAll
				}
				cut, lineTrunc := TruncateUTF8Bytes(line, maxLineBytes)
				matches = append(matches, protocol.SearchMatch{
					Path:      norm,
					Line:      lineNum,
					Column:    col,
					Text:      cut,
					Truncated: lineTrunc,
				})
			}
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return nil, mapWorkspaceErr(walkErr, "builtin search")
	}

	return &protocol.FSSearchResult{
		Engine:    "builtin",
		Matches:   matches,
		Truncated: truncated,
	}, nil
}

func matchesAnyGlob(globs []string, relPath string) bool {
	base := path.Base(relPath)
	for _, g := range globs {
		g = strings.ReplaceAll(g, "\\", "/")
		if matchDoublestar(g, relPath) {
			return true
		}
		if ok, _ := path.Match(g, base); ok {
			return true
		}
	}
	return false
}

// simpleGitIgnore parses top-level .gitignore patterns so rg and builtin scanner share ignore behavior.
type simpleGitIgnore struct {
	rules []gitIgnoreRule
}

type gitIgnoreRule struct {
	pattern  string
	dirOnly  bool
	negated  bool
	anchored bool
}

func loadGitIgnore(root *os.Root) *simpleGitIgnore {
	ig := &simpleGitIgnore{}
	const maxIgnoreBytes = 1 << 20
	info, err := root.Lstat(".gitignore")
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxIgnoreBytes {
		return ig
	}
	file, err := root.Open(".gitignore")
	if err != nil {
		return ig
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxIgnoreBytes+1))
	if err != nil || len(raw) > maxIgnoreBytes {
		return ig
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		r := gitIgnoreRule{}
		if strings.HasPrefix(line, "!") {
			r.negated = true
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if strings.HasPrefix(line, "/") {
			r.anchored = true
			line = strings.TrimPrefix(line, "/")
		}
		if strings.Contains(line, "/") {
			r.anchored = true
		}
		r.pattern = line
		if r.pattern != "" {
			ig.rules = append(ig.rules, r)
		}
	}
	return ig
}

func (g *simpleGitIgnore) Match(relPath string, isDir bool) bool {
	if g == nil || len(g.rules) == 0 {
		return false
	}
	ignored := false
	base := path.Base(relPath)
	for _, r := range g.rules {
		if r.dirOnly && !isDir {
			// Also ignore files inside ignored directories.
			if strings.HasPrefix(relPath, r.pattern+"/") {
				ignored = !r.negated
			}
			continue
		}
		var matched bool
		if r.anchored {
			matched = matchDoublestar(r.pattern, relPath)
		} else {
			matched, _ = path.Match(r.pattern, base)
			if !matched {
				matched = matchDoublestar("**/"+r.pattern, relPath)
			}
		}
		if matched {
			ignored = !r.negated
		}
	}
	return ignored
}
