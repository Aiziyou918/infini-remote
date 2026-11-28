package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Read performs line-paginated reading with raw SHA-256, encoding/EOL metadata, and byte truncation bounds.
func (m *Manager) Read(wsRoot string, params protocol.FSReadParams) (*protocol.FSReadResult, error) {
	root, _, err := openBoundedRoot(wsRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	rel, err := platform.ValidateRelPath(params.Path)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "Use a path inside the workspace root.", nil)
	}
	raw, _, err := readBoundedBytes(root, rel)
	if err != nil {
		return nil, err
	}
	hash := platform.SHA256Hex(raw)
	text, format, err := decodeFileText(raw, params.Encoding)
	if err != nil {
		return nil, err
	}
	if format.IsBinary || format.Encoding == "unknown" {
		return &protocol.FSReadResult{
			Path:     rel,
			SHA256:   hash,
			Size:     int64(len(raw)),
			Encoding: format.Encoding,
			EOL:      format.EOL,
			IsBinary: format.IsBinary,
		}, nil
	}

	lines := splitLinesPreserveContent(text)
	totalLines := len(lines)
	start := params.Offset
	if start <= 0 {
		start = 1
	}
	limit := params.Limit
	if limit <= 0 {
		limit = DefaultReadLimit
	}
	maxBytes := params.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultReadMaxBytes
	}

	if totalLines == 0 || start > totalLines {
		return &protocol.FSReadResult{
			Path:       rel,
			SHA256:     hash,
			Size:       int64(len(raw)),
			TotalLines: totalLines,
			StartLine:  start,
			EndLine:    start - 1,
			Encoding:   format.Encoding,
			EOL:        format.EOL,
			Content:    "",
			Truncated:  false,
		}, nil
	}

	var b strings.Builder
	end := start - 1
	truncated := false
	for i := start - 1; i < totalLines && (i-(start-1)) < limit; i++ {
		line := lines[i]
		entry := line
		if i > start-1 {
			entry = "\n" + line
		}
		if b.Len()+len(entry) > maxBytes {
			remaining := maxBytes - b.Len()
			if b.Len() == 0 && remaining > 0 {
				cut, _ := TruncateUTF8Bytes(entry, remaining)
				b.WriteString(cut)
				end = i + 1
			}
			truncated = true
			break
		}
		b.WriteString(entry)
		end = i + 1
	}
	if end < totalLines {
		truncated = true
	}

	return &protocol.FSReadResult{
		Path:       rel,
		SHA256:     hash,
		Size:       int64(len(raw)),
		TotalLines: totalLines,
		StartLine:  start,
		EndLine:    end,
		Encoding:   format.Encoding,
		EOL:        format.EOL,
		Content:    b.String(),
		Truncated:  truncated,
	}, nil
}

