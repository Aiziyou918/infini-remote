//go:build windows

// Chrome starts this host and owns its lifetime. The only other endpoint is
// Infini Remote's SID-restricted local pipe. Stdout is for native frames only.
package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/infini-remote/infini-remote/internal/gui"
	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

const extension = "chrome-extension://mpnfmncdhlhhdaajobbfhhebckpmlhne/"

func main() {
	if len(os.Args) < 2 || os.Args[1] != extension {
		os.Exit(2)
	}
	if err := host(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func host() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "state-dir.txt"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	state := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
	if data != nil && !filepath.IsAbs(state) {
		return fmt.Errorf("state-dir.txt requires an absolute path")
	}
	state, err = platform.ResolveStateDir(state)
	if err != nil {
		return err
	}
	ep, err := gui.BrowserEndpoint(state)
	if err != nil {
		return err
	}
	ln, err := platform.NewLocalIPC().Listen(ep)
	if err != nil {
		return err
	}
	defer ln.Close()
	notice := gui.NewBrowserNotice(func() { _ = ln.Close() })
	defer notice.Close()

	// One in-flight action. Never queue clicks that could outlive a timeout,
	// reconnect, user takeover or the document that produced a reference.
	replies := make(chan gui.BrowserReply)
	go func() {
		defer ln.Close()
		defer close(replies)
		for {
			var n uint32
			if binary.Read(os.Stdin, binary.LittleEndian, &n) != nil || n == 0 || n > 768*1024 {
				return
			}
			frame := make([]byte, n)
			var reply gui.BrowserReply
			if _, err := io.ReadFull(os.Stdin, frame); err != nil || json.Unmarshal(frame, &reply) != nil || reply.ID == "" {
				return
			}
			select {
			case replies <- reply:
			case <-time.After(2 * time.Second):
				return
			}
		}
	}()
	busy := make(chan struct{}, 1)
	for {
		conn, err := ln.Accept()
		if err != nil {
			return nil
		}
		_ = conn.SetDeadline(time.Now().Add(13 * time.Second))
		select {
		case busy <- struct{}{}:
			go func(c net.Conn) {
				defer c.Close()
				defer func() { <-busy }()
				if !exchange(c, replies, notice) {
					ln.Close()
				}
			}(conn)
		default:
			_ = json.NewEncoder(conn).Encode(gui.BrowserReply{Error: "another browser action is in progress"})
			conn.Close()
		}
	}
}

func exchange(c net.Conn, replies <-chan gui.BrowserReply, notice *gui.BrowserNotice) bool {
	var p protocol.BrowserParams
	if err := json.NewDecoder(io.LimitReader(c, 128*1024)).Decode(&p); err != nil {
		return true
	}
	id := uuid.NewString()
	data, err := json.Marshal(struct {
		ID string `json:"id"`
		protocol.BrowserParams
	}{id, p})
	if err != nil || len(data) > 128*1024 {
		return true
	}
	finish, err := notice.Begin(p)
	if err != nil {
		_ = json.NewEncoder(c).Encode(gui.BrowserReply{Error: err.Error()})
		return true
	}
	if binary.Write(os.Stdout, binary.LittleEndian, uint32(len(data))) != nil {
		return false
	}
	if _, err := os.Stdout.Write(data); err != nil {
		return false
	}
	select {
	case reply, ok := <-replies:
		if !ok || reply.ID != id {
			return false
		}
		_ = json.NewEncoder(c).Encode(finish(reply))
		return true
	case <-time.After(11 * time.Second):
		return false
	}
}
