package transport

import (
	"context"
	"fmt"
	"io"
	"net"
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
	wg         sync.WaitGroup
}

// StartPortForward binds listenAddr locally and forwards each TCP connection through session to remoteAddr.
func StartPortForward(ctx context.Context, session *ClientSession, listenAddr, remoteAddr string) (*PortForwarder, error) {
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
	}

	pf.wg.Add(1)
	go func() {
		defer pf.wg.Done()
		go func() {
			<-fctx.Done()
			_ = ln.Close()
		}()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			pf.wg.Add(1)
			go func(c net.Conn) {
				defer pf.wg.Done()
				defer c.Close()
				stream, _, serr := session.OpenDataStream(protocol.StreamHeader{
					Type:   protocol.StreamPortForward,
					Target: remoteAddr,
				})
				if serr != nil {
					return
				}
				defer stream.Close()

				done := make(chan struct{})
				go func() {
					select {
					case <-fctx.Done():
						_ = c.SetDeadline(time.Now())
						_ = c.Close()
						_ = stream.SetDeadline(time.Now())
						_ = stream.Close()
					case <-done:
					}
				}()

				var copyWG sync.WaitGroup
				copyWG.Add(2)
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(stream, c)
					_ = stream.SetDeadline(time.Now())
					_ = stream.Close()
				}()
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(c, stream)
					_ = c.SetDeadline(time.Now())
					_ = c.Close()
				}()
				copyWG.Wait()
				close(done)
			}(conn)
		}
	}()
	return pf, nil
}

func (pf *PortForwarder) Close() error {
	pf.cancel()
	err := pf.ln.Close()
	pf.wg.Wait()
	return err
}