// Edit applies an exact string patch guarded by expected_hash, preserving original EOL/BOM/encoding.
func (m *Manager) Edit(wsRoot string, params protocol.FSEditParams) (*protocol.FSEditResult, error) {
	if params.OldText == "" {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "old_text must not be empty", "Provide the exact existing text to replace or use fs.write.", nil)
	}
	if params.ExpectedHash == "" {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "expected_hash is required for fs.edit", "Read the file first with fs.read to obtain its sha256.", nil)
	}

	root, _, err := openBoundedRoot(wsRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	rel, err := platform.ValidateRelPath(params.Path)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "", nil)
	}
	raw, _, err := readBoundedBytes(root, rel)
	if err != nil {
		return nil, err
	}
	curHash := platform.SHA256Hex(raw)
	text, format, err := decodeFileText(raw, params.Encoding)
	if err != nil {
		return nil, err
	}
	if format.IsBinary {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "cannot apply text edit to binary file", "Use binary transfer or fs.write instead.", nil)
	}
	if curHash != params.ExpectedHash {
		return nil, buildConflictWithContext("file modified since last read (hash mismatch)", rel, curHash, params.ExpectedHash, text, params.OldText)
	}
	if format.Encoding == "unknown" {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "cannot apply text edit with unknown file encoding", "Use binary transfer to inspect the original bytes.", nil)
	}

	// Support exact matching first; if file uses CRLF/CR and caller sent LF, normalize old/new to file EOL.
	oldNeedle := params.OldText
	newRepl := params.NewText
	count := strings.Count(text, oldNeedle)
	if count == 0 && (format.EOL == "crlf" || format.EOL == "cr") {
		candOld := applyEOLStyle(params.OldText, format.EOL)
		if c2 := strings.Count(text, candOld); c2 > 0 {
			oldNeedle = candOld
			newRepl = applyEOLStyle(params.NewText, format.EOL)
			count = c2
		}
	}

	if count == 0 {
		return nil, buildConflictWithContext("old_text not found in file", rel, curHash, params.ExpectedHash, text, params.OldText)
	}
	if count > 1 && !params.ReplaceAll {
		matchLines := findMatchLineNumbers(text, oldNeedle)
		return nil, protocol.NewError(
			protocol.ErrNotUnique,
			false,
			protocol.SideEffectNone,
			fmt.Sprintf("old_text matched %d locations; provide more context or set replace_all=true", count),
			"Expand old_text with surrounding unique lines or set replace_all=true.",
			map[string]any{
				"path":         rel,
				"current_hash": curHash,
				"match_count":  count,
				"match_lines":  matchLines,
			},
		)
	}

	var updated string
	if params.ReplaceAll {
		updated = strings.ReplaceAll(text, oldNeedle, newRepl)
	} else {
		updated = strings.Replace(text, oldNeedle, newRepl, 1)
	}
	outBytes, err := EncodeText(updated, format)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, fmt.Sprintf("new_text cannot be encoded as %s", format.Encoding), "Use characters supported by the file encoding.", nil)
	}

	commitRes, err := m.committer.Commit(platform.CommitRequest{
		WorkspaceRoot: wsRoot,
		RelPath:       rel,
		Data:          outBytes,
		ExpectedHash:  params.ExpectedHash,
	})
	if err != nil {
		// Enrich concurrent E_CONFLICT with fresh context lines.
		var re *protocol.RPCError
		if errors.As(err, &re) && re.Code == protocol.ErrConflict {
			if freshRaw, _, rerr := readBoundedBytes(root, rel); rerr == nil {
				freshText, freshFmt, _ := decodeFileText(freshRaw, params.Encoding)
				if !freshFmt.IsBinary {
					return nil, buildConflictWithContext(re.Message, rel, platform.SHA256Hex(freshRaw), params.ExpectedHash, freshText, params.OldText)
				}
			}
		}
		return nil, err
	}

	return &protocol.FSEditResult{
		Path:         rel,
		OldSHA256:    commitRes.OldSHA256,
		NewSHA256:    commitRes.NewSHA256,
		Replacements: count,
		Size:         commitRes.Size,
		Encoding:     format.Encoding,
		EOL:          format.EOL,
	}, nil
}

// Write creates or replaces a workspace file via the atomic FileCommitter.
func (m *Manager) Write(wsRoot string, params protocol.FSWriteParams) (*protocol.FSWriteResult, error) {
	rel, err := platform.ValidateRelPath(params.Path)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "", nil)
	}
	commitRes, err := m.committer.Commit(platform.CommitRequest{
		WorkspaceRoot: wsRoot,
		RelPath:       rel,
		Data:          []byte(params.Content),
		ExpectedHash:  params.ExpectedHash,
		ExpectAbsent:  params.ExpectAbsent,
		CreateParents: params.CreateParents,
		Mode:          os.FileMode(params.Mode),
	})
	if err != nil {
		var re *protocol.RPCError
		if errors.As(err, &re) && re.Code == protocol.ErrConflict {
			if root, _, oerr := openBoundedRoot(wsRoot); oerr == nil {
				defer root.Close()
				if freshRaw, _, rerr := readBoundedBytes(root, rel); rerr == nil {
					freshText, freshFmt := DetectAndDecode(freshRaw)
					if !freshFmt.IsBinary {
						return nil, buildConflictWithContext(re.Message, rel, platform.SHA256Hex(freshRaw), params.ExpectedHash, freshText, "")
					}
				}
			}
		}
		return nil, err
	}
	return &protocol.FSWriteResult{
		Path:      rel,
		OldSHA256: commitRes.OldSHA256,
		NewSHA256: commitRes.NewSHA256,
		Size:      commitRes.Size,
		Created:   commitRes.Created,
	}, nil
}

// Stat returns bounded metadata and SHA-256 for a file or directory inside the workspace.
func (m *Manager) Stat(wsRoot string, params protocol.FSStatParams) (*protocol.FSStatResult, error) {
	root, _, err := openBoundedRoot(wsRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	rel, err := platform.ValidateRelPath(params.Path)
	if err != nil {
		return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "", nil)
	}
	st, err := root.Stat(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &protocol.FSStatResult{Path: rel, Exists: false}, nil
		}
		return nil, mapWorkspaceErr(err, "stat "+rel)
	}
	res := &protocol.FSStatResult{
		Path:    rel,
		Exists:  true,
		IsDir:   st.IsDir(),
		Size:    st.Size(),
		Mode:    uint32(st.Mode().Perm()),
		ModTime: st.ModTime().UTC(),
	}
	if !st.IsDir() {
		if f, ferr := root.Open(rel); ferr == nil {
			defer f.Close()
			if h, herr := sha256Reader(f); herr == nil {
				res.SHA256 = h
			}
		}
	}
	return res, nil
}

