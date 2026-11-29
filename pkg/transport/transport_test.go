package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func TestHandshakeNoiseTrailingBytesAndVersionMismatch(t *testing.T) {
	meta := protocol.HandshakeMeta{
		ProtocolVersion: protocol.ProtocolVersion,
		RWDVersion:      "0.1.0",
		OS:              "linux",
		Arch:            "amd64",
		User:            "dev",
	}

	var wire bytes.Buffer
	wire.WriteString("Welcome to Ubuntu 24.04\r\n")
	wire.WriteString("Loading profile...\n")
	if err := WriteHandshake(&wire, meta); err != nil {
		t.Fatalf("WriteHandshake: %v", err)
	}
	trailing := []byte{0x00, 0x01, 0x02, 0x0a, 0x0d, 0x1a, 0xff}
	wire.Write(trailing)

	got, br, err := ReadHandshake(&wire, 4096, 2*time.Second)
	if err != nil {
		t.Fatalf("ReadHandshake: %v", err)
	}
	if got.OS != "linux" || got.User != "dev" {
		t.Fatalf("unexpected meta: %+v", got)
	}
	rem, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read trailing: %v", err)
	}
	if !bytes.Equal(rem, trailing) {
		t.Fatalf("trailing protocol bytes corrupted: got %x want %x", rem, trailing)
	}

	// Version mismatch -> E_VERSION_MISMATCH.
	var bad bytes.Buffer
	badMeta := meta
	badMeta.ProtocolVersion = 99
	_ = WriteHandshake(&bad, badMeta)
	_, _, err = ReadHandshake(&bad, 4096, 2*time.Second)
	var re *protocol.RPCError
	if !errors.As(err, &re) || re.Code != protocol.ErrVersionMismatch {
		t.Fatalf("expected E_VERSION_MISMATCH, got %v", err)
	}
}

func TestYamuxMultiplexBackpressureAndPortForward(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	// Start local echo TCP service to verify port forwarding over yamux.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			conn, aerr := echoLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Server side.
	go func() {
		_ = ServeYamux(ctx, c2,
			func(ctx context.Context, method string, params json.RawMessage) (any, error) {
				if method == "system.ping" {
					return map[string]string{"pong": "ok"}, nil
				}
				return nil, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "unknown method", "", nil)
			},
			func(ctx context.Context, hdr protocol.StreamHeader, stream *BufferedRWC) {
				switch hdr.Type {
				case protocol.StreamDownload:
					_ = WriteStreamAck(stream, protocol.StreamAck{OK: true, Size: 2 * 1024 * 1024})
					chunk := bytes.Repeat([]byte("A"), 32*1024)
					for i := 0; i < 64; i++ {
						if _, err := stream.Write(chunk); err != nil {
							return
						}
					}
				case protocol.StreamPortForward:
					remote, derr := net.Dial("tcp", hdr.Target)
					if derr != nil {
						_ = WriteStreamAck(stream, protocol.StreamAck{OK: false, Error: protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectNone, derr.Error(), "", nil)})
						return
					}
					defer remote.Close()
					_ = WriteStreamAck(stream, protocol.StreamAck{OK: true})
					go func() {
						_, _ = io.Copy(remote, stream)
						_ = remote.Close()
					}()
					_, _ = io.Copy(stream, remote)
				}
			},
		)
	}()

	client, err := NewClientSession(c1, &protocol.HandshakeMeta{ProtocolVersion: 1})
	if err != nil {
		t.Fatalf("NewClientSession: %v", err)
	}
	defer client.Close()

	// Open a slow download stream (reading slowly to exert backpressure) while calling control RPCs concurrently.
	dlStream, _, err := client.OpenDataStream(protocol.StreamHeader{Type: protocol.StreamDownload})
	if err != nil {
		t.Fatalf("OpenDataStream download: %v", err)
	}
	defer dlStream.Close()

	// Read only 1KB and stall download stream while issuing control RPCs.
	buf := make([]byte, 1024)
	if _, err := io.ReadFull(dlStream, buf); err != nil {
		t.Fatalf("read initial download bytes: %v", err)
	}

	for i := 0; i < 5; i++ {
		var out map[string]string
		callCtx, ccancel := context.WithTimeout(ctx, 2*time.Second)
		err := client.Call(callCtx, "system.ping", nil, &out)
		ccancel()
		if err != nil || out["pong"] != "ok" {
			t.Fatalf("control RPC blocked during slow download: err=%v out=%v", err, out)
		}
	}

	// Verify port forwarding through yamux works concurrently.
	pf, err := StartPortForward(ctx, client, "127.0.0.1:0", echoLn.Addr().String())
	if err != nil {
		t.Fatalf("StartPortForward: %v", err)
	}
	defer pf.Close()

	conn, err := net.Dial("tcp", pf.ListenAddr)
	if err != nil {
		t.Fatalf("dial forwarded port: %v", err)
	}
	defer conn.Close()
	msg := []byte("hello-forward")
	if _, err := conn.Write(msg); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reply, msg) {
		t.Fatalf("forward echo mismatch: got %q", reply)
	}
}

