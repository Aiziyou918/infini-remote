package workspace

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestReadEditWritePreservesBOMAndCRLFAndReturnsConflictContext(t *testing.T) {
	ws := t.TempDir()
	mgr := NewManager(platform.NewFileCommitter())

	// Create UTF-8-BOM + CRLF file with 25 lines.
	var lines []string
	for i := 1; i <= 25; i++ {
		lines = append(lines, "line "+string(rune('A'+i-1)))
	}
	rawContent := append([]byte{0xEF, 0xBB, 0xBF}, []byte(strings.Join(lines, "\r\n")+"\r\n")...)
	filePath := filepath.Join(ws, "sample.txt")
	if err := os.WriteFile(filePath, rawContent, 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Paginated read.
	rd, err := mgr.Read(ws, protocol.FSReadParams{Path: "sample.txt", Offset: 10, Limit: 5})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if rd.Encoding != "utf-8-bom" || rd.EOL != "crlf" || rd.TotalLines != 25 || rd.StartLine != 10 || rd.EndLine != 14 || !rd.Truncated {
		t.Fatalf("unexpected read metadata: %+v", rd)
	}

	// 2. Edit with LF old_text/new_text against CRLF+BOM file -> preserves BOM and CRLF.
	ed, err := mgr.Edit(ws, protocol.FSEditParams{
		Path:         "sample.txt",
		ExpectedHash: rd.SHA256,
		OldText:      "line J\nline K",
		NewText:      "line J-mod\nline K-mod",
	})
	if err != nil {
		t.Fatalf("Edit: %v", err)
	}
	if ed.Encoding != "utf-8-bom" || ed.EOL != "crlf" || ed.Replacements != 1 {
		t.Fatalf("unexpected edit result: %+v", ed)
	}
	after, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(after, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("UTF-8 BOM was lost after edit")
	}
	if !strings.Contains(string(after), "line J-mod\r\nline K-mod\r\n") {
		t.Fatalf("CRLF line endings were not preserved: %q", string(after))
	}

	// 3. Stale hash -> E_CONFLICT with current_hash + ~15-20 lines snippet.
	_, err = mgr.Edit(ws, protocol.FSEditParams{
		Path:         "sample.txt",
		ExpectedHash: rd.SHA256, // stale!
		OldText:      "line J-mod",
		NewText:      "line J-again",
	})
	var re *protocol.RPCError
	if !errors.As(err, &re) || re.Code != protocol.ErrConflict || re.SideEffectState != protocol.SideEffectNone {
		t.Fatalf("expected E_CONFLICT, got %v", err)
	}
	if re.Details["current_hash"] != ed.NewSHA256 {
		t.Fatalf("expected current_hash=%s, got %v", ed.NewSHA256, re.Details["current_hash"])
	}
	snippet, _ := re.Details["context_snippet"].(string)
	if !strings.Contains(snippet, "line J-mod") {
		t.Fatalf("expected conflict snippet near target line, got: %s", snippet)
	}

	if _, err := mgr.Edit(ws, protocol.FSEditParams{
		Path: "sample.txt", ExpectedHash: ed.NewSHA256,
		OldText: "line A", NewText: "line A\ninserted",
	}); err != nil {
		t.Fatal(err)
	}
	after, err = os.ReadFile(filePath)
	if err != nil || !bytes.Contains(after, []byte("line A\r\ninserted\r\n")) {
		t.Fatalf("multiline replacement after an exact match lost CRLF: %q, %v", after, err)
	}
}

func TestReadPageSkipsLongLinesAndPreservesRawHash(t *testing.T) {
	ws := t.TempDir()
	data := []byte("first\r\n" + strings.Repeat("中", 200000) + "\r\nlast\r\n")
	if err := os.WriteFile(filepath.Join(ws, "large.txt"), data, 0600); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(nil)
	out, err := mgr.Read(ws, protocol.FSReadParams{Path: "large.txt", Offset: 2, Limit: 1, MaxBytes: 7})
	if err != nil || out.Content != "中中" || out.TotalLines != 3 || out.EOL != "crlf" ||
		out.SHA256 != platform.SHA256Hex(data) || !out.Truncated {
		t.Fatalf("read middle page: %+v, %v", out, err)
	}
	out, err = mgr.Read(ws, protocol.FSReadParams{Path: "large.txt", Offset: 3})
	if err != nil || out.Content != "last" || out.Truncated {
		t.Fatalf("read last page: %+v, %v", out, err)
	}
}

func TestReadPageDoesNotSkipLineAfterEmptyLine(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "page.txt"), []byte("\nlong\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(nil)
	res, err := mgr.Read(ws, protocol.FSReadParams{Path: "page.txt", Encoding: "utf-8", MaxBytes: 1})
	if err != nil || res.EndLine != 1 || res.Content != "" || !res.Truncated {
		t.Fatalf("first page: %+v, %v", res, err)
	}
	res, err = mgr.Read(ws, protocol.FSReadParams{Path: "page.txt", Offset: 2})
	if err != nil || res.Content != "long" {
		t.Fatalf("next page: %+v, %v", res, err)
	}
}

func TestConflictContextStopsAtExactByteLimit(t *testing.T) {
	err := buildConflictWithContext("conflict", "sample.txt", "", "", strings.Repeat("x", ConflictMaxBytes-4)+"\nnext", "")
	snippet := err.Details["context_snippet"].(string)
	if len(snippet) != ConflictMaxBytes || err.Details["context_truncated"] != true {
		t.Fatalf("snippet length=%d, truncated=%v", len(snippet), err.Details["context_truncated"])
	}
}

func TestBuiltinSearchIgnoreRulesAndUTF8Truncation(t *testing.T) {
	ws := t.TempDir()
	mgr := NewManager(platform.NewFileCommitter())

	if err := os.WriteFile(filepath.Join(ws, ".gitignore"), []byte("ignored_dir/\n*.log\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(ws, "ignored_dir"), 0755)
	_ = os.WriteFile(filepath.Join(ws, "ignored_dir", "secret.txt"), []byte("NEEDLE inside ignored\n"), 0644)
	_ = os.WriteFile(filepath.Join(ws, "app.log"), []byte("NEEDLE inside log\n"), 0644)

	// Long UTF-8 line (Chinese chars, 3 bytes each) to test 300B rune-boundary-safe truncation.
	longLine := "NEEDLE_" + strings.Repeat("中文测试", 120) + "\n"
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte(longLine), 0644); err != nil {
		t.Fatal(err)
	}

	res, err := mgr.Search(context.Background(), ws, protocol.FSSearchParams{
		Query:             "NEEDLE",
		MaxLineBytes:      100,
		PreferBuiltinScan: true,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if res.Engine != "builtin" {
		t.Fatalf("expected builtin engine, got %s", res.Engine)
	}
	if len(res.Matches) != 1 || res.Matches[0].Path != "main.go" {
		t.Fatalf("expected only main.go match (gitignore respected), got %+v", res.Matches)
	}
	m := res.Matches[0]
	if !m.Truncated || len(m.Text) > 100 || !utf8.ValidString(m.Text) {
		t.Fatalf("truncation failed UTF-8 safety or byte ceiling: len=%d valid=%v trunc=%v", len(m.Text), utf8.ValidString(m.Text), m.Truncated)
	}

	globRes, err := mgr.Glob(ws, protocol.FSGlobParams{Pattern: "**/*.go"})
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(globRes.Paths) != 1 || globRes.Paths[0] != "main.go" {
		t.Fatalf("unexpected glob results: %+v", globRes.Paths)
	}
}

func TestReadAndEditGBKPreservesUntouchedBytes(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "zh.txt")
	raw := []byte("/* \xd7\xa2\xca\xcd */\r\n\xd6\xd0\xce\xc4\r\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(nil)
	read, err := mgr.Read(root, protocol.FSReadParams{Path: "zh.txt"})
	if err != nil || read.Encoding != "gbk" || read.EOL != "crlf" || read.Content != "/* 注释 */\n中文" {
		t.Fatalf("read GBK: %+v, %v", read, err)
	}
	edit := protocol.FSEditParams{Path: "zh.txt", ExpectedHash: read.SHA256, OldText: "中文", NewText: "😀"}
	var rpcErr *protocol.RPCError
	if _, err := mgr.Edit(root, edit); !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrInvalidParams {
		t.Fatalf("expected unencodable edit to be rejected, got %v", err)
	}
	edit.NewText = "新的"
	if _, err := mgr.Edit(root, edit); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	want := []byte("/* \xd7\xa2\xca\xcd */\r\n\xd0\xc2\xb5\xc4\r\n")
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("raw edit = %x, %v, want %x", got, err, want)
	}
}

func TestDetectGB18030AndUnknown(t *testing.T) {
	text, format := DetectAndDecode([]byte("\x94\x39\xfc\x36\n"))
	if text != "😀\n" || format.Encoding != "gb18030" {
		t.Fatalf("GB18030: %q %+v", text, format)
	}
	text, format = DetectAndDecode([]byte("trailing lead byte: \x81"))
	if text != "" || format.Encoding != "unknown" {
		t.Fatalf("malformed input: %q %+v", text, format)
	}
}

func TestLatin1EncodingOverrideReadAndEdit(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "latin.txt")
	if err := os.WriteFile(file, []byte("Gr\xf6\xdfe \xfcber\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(nil)
	read, err := mgr.Read(root, protocol.FSReadParams{Path: "latin.txt", Encoding: "iso-8859-1"})
	if err != nil || read.Encoding != "iso-8859-1" || read.Content != "Größe über" {
		t.Fatalf("read Latin-1: %+v, %v", read, err)
	}
	if _, err := mgr.Edit(root, protocol.FSEditParams{
		Path: "latin.txt", ExpectedHash: read.SHA256, Encoding: "iso-8859-1", OldText: "über", NewText: "für",
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "Gr\xf6\xdfe f\xfcr\r\n" {
		t.Fatalf("edited Latin-1: %x, %v", got, err)
	}
}
