package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// PortForwarder tunnels local TCP connections over independent yamux streams to a remote target address.
type PortForwarder struct {
	ListenAddr string
	RemoteAddr string
	ln         net.Listener
	cancel     context.CancelFunc
	done       <-chan struct{}
	wg         sync.WaitGroup
}

// StartPortForward binds listenAddr locally and forwards each TCP connection through session to remoteAddr.
func StartPortForward(ctx context.Context, session *ClientSession, listenAddr, remoteAddr string) (*PortForwarder, error) {
	remoteAddr, err := LoopbackEndpoint(remoteAddr)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen local forward %s: %w", listenAddr, err)
	}
	fctx, cancel := context.WithCancel(ctx)
	pf := &PortForwarder{
		ListenAddr: ln.Addr().String(),
		RemoteAddr: remoteAddr,
		ln:         ln,
		cancel:     cancel,
		done:       fctx.Done(),
	}

	context.AfterFunc(fctx, func() { _ = ln.Close() })
	pf.wg.Go(func() {
		select {
		case <-session.Done():
			cancel()
		case <-fctx.Done():
		}
	})
	pf.wg.Go(func() {
		defer cancel()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			pf.wg.Go(func() {
				defer conn.Close()
				stream, _, err := session.OpenDataStreamContext(fctx, protocol.StreamHeader{
					Type:   protocol.StreamPortForward,
					Target: remoteAddr,
				})
				if err != nil {
					return
				}
				defer stream.Close()
				ProxyTCPStream(fctx, conn.(*net.TCPConn), stream)
			})
		}
	})
	return pf, nil
}

// LoopbackEndpoint validates a TCP endpoint and resolves localhost without DNS.
func LoopbackEndpoint(endpoint string) (string, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err == nil {
		if strings.EqualFold(host, "localhost") {
			return net.JoinHostPort("127.0.0.1", port), nil
		}
		if addr, err := netip.ParseAddr(host); err == nil && addr.Unmap().IsLoopback() {
			return endpoint, nil
		}
	}
	return "", errors.New("expected a loopback host and port")
}

func (pf *PortForwarder) Done() <-chan struct{} { return pf.done }

func (pf *PortForwarder) Close() error {
	pf.cancel()
	err := pf.ln.Close()
	pf.wg.Wait()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// ProxyTCPStream preserves half-close in both directions. Yamux stream Close
// sends FIN and continues accepting reads until the peer closes its write side.
func ProxyTCPStream(ctx context.Context, conn *net.TCPConn, stream *BufferedRWC) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
		_ = stream.SetDeadline(time.Now())
	})
	defer stop()

	var active sync.WaitGroup
	active.Go(func() {
		if _, err := io.Copy(stream, conn); err != nil {
			cancel()
			return
		}
		_ = stream.Closer.Close()
	})
	if _, err := io.Copy(conn, stream); err != nil {
		cancel()
	} else {
		_ = conn.CloseWrite()
	}
	active.Wait()
}
