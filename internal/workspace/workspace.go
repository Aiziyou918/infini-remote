package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
)

const (
	DefaultReadLimit      = 200
	DefaultReadMaxBytes   = 64 * 1024
	DefaultMaxMatches     = 100
	DefaultMaxGlob        = 500
	ConflictContextRadius = 9 // ~19 lines total (9 before + target + 9 after)
	ConflictMaxBytes      = 4096
)

// Manager executes bounded file operations against authorized workspace roots.
type Manager struct {
	committer platform.FileCommitter
}

func NewManager(committer platform.FileCommitter) *Manager {
	if committer == nil {
		committer = platform.NewFileCommitter()
	}
	return &Manager{committer: committer}
}

func openBoundedRoot(wsRoot string) (*os.Root, string, error) {
	absRoot, err := filepath.Abs(wsRoot)
	if err != nil {
		return nil, "", protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, fmt.Sprintf("resolve workspace root: %v", err), "", nil)
	}
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("workspace root not found: %s", absRoot), "", nil)
		}
		return nil, "", protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, fmt.Sprintf("open workspace root: %v", err), "", nil)
	}
	return root, absRoot, nil
}

func openWorkspaceFile(root *os.Root, relPath string) (*os.File, os.FileInfo, error) {
	rel, err := platform.ValidateRelPath(relPath)
	if err != nil {
		return nil, nil, protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, err.Error(), "Use a relative path strictly inside the workspace root.", nil)
	}
	lst, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, mapWorkspaceErr(err, "stat "+rel)
	}
	if lst.Mode()&os.ModeSymlink != 0 {
		// Validate target still stays inside root by using root.Stat (os.Root rejects escaping symlinks).
		st, serr := root.Stat(rel)
		if serr != nil {
			return nil, nil, mapWorkspaceErr(serr, "stat symlink "+rel)
		}
		lst = st
	}
	if !lst.Mode().IsRegular() {
		return nil, nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, fmt.Sprintf("%s is not a regular file", rel), "", nil)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, mapWorkspaceErr(err, "open "+rel)
	}
	return f, lst, nil
}

func readBoundedBytes(root *os.Root, rel string) ([]byte, os.FileInfo, error) {
	f, st, err := openWorkspaceFile(root, rel)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	const maxEditBytes = 32 << 20
	if st.Size() <= maxEditBytes {
		data, err := io.ReadAll(io.LimitReader(f, maxEditBytes+1))
		if err != nil {
			return nil, nil, mapWorkspaceErr(err, "read "+rel)
		}
		if len(data) <= maxEditBytes {
			return data, st, nil
		}
	}
	return nil, nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
		"file exceeds the 32 MiB text-edit limit", "Use a verified file transfer for whole-file replacement.", nil)
}

func mapWorkspaceErr(err error, op string) *protocol.RPCError {
	if err == nil {
		return nil
	}
	var re *protocol.RPCError
	if errors.As(err, &re) {
		return re
	}
	if errors.Is(err, os.ErrNotExist) {
		return protocol.NewError(protocol.ErrNotFound, false, protocol.SideEffectNone, fmt.Sprintf("%s: %v", op, err), "", nil)
	}
	if errors.Is(err, os.ErrPermission) {
		return protocol.NewError(protocol.ErrPermissionDenied, false, protocol.SideEffectNone, fmt.Sprintf("%s: %v", op, err), "", nil)
	}
	msg := err.Error()
	if strings.Contains(msg, "escapes from parent") || strings.Contains(msg, "outside") {
		return protocol.NewError(protocol.ErrOutsideWorkspace, false, protocol.SideEffectNone, fmt.Sprintf("%s: %v", op, err), "Path or symlink escapes workspace root.", nil)
	}
	return protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, fmt.Sprintf("%s: %v", op, err), "", nil)
}

// TextFormat captures encoding, BOM, and line-ending conventions to preserve across edits.
type TextFormat struct {
	Encoding string // utf-8, utf-8-bom, utf-16le-bom, gbk, gb18030, binary, unknown
	EOL      string // lf, crlf, cr, mixed, none
	IsBinary bool
}

func DetectAndDecode(raw []byte) (string, TextFormat) {
	unknown := TextFormat{Encoding: "unknown", EOL: "none"}
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		text := decodeUTF16LE(raw[2:])
		format := TextFormat{Encoding: "utf-16le-bom", EOL: detectEOL(text)}
		encoded, _ := EncodeText(text, format)
		if !bytes.Equal(raw, encoded) {
			return "", unknown
		}
		return text, format
	}
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		body := raw[3:]
		if isLikelyBinary(body) {
			return "", TextFormat{Encoding: "binary", EOL: "none", IsBinary: true}
		}
		if !utf8.Valid(body) {
			return "", unknown
		}
		text := string(body)
		return text, TextFormat{Encoding: "utf-8-bom", EOL: detectEOL(text)}
	}
	if isLikelyBinary(raw) {
		return "", TextFormat{Encoding: "binary", EOL: "none", IsBinary: true}
	}
	if utf8.Valid(raw) {
		text := string(raw)
		return text, TextFormat{Encoding: "utf-8", EOL: detectEOL(text)}
	}
	for _, name := range []string{"gbk", "gb18030"} {
		if text, ok := decodeLegacyText(raw, legacyEncoding(name)); ok {
			return text, TextFormat{Encoding: name, EOL: detectEOL(text)}
		}
	}
	return "", unknown
}

