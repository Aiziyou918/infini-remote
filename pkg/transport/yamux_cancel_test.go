package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestGUICancellationOnlyStopsMatchingHandler(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	clientSide, serverSide := net.Pipe()
	defer clientSide.Close()
	defer serverSide.Close()
	sibling := make(chan context.Context, 1)
	release := make(chan struct{})
	target := make(chan context.Context, 1)
	go ServeYamux(ctx, serverSide, func(call context.Context, method string, params json.RawMessage) (any, error) {
		switch string(params) {
		case `"sibling"`:
			sibling <- call
			select {
			case <-release:
				return "finished", nil
			case <-call.Done():
				return nil, call.Err()
			}
		case `"target"`:
			target <- call
			<-call.Done()
			return nil, call.Err()
		}
		return method, nil
	}, nil)
	c, err := NewClientSession(clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	siblingDone := make(chan error, 1)
	var result string
	go func() { siblingDone <- c.Call(ctx, "gui.wait", "sibling", &result) }()
	var siblingCtx context.Context
	select {
	case siblingCtx = <-sibling:
	case <-ctx.Done():
		t.Fatal("sibling call did not start")
	}
	for _, method := range []string{"gui.batch", "gui.act", "gui.browser", "gui.wait", "gui.wait_controls"} {
		caller, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- c.Call(caller, method, "target", nil) }()
		var serverCtx context.Context
		select {
		case serverCtx = <-target:
		case <-ctx.Done():
			cancel()
			t.Fatalf("%s did not start", method)
		}
		// A different request may be writing to the same stream. Returning
		// the local cancellation must not depend on completing that write.
		c.ctrlWmu.Lock()
		cancel()
		select {
		case err = <-done:
		case <-ctx.Done():
			err = ctx.Err()
		}
		c.ctrlWmu.Unlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%s client cancellation: %v", method, err)
		}
		select {
		case <-serverCtx.Done():
		case <-ctx.Done():
			t.Fatalf("%s server handler did not stop", method)
		}
		if !errors.Is(serverCtx.Err(), context.Canceled) || siblingCtx.Err() != nil {
			t.Fatalf("%s canceled the wrong handler: target=%v sibling=%v", method, serverCtx.Err(), siblingCtx.Err())
		}
	}
	close(release)
	if err := <-siblingDone; err != nil || result != "finished" {
		t.Fatalf("sibling result: %q, %v", result, err)
	}
	if err := c.Call(ctx, "system.ping", nil, &result); err != nil || result != "system.ping" {
		t.Fatalf("subsequent call: %q, %v", result, err)
	}
}

func TestGUICancellationCompatibleWithLegacyControlPeer(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	c := &ClientSession{
		ctrlStream: client, ctrlEnc: json.NewEncoder(client),
		pending: make(map[string]chan *protocol.RPCResponse), closed: make(chan struct{}),
	}
	defer c.Close()
	go c.readControlLoop(bufio.NewReader(client))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "gui.act", nil, nil) }()
	dec, enc := json.NewDecoder(peer), json.NewEncoder(peer)
	var req, notification protocol.RPCRequest
	if err := dec.Decode(&req); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var p cancelParams
	if err := dec.Decode(&notification); err != nil || len(notification.ID) != 0 ||
		notification.Method != "$/cancelRequest" || json.Unmarshal(notification.Params, &p) != nil ||
		string(p.ID) != string(req.ID) {
		t.Fatalf("invalid cancellation notification: %+v, %v", notification, err)
	}
	// A legacy server replies to unknown methods even when there is no ID.
	// Neither that reply nor the original late result can satisfy a new call.
	go func() { done <- c.Call(t.Context(), "system.ping", nil, nil) }()
	var next protocol.RPCRequest
	if err := dec.Decode(&next); err != nil {
		t.Fatal(err)
	}
	for _, id := range []json.RawMessage{nil, req.ID, next.ID} {
		resp := protocol.RPCResponse{ID: id, JSONRPC: "2.0"}
		if string(id) != string(next.ID) {
			resp.Error = protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "old reply", "", nil)
		}
		if err := enc.Encode(resp); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("shared session received wrong response: %v", err)
	}
}
