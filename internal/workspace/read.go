package workspace

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

type readEncoding struct {
	name  string
	bom   []byte
	codec encoding.Encoding
}

// Read scans the file for its raw hash and text metadata while keeping only the requested page.
func (m *Manager) Read(wsRoot string, params protocol.FSReadParams) (*protocol.FSReadResult, error) {
	return m.ReadContext(context.Background(), wsRoot, params)
}

func (m *Manager) ReadContext(ctx context.Context, wsRoot string, params protocol.FSReadParams) (*protocol.FSReadResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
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
	file, _, err := openWorkspaceFile(root, rel)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	stop := context.AfterFunc(ctx, func() { _ = file.Close() })
	defer stop()

	var sample [8195]byte
	n, err := file.ReadAt(sample[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, mapWorkspaceErr(err, "read "+rel)
	}
	encodings, binary, err := readEncodings(sample[:n], params.Encoding)
	if err != nil {
		return nil, err
	}
	result := protocol.FSReadResult{Path: rel, Encoding: "unknown", EOL: "none", IsBinary: binary}
	if binary {
		result.Encoding = "binary"
	}
	for _, candidate := range encodings {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return nil, mapWorkspaceErr(err, "seek "+rel)
		}
		page, valid, err := scanTextPage(file, candidate, params)
		if err != nil {
			return nil, mapWorkspaceErr(err, "read "+rel)
		}
		result.SHA256, result.Size = page.SHA256, page.Size
		if valid {
			page.Path = rel
			return page, nil
		}
	}
	if len(encodings) == 0 {
		result.SHA256, err = sha256Reader(file)
		if err == nil {
			result.Size, err = file.Seek(0, io.SeekCurrent)
		}
		if err != nil {
			return nil, mapWorkspaceErr(err, "read "+rel)
		}
	}
	return &result, nil
}

func readEncodings(sample []byte, requested string) ([]readEncoding, bool, error) {
	name := strings.ToLower(strings.TrimSpace(requested))
	if name == "latin1" {
		name = "iso-8859-1"
	}
	switch name {
	case "utf-8", "utf-8-bom", "utf-16le-bom":
		candidates, binary, _ := readEncodings(sample, "auto")
		if len(candidates) == 0 || candidates[0].name != name {
			return nil, binary, nil
		}
		return candidates[:1], false, nil
	}
	if name != "" && name != "auto" {
		codec := legacyEncoding(name)
		if codec == nil {
			return nil, false, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
				"unsupported text encoding: "+requested, textEncodingHint, nil)
		}
		if isLikelyBinary(sample) {
			return nil, true, nil
		}
		return []readEncoding{{name: name, codec: codec}}, false, nil
	}
	if len(sample) >= 2 && string(sample[:2]) == "\xff\xfe" {
		return []readEncoding{{name: "utf-16le-bom", bom: []byte{0xff, 0xfe}, codec: unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM)}}, false, nil
	}
	if len(sample) >= 3 && string(sample[:3]) == "\xef\xbb\xbf" {
		if isLikelyBinary(sample[3:]) {
			return nil, true, nil
		}
		return []readEncoding{{name: "utf-8-bom", bom: []byte{0xef, 0xbb, 0xbf}}}, false, nil
	}
	if isLikelyBinary(sample) {
		return nil, true, nil
	}
	return []readEncoding{{name: "utf-8"}, {name: "gbk", codec: legacyEncoding("gbk")}, {name: "gb18030", codec: legacyEncoding("gb18030")}}, false, nil
}

func scanTextPage(file *os.File, format readEncoding, params protocol.FSReadParams) (*protocol.FSReadResult, bool, error) {
	digest := sha256.New()
	input := io.TeeReader(file, digest)
	if _, err := io.CopyN(io.Discard, input, int64(len(format.bom))); err != nil {
		return nil, false, err
	}
	roundTrip := sha256.New()
	var reencode *transform.Writer
	var encoded *bufio.Writer
	if format.codec != nil {
		input = transform.NewReader(input, format.codec.NewDecoder())
		_, _ = roundTrip.Write(format.bom)
		reencode = transform.NewWriter(roundTrip, format.codec.NewEncoder())
		encoded = bufio.NewWriter(reencode)
	}
	reader := bufio.NewReader(input)
	page := textPage{start: max(1, params.Offset), limit: params.Limit, maxBytes: params.MaxBytes}
	page.end = page.start - 1
	if page.limit <= 0 {
		page.limit = DefaultReadLimit
	}
	if page.maxBytes <= 0 {
		page.maxBytes = DefaultReadMaxBytes
	}
	page.maxBytes = min(page.maxBytes, 1<<20)

	valid := true
	for {
		r, size, err := reader.ReadRune()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, err
		}
		if r == utf8.RuneError && size == 1 {
			valid = false
		}
		if encoded != nil && valid {
			_, err := encoded.WriteRune(r)
			valid = err == nil
		}
		page.addRune(r)
	}
	if encoded != nil {
		flushErr := encoded.Flush()
		closeErr := reencode.Close()
		valid = valid && flushErr == nil && closeErr == nil &&
			hex.EncodeToString(roundTrip.Sum(nil)) == hex.EncodeToString(digest.Sum(nil))
	}
	size, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, false, err
	}
	if page.lineStarted {
		page.finishLine()
	}
	if page.pendingCR {
		page.newlines |= eolCR
	}
	return &protocol.FSReadResult{
		SHA256: hex.EncodeToString(digest.Sum(nil)), Size: size, Encoding: format.name, EOL: page.eol(),
		TotalLines: page.total, StartLine: page.start, EndLine: page.end,
		Content: page.content.String(), Truncated: page.start <= page.total && page.end < page.total || page.truncated,
	}, valid, nil
}

const (
	eolCRLF = 1 << iota
	eolLF
	eolCR
)

type textPage struct {
	start, limit, maxBytes                          int
	total, end, newlines                            int
	line, content                                   strings.Builder
	lineStarted, lineOverflow, pendingCR, truncated bool
}

func (p *textPage) addRune(r rune) {
	if p.pendingCR {
		p.pendingCR = false
		if r == '\n' {
			p.newlines |= eolCRLF
			return
		}
		p.newlines |= eolCR
	}
	switch r {
	case '\n':
		p.newlines |= eolLF
		p.finishLine()
	case '\r':
		p.pendingCR = true
		p.finishLine()
	default:
		p.lineStarted = true
		if p.total >= p.start-1 && p.total-(p.start-1) < p.limit && !p.truncated && !p.lineOverflow {
			if p.line.Len()+utf8.RuneLen(r) > p.maxBytes {
				p.lineOverflow = true
			} else {
				p.line.WriteRune(r)
			}
		}
	}
}

func (p *textPage) finishLine() {
	p.total++
	p.lineStarted = false
	if p.total < p.start || p.total-p.start >= p.limit || p.truncated {
		return
	}
	line := p.line.String()
	if p.total > p.start {
		line = "\n" + line
	}
	if p.lineOverflow || p.content.Len()+len(line) > p.maxBytes {
		p.truncated = true
		if p.end < p.start {
			cut, _ := TruncateUTF8Bytes(line, p.maxBytes)
			p.content.WriteString(cut)
			p.end = p.total
		}
	} else {
		p.content.WriteString(line)
		p.end = p.total
	}
	p.line.Reset()
	p.lineOverflow = false
}

func (p *textPage) eol() string {
	switch p.newlines {
	case 0:
		return "none"
	case eolCRLF:
		return "crlf"
	case eolCR:
		return "cr"
	case eolLF:
		return "lf"
	default:
		return "mixed"
	}
}
