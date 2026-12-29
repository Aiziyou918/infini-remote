package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// YamuxConfig returns a clean yamux config with flow control, keepalives, and quiet logging.
func YamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.MaxStreamWindowSize = 512 * 1024
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = 15 * time.Second
	cfg.ConnectionWriteTimeout = 30 * time.Second
	return cfg
}

// WriteStreamHeader writes a single newline-delimited JSON StreamHeader onto a yamux stream.
func WriteStreamHeader(w io.Writer, hdr protocol.StreamHeader) error {
	raw, err := json.Marshal(hdr)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = w.Write(raw)
	return err
}

// ReadStreamHeader reads the leading newline-delimited JSON StreamHeader from a yamux stream.
func ReadStreamHeader(br *bufio.Reader) (protocol.StreamHeader, error) {
	line, err := br.ReadBytes('\n')
	if err != nil {
		return protocol.StreamHeader{}, err
	}
	var hdr protocol.StreamHeader
	if err := json.Unmarshal(line, &hdr); err != nil {
		return protocol.StreamHeader{}, fmt.Errorf("invalid stream header: %w", err)
	}
	return hdr, nil
}

// WriteStreamAck writes a single newline-delimited JSON StreamAck onto a yamux stream.
func WriteStreamAck(w io.Writer, ack protocol.StreamAck) error {
	raw, err := json.Marshal(ack)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = w.Write(raw)
	return err
}

// ReadStreamAck reads a single newline-delimited JSON StreamAck from a yamux stream.
func ReadStreamAck(br *bufio.Reader) (protocol.StreamAck, error) {
	line, err := br.ReadBytes('\n')
	if err != nil {
		return protocol.StreamAck{}, err
	}
	var ack protocol.StreamAck
	if err := json.Unmarshal(line, &ack); err != nil {
		return protocol.StreamAck{}, fmt.Errorf("invalid stream ack: %w", err)
	}
	return ack, nil
}

// ClientSession multiplexes JSON-RPC control calls and independent binary streams over a single yamux session.
type ClientSession struct {
	Meta *protocol.HandshakeMeta
	// ServeBinaryMismatch is populated only for explicitly allowed maintenance sessions.
	ServeBinaryMismatch *protocol.RPCError
	session             *yamux.Session

	ctrlStream netOrYamuxStream
	ctrlWmu    sync.Mutex
	ctrlEnc    *json.Encoder

	nextID  atomic.Uint64
	pendMu  sync.Mutex
	pending map[string]chan *protocol.RPCResponse
	closed  chan struct{}
	closeMu sync.Once
}

type netOrYamuxStream interface {
	io.ReadWriteCloser
}

// NewClientSession opens a yamux client session and establishes stream 1 as the JSON-RPC control stream.
func NewClientSession(rwc io.ReadWriteCloser, meta *protocol.HandshakeMeta) (*ClientSession, error) {
	sess, err := yamux.Client(rwc, YamuxConfig())
	if err != nil {
		return nil, fmt.Errorf("yamux client: %w", err)
	}
	ctrl, err := sess.OpenStream()
	if err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("open control stream: %w", err)
	}
	if err := WriteStreamHeader(ctrl, protocol.StreamHeader{Type: protocol.StreamControl}); err != nil {
		_ = ctrl.Close()
		_ = sess.Close()
		return nil, fmt.Errorf("write control header: %w", err)
	}
	br := bufio.NewReaderSize(ctrl, 64*1024)
	ack, err := ReadStreamAck(br)
	if err != nil || !ack.OK {
		_ = ctrl.Close()
		_ = sess.Close()
		if ack.Error != nil {
			return nil, ack.Error
		}
		return nil, fmt.Errorf("control stream ack failed: %v", err)
	}

	cs := &ClientSession{
		Meta:       meta,
		session:    sess,
		ctrlStream: ctrl,
		ctrlEnc:    json.NewEncoder(ctrl),
		pending:    make(map[string]chan *protocol.RPCResponse),
		closed:     make(chan struct{}),
	}
	go cs.readControlLoop(br)
	return cs, nil
}

func (c *ClientSession) readControlLoop(br *bufio.Reader) {
	defer c.Close()
	dec := json.NewDecoder(br)
	for {
		var resp protocol.RPCResponse
		if err := dec.Decode(&resp); err != nil {
			return
		}
		key := string(resp.ID)
		c.pendMu.Lock()
		ch, ok := c.pending[key]
		if ok {
			delete(c.pending, key)
		}
		c.pendMu.Unlock()
		if ok {
			ch <- &resp
		}
	}
}