func legacyEncoding(name string) encoding.Encoding {
	switch name {
	case "gbk":
		return simplifiedchinese.GBK
	case "gb18030":
		return simplifiedchinese.GB18030
	case "iso-8859-1":
		return charmap.ISO8859_1
	case "windows-1252":
		return charmap.Windows1252
	default:
		return nil
	}
}

func decodeLegacyText(raw []byte, codec encoding.Encoding) (string, bool) {
	text, err := codec.NewDecoder().Bytes(raw)
	if err != nil {
		return "", false
	}
	// Reject replacement characters or byte aliases that lose information during decoding.
	roundTrip, err := codec.NewEncoder().Bytes(text)
	return string(text), err == nil && bytes.Equal(roundTrip, raw)
}

const textEncodingHint = "Use auto, utf-8, utf-8-bom, utf-16le-bom, gbk, gb18030, iso-8859-1, or windows-1252."

func decodeFileText(raw []byte, requested string) (string, TextFormat, error) {
	name := strings.ToLower(strings.TrimSpace(requested))
	if name == "" || name == "auto" {
		text, format := DetectAndDecode(raw)
		return text, format, nil
	}
	if name == "latin1" {
		name = "iso-8859-1"
	}
	switch name {
	case "utf-8", "utf-8-bom", "utf-16le-bom":
		text, format := DetectAndDecode(raw)
		if format.Encoding == name || format.IsBinary {
			return text, format, nil
		}
		return "", TextFormat{Encoding: "unknown", EOL: "none"}, nil
	}
	codec := legacyEncoding(name)
	if codec == nil {
		return "", TextFormat{}, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
			"unsupported text encoding: "+requested, textEncodingHint, nil)
	}
	if isLikelyBinary(raw) {
		return "", TextFormat{Encoding: "binary", EOL: "none", IsBinary: true}, nil
	}
	if text, ok := decodeLegacyText(raw, codec); ok {
		return text, TextFormat{Encoding: name, EOL: detectEOL(text)}, nil
	}
	return "", TextFormat{Encoding: "unknown", EOL: "none"}, nil
}

func EncodeText(text string, format TextFormat) ([]byte, error) {
	switch format.Encoding {
	case "utf-8-bom":
		out := make([]byte, 3+len(text))
		out[0], out[1], out[2] = 0xEF, 0xBB, 0xBF
		copy(out[3:], text)
		return out, nil
	case "utf-16le-bom":
		u16 := utf16.Encode([]rune(text))
		out := make([]byte, 2+len(u16)*2)
		out[0], out[1] = 0xFF, 0xFE
		for i, v := range u16 {
			binary.LittleEndian.PutUint16(out[2+i*2:], v)
		}
		return out, nil
	case "gbk", "gb18030", "iso-8859-1", "windows-1252":
		return legacyEncoding(format.Encoding).NewEncoder().Bytes([]byte(text))
	default:
		return []byte(text), nil
	}
}

func decodeUTF16LE(b []byte) string {
	n := len(b) / 2
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return string(utf16.Decode(u16))
}

func isLikelyBinary(b []byte) bool {
	sample := b
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	return bytes.IndexByte(sample, 0) >= 0
}

func detectEOL(s string) string {
	var crlf, lf, cr int
	for i := 0; i < len(s); i++ {
		if s[i] == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				crlf++
				i++
			} else {
				cr++
			}
		} else if s[i] == '\n' {
			lf++
		}
	}
	kinds := 0
	if crlf > 0 {
		kinds++
	}
	if lf > 0 {
		kinds++
	}
	if cr > 0 {
		kinds++
	}
	if kinds == 0 {
		return "none"
	}
	if kinds > 1 {
		return "mixed"
	}
	if crlf > 0 {
		return "crlf"
	}
	if cr > 0 {
		return "cr"
	}
	return "lf"
}

func applyEOLStyle(s string, eol string) string {
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	switch eol {
	case "crlf":
		return strings.ReplaceAll(norm, "\n", "\r\n")
	case "cr":
		return strings.ReplaceAll(norm, "\n", "\r")
	default:
		return norm
	}
}

// TruncateUTF8Bytes truncates s to at most maxBytes on a valid UTF-8 rune boundary.
func TruncateUTF8Bytes(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end], true
}

func sha256Reader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