// Glob lists workspace-bounded files matching a pattern (supporting `**`).
func (m *Manager) Glob(wsRoot string, params protocol.FSGlobParams) (*protocol.FSGlobResult, error) {
	root, _, err := openBoundedRoot(wsRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	pattern := strings.TrimSpace(params.Pattern)
	if pattern == "" {
		pattern = "**/*"
	}
	pattern = strings.ReplaceAll(pattern, "\\", "/")
	pattern = strings.TrimPrefix(pattern, "./")
	if strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "..") {
		return nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, "glob pattern escapes workspace root", "", nil)
	}
	maxResults := params.MaxResults
	if maxResults <= 0 {
		maxResults = DefaultMaxGlob
	}

	ignorer := loadGitIgnore(wsRoot)
	var matches []string
	truncated := false
	rootFS := root.FS()

	err = fs.WalkDir(rootFS, ".", func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if p == "." {
			return nil
		}
		norm := filepath.ToSlash(p)
		if d.IsDir() {
			if isDefaultIgnoredDir(d.Name()) || ignorer.Match(norm, true) {
				return fs.SkipDir
			}
			return nil
		}
		if ignorer.Match(norm, false) {
			return nil
		}
		if matchDoublestar(pattern, norm) {
			if len(matches) >= maxResults {
				truncated = true
				return fs.SkipAll
			}
			matches = append(matches, norm)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return nil, mapWorkspaceErr(err, "glob")
	}
	sort.Strings(matches)
	return &protocol.FSGlobResult{
		Paths:     matches,
		Truncated: truncated,
	}, nil
}

func splitLinesPreserveContent(text string) []string {
	if text == "" {
		return nil
	}
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")
	// Drop empty trailing element from standard final newline so line counts match editors.
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func findMatchLineNumbers(text, needle string) []int {
	var lines []int
	offset := 0
	for {
		idx := strings.Index(text[offset:], needle)
		if idx < 0 {
			break
		}
		pos := offset + idx
		lineNum := 1 + strings.Count(text[:pos], "\n")
		lines = append(lines, lineNum)
		offset = pos + len(needle)
		if len(lines) >= 20 {
			break
		}
	}
	return lines
}

func buildConflictWithContext(msg, rel, curHash, expectedHash, text, oldText string) *protocol.RPCError {
	lines := splitLinesPreserveContent(text)
	center := 1
	if oldText != "" && len(lines) > 0 {
		// Find best anchor line using the first non-empty trimmed line of oldText.
		anchor := ""
		for _, l := range strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n") {
			if t := strings.TrimSpace(l); t != "" {
				anchor = t
				break
			}
		}
		if anchor != "" {
			for i, l := range lines {
				if strings.Contains(l, anchor) {
					center = i + 1
					break
				}
			}
		}
	}

	start := center - ConflictContextRadius
	if start < 1 {
		start = 1
	}
	end := start + ConflictContextRadius*2
	if end > len(lines) {
		end = len(lines)
	}

	var b strings.Builder
	truncated := false
	for i := start; i <= end; i++ {
		row := fmt.Sprintf("%d: %s\n", i, lines[i-1])
		if b.Len()+len(row) > ConflictMaxBytes {
			cut, _ := TruncateUTF8Bytes(row, ConflictMaxBytes-b.Len())
			b.WriteString(cut)
			truncated = true
			break
		}
		b.WriteString(row)
	}

	return protocol.ConflictError(msg, map[string]any{
		"path":               rel,
		"exists":             true,
		"expected_hash":      expectedHash,
		"current_hash":       curHash,
		"context_start_line": start,
		"context_end_line":   end,
		"context_truncated":  truncated,
		"context_snippet":    b.String(),
	})
}

func isDefaultIgnoredDir(name string) bool {
	switch name {
	case ".git", "node_modules", ".hg", ".svn":
		return true
	}
	return false
}

// matchDoublestar matches slash-separated paths against glob patterns including `**`.
func matchDoublestar(pattern, name string) bool {
	patParts := strings.Split(pattern, "/")
	nameParts := strings.Split(name, "/")
	return matchSegments(patParts, nameParts)
}

func matchSegments(pat, name []string) bool {
	if len(pat) == 0 {
		return len(name) == 0
	}
	if pat[0] == "**" {
		if matchSegments(pat[1:], name) {
			return true
		}
		if len(name) > 0 && matchSegments(pat, name[1:]) {
			return true
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], name[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(pat[1:], name[1:])
}