const cancelRequest = "$/cancelRequest"

type cancelParams struct {
	ID json.RawMessage `json:"id"`
}

// Use the same stream as the original request so cancellation cannot overtake
// it. The notification has no response ID, including on older servers that
// report it as an unknown method. A busy writer must not delay the caller.
func (c *ClientSession) cancelGUIRequest(id json.RawMessage) {
	params, _ := json.Marshal(cancelParams{ID: id})
	c.ctrlWmu.Lock()
	defer c.ctrlWmu.Unlock()
	select {
	case <-c.closed:
		return
	default:
	}
	_ = c.ctrlEnc.Encode(protocol.RPCRequest{JSONRPC: "2.0", Method: cancelRequest, Params: params})
}

// Call invokes a JSON-RPC method over the multiplexed control stream.
func (c *ClientSession) Call(ctx context.Context, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Older Windows servers silently ignore the desktop selector and may
	// inject input on the console. Require a positive handshake before GUI use.
	if strings.HasPrefix(method, "gui.") && c.Meta != nil && c.Meta.OS == "windows" && !c.Meta.WindowsBackgroundGUI &&
		method != "gui.use_end" && method != "gui.lease_release" && method != "gui.status" {
		return protocol.NewError(protocol.ErrVersionMismatch, false, protocol.SideEffectNone,
			"Windows rwd does not support background GUI routing", "Update and restart rwd before desktop work.", nil)
	}
	idNum := c.nextID.Add(1)
	idRaw := json.RawMessage(fmt.Sprintf("%d", idNum))
	idKey := string(idRaw)

	var paramsRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		paramsRaw = b
	}

	respCh := make(chan *protocol.RPCResponse, 1)
	c.pendMu.Lock()
	select {
	case <-c.closed:
		c.pendMu.Unlock()
		return errors.New("session closed")
	default:
	}
	c.pending[idKey] = respCh
	c.pendMu.Unlock()

	defer func() {
		c.pendMu.Lock()
		delete(c.pending, idKey)
		c.pendMu.Unlock()
	}()

	c.ctrlWmu.Lock()
	if err := ctx.Err(); err != nil {
		c.ctrlWmu.Unlock()
		return err
	}
	werr := c.ctrlEnc.Encode(protocol.RPCRequest{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	})
	c.ctrlWmu.Unlock()
	if werr != nil {
		return fmt.Errorf("send rpc %s: %w", method, werr)
	}

	select {
	case resp := <-respCh:
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode rpc %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		if strings.HasPrefix(method, "gui.") {
			go c.cancelGUIRequest(idRaw)
		}
		return ctx.Err()
	case <-c.closed:
		return errors.New("connection closed while waiting for rpc response")
	}
}

// OpenDataStream opens a dedicated yamux binary stream with header/ack handshake.
func (c *ClientSession) OpenDataStream(hdr protocol.StreamHeader) (*BufferedRWC, protocol.StreamAck, error) {
	return c.OpenDataStreamContext(context.Background(), hdr)
}

// OpenDataStreamContext binds the stream handshake and I/O to ctx.
func (c *ClientSession) OpenDataStreamContext(ctx context.Context, hdr protocol.StreamHeader) (*BufferedRWC, protocol.StreamAck, error) {
	if err := ctx.Err(); err != nil {
		return nil, protocol.StreamAck{}, err
	}
	stream, err := c.session.OpenStream()
	if err != nil {
		return nil, protocol.StreamAck{}, err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = stream.SetDeadline(time.Now())
		_ = stream.Close()
	})
	data := &BufferedRWC{BR: bufio.NewReaderSize(stream, 64*1024), W: stream, Closer: stream, stop: stop}
	if err := WriteStreamHeader(stream, hdr); err != nil {
		_ = data.Close()
		return nil, protocol.StreamAck{}, err
	}
	ack, err := ReadStreamAck(data.BR)
	if err != nil {
		_ = data.Close()
		return nil, protocol.StreamAck{}, err
	}
	if !ack.OK {
		_ = data.Close()
		if ack.Error != nil {
			return nil, ack, ack.Error
		}
		return nil, ack, fmt.Errorf("stream %s rejected", hdr.Type)
	}
	return data, ack, nil
}

func (c *ClientSession) IsClosed() bool {
	return c.session.IsClosed()
}

// Done is closed when the control connection ends.
func (c *ClientSession) Done() <-chan struct{} {
	return c.closed
}