func TestParseSSHConfigAndHostPath(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	content := `
Host gpu-01 gpu-alias
    HostName 10.0.0.10
    User alice
    Port 2222
    ProxyJump bastion

Host win-dev
    HostName 192.168.1.50
    User dev

Host *
    ServerAliveInterval 60
`
	if err := os.WriteFile(cfg, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	hosts, err := ParseSSHConfigFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 3 || hosts[0].Alias != "gpu-01" || hosts[0].ProxyJump != "bastion" ||
		hosts[1].Alias != "gpu-alias" || hosts[1].HostName != "10.0.0.10" || hosts[2].Alias != "win-dev" {
		t.Fatalf("unexpected parsed hosts: %+v", hosts)
	}

	h, p, ok := ParseHostPath("win-dev:D:/code/app/main.cpp")
	if !ok || h != "win-dev" || p != "D:/code/app/main.cpp" {
		t.Fatalf("ParseHostPath failed: %q %q %v", h, p, ok)
	}
	if _, _, ok := ParseHostPath(`D:\code\local.txt`); ok {
		t.Fatalf("local Windows drive path should not parse as host:path")
	}
}

func TestPortForwardPreservesHalfCloseAndStopsWithSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		conn, err := target.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		data, err := io.ReadAll(conn)
		if err == nil {
			_, _ = conn.Write(append([]byte("reply:"), data...))
		}
	}()

	serverPipe, clientPipe := net.Pipe()
	defer clientPipe.Close()
	defer serverPipe.Close()
	go ServeYamux(ctx, serverPipe, nil, func(ctx context.Context, _ protocol.StreamHeader, stream *BufferedRWC) {
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "tcp", target.Addr().String())
		if err != nil {
			return
		}
		defer conn.Close()
		if WriteStreamAck(stream, protocol.StreamAck{OK: true}) == nil {
			ProxyTCPStream(ctx, conn.(*net.TCPConn), stream)
		}
	})
	client, err := NewClientSession(clientPipe, &protocol.HandshakeMeta{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	forward, err := StartPortForward(ctx, client, "127.0.0.1:0", target.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer forward.Close()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", forward.ListenAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, "request"); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(conn)
	if err != nil || string(reply) != "reply:request" {
		t.Fatalf("forwarded response: %q, %v", reply, err)
	}
	_ = client.Close()
	select {
	case <-forward.Done():
	case <-ctx.Done():
		t.Fatal("forward stayed open after the session closed")
	}
}

func TestBootstrapConnectShellPath(t *testing.T) {
	for _, tc := range []struct{ uploaded, command string }{
		{".infini-remote/bin/rwd-012345abcdef.exe", `.\.infini-remote\bin\rwd-012345abcdef.exe connect --stdio`},
		{".local/share/infini-remote/bin/rwd-012345abcdef", ".local/share/infini-remote/bin/rwd-012345abcdef connect --stdio"},
	} {
		args := buildSSHConnectArgs(nil, "target", bootstrapShellPath(tc.uploaded), "")
		if got := args[len(args)-1]; got != tc.command {
			t.Errorf("%s: command = %q, want %q", tc.uploaded, got, tc.command)
		}
	}
}

func TestSFTPTranslatesConflictingSSHOptions(t *testing.T) {
	args := []string{"-p", "2222", "-balias", "-l", "user", "-B", "iface", "-Ssocket", "-o", "-p", "bp", "-p2223"}
	want := []string{"-P", "2222", "-o", "BindAddress=alias", "-o", "User=user", "-o", "BindInterface=iface", "-o", "ControlPath=socket", "-o", "-p", "bp", "-P", "2223"}
	if got := sftpSSHArgs(args); !slices.Equal(got, want) {
		t.Fatalf("SFTP args: %q, want %q", got, want)
	}
}

func TestSSHStatePathWithSpacesUsesLiteralArgument(t *testing.T) {
	state := `C:\Users\测试 Name\rwd %STATE%`
	args := buildSSHConnectArgs(nil, "target", "rwd", state)
	const prefix = "rwd connect --stdio --state-dir-base64 "
	encoded, ok := strings.CutPrefix(args[len(args)-1], prefix)
	plain, err := base64.RawURLEncoding.DecodeString(encoded)
	if !ok || err != nil || string(plain) != state {
		t.Fatalf("literal state directory argument: %q, %v", args[len(args)-1], err)
	}
}

func TestBootstrapCacheAndSSHExitClassification(t *testing.T) {
	opts := DialOptions{Host: "win-work", AutoBootstrap: true, BootstrapCacheDir: t.TempDir()}
	file := bootstrapCachePath(opts)
	target := bootstrapTarget{OS: "windows", Arch: "amd64", Hash: strings.Repeat("01", 32)}
	writeBootstrapCache(file, target)
	if got, ok := readBootstrapCache(file); !ok || got != target || got.remotePath() != ".infini-remote/bin/rwd-010101010101.exe" {
		t.Fatalf("invalid cached SSH target: %+v, %v", got, ok)
	}
	opts.SSHArgs = []string{"-F", "different-config"}
	if bootstrapCachePath(opts) == file {
		t.Fatal("different SSH configurations shared a cache path")
	}
	for _, c := range []struct {
		code   int
		stderr string
		want   bool
	}{
		{255, "authentication failed", false}, {1, "unable to start the remote runtime", false},
		{127, "not found", true}, {49, "not found", true}, {9009, "not found", true},
		{1, "'rwd' is not recognized as an internal or external command", true},
		{1, "FullyQualifiedErrorId : CommandNotFoundException", true},
		{1, "rwd: The term 'rwd' is not recognized as a name of a cmdlet, function, script file, or executable program.", true},
	} {
		if got := canBootstrap(&commandExitError{cause: io.EOF, exitCode: c.code, stderr: c.stderr}, "rwd"); got != c.want {
			t.Errorf("exit %d, %q: bootstrap=%v", c.code, c.stderr, got)
		}
	}
}

func TestDialCommandPreservesRemoteExitBeforeHandshake(t *testing.T) {
	const missing = "missing-rwd-6c2785d0"
	shell, prefix := "sh", []string{"-c"}
	if runtime.GOOS == "windows" {
		shell, prefix = "cmd.exe", []string{"/d", "/s", "/c"}
	}
	for _, tc := range []struct {
		command   string
		bootstrap bool
	}{{missing, true}, {"exit 255", false}} {
		_, err := dialCommand(context.Background(), shell, append(prefix, tc.command), 2*time.Second)
		var exit *commandExitError
		if !errors.As(err, &exit) || canBootstrap(err, missing) != tc.bootstrap {
			t.Errorf("%s: cannot classify SSH failure from %v", tc.command, err)
		}
	}
}

func TestDialRejectsInvalidSSHHostAndClassifiesConnectionFailure(t *testing.T) {
	var rpcErr *protocol.RPCError
	missingBin := filepath.Join(t.TempDir(), "missing-ssh")
	for _, host := range []string{"", "-invalid", "two words", "two\twords", "two\u00a0words"} {
		opts := DialOptions{Host: host, SSHBin: missingBin, AutoBootstrap: true}
		_, err := Dial(context.Background(), opts)
		if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrInvalidParams || rpcErr.SideEffectState != protocol.SideEffectNone {
			t.Errorf("Dial(%q): %v", host, err)
		}
		_, err = BootstrapRemoteRWD(context.Background(), opts)
		if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrInvalidParams {
			t.Errorf("BootstrapRemoteRWD(%q): %v", host, err)
		}
	}
	_, err := Dial(context.Background(), DialOptions{Host: "user@target", SSHBin: missingBin})
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.ErrConnect || !rpcErr.Retryable || rpcErr.SideEffectState != protocol.SideEffectNone {
		t.Fatalf("expected retryable E_CONNECT with no RPC side effect, got %v", err)
	}
}
