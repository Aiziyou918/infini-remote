package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"net"
	"strings"
	"testing"

	"github.com/infini-remote/infini-remote/pkg/protocol"
	"github.com/infini-remote/infini-remote/pkg/transport"
)

func TestMCPObservationInlineHTTP(t *testing.T) {
	var img bytes.Buffer
	if err := jpeg.Encode(&img, image.NewRGBA(image.Rect(0, 0, 4, 3)), nil); err != nil {
		t.Fatal(err)
	}
	expected := base64.StdEncoding.EncodeToString(img.Bytes())
	params := make(chan protocol.GUIObserveParams, 1)
	rpc := func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		var p protocol.GUIObserveParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		if method != "gui.observe" {
			t.Errorf("unexpected method %s", method)
		}
		params <- p
		result := protocol.GUIObserveResult{ImageToken: "test", ImageWidth: 4, ImageHeight: 3, ImageMime: "image/jpeg", ImageSize: int64(img.Len())}
		if p.InlineImage {
			result.ImageBase64 = expected
		}
		return result, nil
	}
	stream := func(_ context.Context, h protocol.StreamHeader, s *transport.BufferedRWC) {
		if h.Type != protocol.StreamGUIImage || h.Token != "test" {
			t.Error("wrong image requested")
		}
		_ = transport.WriteStreamAck(s, protocol.StreamAck{OK: true})
		_, _ = s.Write(img.Bytes())
	}
	server, client := net.Pipe()
	go transport.ServeYamux(t.Context(), server, rpc, stream)
	session, err := transport.NewClientSession(client, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewMCPServer(globalConfig{}, nil)
	defer srv.Close()
	srv.sessions["local"] = session
	h := (httpProject{server: srv, host: "local", workspace: "demo", access: "full"}).handler()
	for _, tc := range []struct {
		args           string
		inline         bool
		width, quality int
	}{
		{`{"format":"jpeg"}`, false, 0, 75},
		{`{"include_image_base64":true}`, true, 1024, 75},
		{`{"include_image_base64":true,"quality":63,"max_width":640,"format":"jpeg"}`, true, 640, 63},
	} {
		res := rpcHTTP(t, h, `{"jsonrpc":"2.0","method":"tools/call","id":3,"params":{"name":"remote_gui_observe","arguments":`+tc.args+`}}`, 200)
		if res.Error != nil || res.Result.(map[string]any)["isError"] == true {
			t.Fatalf("observe failed: %+v", res)
		}
		p := <-params
		if p.InlineImage != tc.inline || p.Quality != tc.quality || p.MaxWidth != tc.width || p.Format != "jpeg" {
			t.Fatalf("wrong parameters: %+v", p)
		}
		content := res.Result.(map[string]any)["content"].([]any)
		if len(content) != 2 {
			t.Fatalf("got %d blocks", len(content))
		}
		var snapshot protocol.GUIObserveResult
		if err := json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &snapshot); err != nil {
			t.Fatal(err)
		}
		block := content[1].(map[string]any)
		if block["type"] != "image" || block["data"] != expected || block["mimeType"] != "image/jpeg" || tc.inline != (snapshot.ImageBase64 != "") || tc.inline && snapshot.ImageBase64 != expected {
			t.Fatal("text and image content disagree")
		}
	}
}

func TestMCPInlineObservationLargeControls(t *testing.T) {
	data := base64.StdEncoding.EncodeToString(make([]byte, protocol.MaxInlineImageBytes))
	snapshot := protocol.GUIObserveResult{ImageBase64: data, ImageMime: "image/jpeg"}
	for i := 0; i < 180; i++ {
		snapshot.Controls = append(snapshot.Controls, protocol.GUIControl{Name: strings.Repeat("界面\"\n", 100), Ref: "c1"})
	}
	result := mcpInlineObservation(snapshot)
	if result.IsError || len(result.Content) != 2 {
		t.Fatal("bounded observation failed")
	}
	wire, _ := json.Marshal(result.Content[0])
	var text struct {
		protocol.GUIObserveResult
		Truncated bool `json:"controls_truncated"`
	}
	if err := json.Unmarshal([]byte(result.Content[0].Text), &text); err != nil {
		t.Fatal(err)
	}
	if len(wire) > maxObservationText || !text.Truncated || len(text.Controls) == 0 || len(text.Controls) >= len(snapshot.Controls) || text.ImageBase64 != data || result.Content[1].Data != data {
		t.Fatalf("size %d, controls %d, truncated %t", len(wire), len(text.Controls), text.Truncated)
	}
	t.Logf("text block %d bytes, %d controls", len(wire), len(text.Controls))
	if got := mcpInlineObservation(protocol.GUIObserveResult{WindowMinimized: true}); got.IsError || len(got.Content) != 1 || strings.Contains(got.Content[0].Text, "image_base64") {
		t.Fatal("expected metadata only")
	}
}

func TestMCPObservationBadParams(t *testing.T) {
	srv := NewMCPServer(globalConfig{SSHBin: "missing-ssh-never-dialed"}, nil)
	defer srv.Close()
	for _, arg := range []string{`"quality":-1`, `"quality":101`, `"quality":0`, `"quality":3.5`, `"format":"png","quality":80`, `"include_image_base64":"true"`} {
		got := srv.callTool(t.Context(), "remote_gui_observe", json.RawMessage(`{"host":"unused",`+arg+`}`))
		if !got.IsError || !strings.Contains(got.Content[0].Text, string(protocol.ErrInvalidParams)) {
			t.Fatalf("invalid %s: %+v", arg, got)
		}
	}
}