func (c *ClientSession) Close() error {
	var err error
	c.closeMu.Do(func() {
		close(c.closed)
		if c.ctrlStream != nil {
			_ = c.ctrlStream.Close()
		}
		if c.session != nil {
			err = c.session.Close()
		}
	})
	return err
}

// RPCHandler handles a single JSON-RPC call.
type RPCHandler func(ctx context.Context, method string, params json.RawMessage) (any, error)

// DataStreamHandler handles non-control yamux streams (upload, download, port_forward, gui_image, etc.).
type DataStreamHandler func(ctx context.Context, hdr protocol.StreamHeader, stream *BufferedRWC)

// ServeYamux accepts all streams on a server-side yamux session until the transport closes or ctx cancels.
func ServeYamux(ctx context.Context, rwc io.ReadWriteCloser, rpcHandler RPCHandler, streamHandler DataStreamHandler) error {
	sess, err := yamux.Server(rwc, YamuxConfig())
	if err != nil {
		return fmt.Errorf("yamux server: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	var active sync.WaitGroup
	defer func() {
		stop()
		cancel()
		_ = sess.Close()
		active.Wait()
	}()

	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, io.EOF) || errors.Is(err, yamux.ErrSessionShutdown) {
				return nil
			}
			return err
		}
		active.Go(func() { handleServerStream(ctx, stream, rpcHandler, streamHandler) })
	}
}

func handleServerStream(ctx context.Context, stream *yamux.Stream, rpcHandler RPCHandler, streamHandler DataStreamHandler) {
	defer stream.Close()
	br := bufio.NewReaderSize(stream, 64*1024)
	hdr, err := ReadStreamHeader(br)
	if err != nil {
		return
	}
	if hdr.Type == protocol.StreamControl {
		if err := WriteStreamAck(stream, protocol.StreamAck{OK: true}); err != nil {
			return
		}
		serveControlStream(ctx, br, stream, rpcHandler)
		return
	}
	if streamHandler == nil {
		_ = WriteStreamAck(stream, protocol.StreamAck{
			OK:    false,
			Error: protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone, "stream handler unavailable", "", nil),
		})
		return
	}
	streamHandler(ctx, hdr, &BufferedRWC{BR: br, W: stream, Closer: stream})
}

func serveControlStream(ctx context.Context, br *bufio.Reader, w io.Writer, handler RPCHandler) {
	dec := json.NewDecoder(br)
	enc := json.NewEncoder(w)
	var wmu sync.Mutex

	// IDs are local to this control stream. Detached jobs and other non-GUI
	// operations retain the original session context and lifetime.
	type guiCall struct{ cancel context.CancelFunc }
	var running sync.Map // JSON-RPC ID -> *guiCall
	var wg sync.WaitGroup
	for {
		var req protocol.RPCRequest
		if err := dec.Decode(&req); err != nil {
			break
		}
		if req.Method == cancelRequest && len(req.ID) == 0 {
			var p cancelParams
			if json.Unmarshal(req.Params, &p) == nil {
				if call, ok := running.Load(string(p.ID)); ok {
					call.(*guiCall).cancel()
				}
			}
			continue
		}
		callCtx := ctx
		var call *guiCall
		if len(req.ID) != 0 && strings.HasPrefix(req.Method, "gui.") {
			// Register before decoding the next frame, even if the handler's
			// goroutine has not yet been scheduled.
			call = &guiCall{}
			callCtx, call.cancel = context.WithCancel(ctx)
			running.Store(string(req.ID), call)
		}
		wg.Add(1)
		go func(r protocol.RPCRequest) {
			defer wg.Done()
			res, err := handler(callCtx, r.Method, r.Params)
			if call != nil {
				running.CompareAndDelete(string(r.ID), call)
				call.cancel()
			}
			resp := protocol.RPCResponse{
				JSONRPC: "2.0",
				ID:      r.ID,
			}
			if err != nil {
				var rpcErr *protocol.RPCError
				if errors.As(err, &rpcErr) {
					resp.Error = rpcErr
				} else {
					resp.Error = protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectUnknown, err.Error(), "", nil)
				}
			} else if res != nil {
				raw, merr := json.Marshal(res)
				if merr != nil {
					resp.Error = protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectUnknown, merr.Error(), "", nil)
				} else {
					resp.Result = raw
				}
			}
			wmu.Lock()
			_ = enc.Encode(resp)
			wmu.Unlock()
		}(req)
	}
	running.Range(func(_, value any) bool {
		value.(*guiCall).cancel()
		return true
	})
	wg.Wait()
}
