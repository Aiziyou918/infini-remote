package transport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// WriteHandshake emits the single-line handshake banner onto stdout before yamux takes over.
func WriteHandshake(w io.Writer, meta protocol.HandshakeMeta) error {
	if meta.ProtocolVersion == 0 {
		meta.ProtocolVersion = protocol.ProtocolVersion
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal handshake meta: %w", err)
	}
	line := append([]byte(protocol.HandshakePrefix), payload...)
	line = append(line, '\n')
	_, err = w.Write(line)
	return err
}

// ReadHandshake scans incoming bytes for the handshake line within bounded noise bytes and timeout.
// It returns the buffered reader retaining any protocol bytes that arrived immediately after '\n'.
func ReadHandshake(r io.Reader, maxNoiseBytes int, timeout time.Duration) (*protocol.HandshakeMeta, *bufio.Reader, error) {
	if maxNoiseBytes <= 0 {
		maxNoiseBytes = protocol.DefaultMaxHandshakeNoiseBytes
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	type result struct {
		meta *protocol.HandshakeMeta
		br   *bufio.Reader
		err  error
	}
	ch := make(chan result, 1)

	go func() {
		br := bufio.NewReaderSize(r, 16*1024)
		scanned := 0
		var lineBuf bytes.Buffer
		for {
			b, err := br.ReadByte()
			if err != nil {
				ch <- result{err: fmt.Errorf("read handshake: %w (after %d noise bytes)", err, scanned)}
				return
			}
			scanned++
			if scanned > maxNoiseBytes {
				ch <- result{err: fmt.Errorf("handshake banner not found within %d bytes of stdout noise", maxNoiseBytes)}
				return
			}
			if b != '\n' {
				lineBuf.WriteByte(b)
				continue
			}
			line := strings.TrimSuffix(lineBuf.String(), "\r")
			lineBuf.Reset()

			idx := strings.Index(line, protocol.HandshakePrefix)
			if idx < 0 {
				continue
			}
			jsonPart := strings.TrimSpace(line[idx+len(protocol.HandshakePrefix):])
			var meta protocol.HandshakeMeta
			if uerr := json.Unmarshal([]byte(jsonPart), &meta); uerr != nil {
				ch <- result{err: fmt.Errorf("invalid handshake JSON: %w", uerr)}
				return
			}
			if meta.ProtocolVersion != protocol.ProtocolVersion {
				ch <- result{
					err: protocol.NewError(
						protocol.ErrVersionMismatch,
						false,
						protocol.SideEffectNone,
						fmt.Sprintf("protocol version mismatch: remote=%d local=%d", meta.ProtocolVersion, protocol.ProtocolVersion),
						"Upgrade rw or allow rw to bootstrap a matching rwd binary.",
						map[string]any{"remote_version": meta.ProtocolVersion, "local_version": protocol.ProtocolVersion},
					),
				}
				return
			}
			ch <- result{meta: &meta, br: br}
			return
		}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.meta, res.br, res.err
	case <-timer.C:
		return nil, nil, fmt.Errorf("handshake timed out after %s", timeout)
	}
}
