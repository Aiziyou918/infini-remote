package protocol

import "encoding/json"

const (
	StreamControl     = "control"
	StreamUpload      = "upload"
	StreamDownload    = "download"
	StreamJobLogs     = "job_logs"
	StreamPortForward = "port_forward"
	StreamGUIImage    = "gui_image"
)

// StreamHeader is written as a single JSON line at the start of every yamux stream.
// For job_logs, Token is the job ID, Target selects stdout, stderr, or pty,
// Offset is the byte cursor, and Size optionally limits the bytes returned.
type StreamHeader struct {
	Type   string         `json:"type"`
	Token  string         `json:"token,omitempty"`
	Offset int64          `json:"offset,omitempty"`
	Size   int64          `json:"size,omitempty"`
	SHA256 string         `json:"sha256,omitempty"`
	Target string         `json:"target,omitempty"`
	Meta   map[string]any `json:"meta,omitempty"`
}

// StreamAck is sent back as a single JSON line on binary streams before payload transfer.
type StreamAck struct {
	OK     bool      `json:"ok"`
	Offset int64     `json:"offset,omitempty"`
	Size   int64     `json:"size,omitempty"`
	SHA256 string    `json:"sha256,omitempty"`
	Error  *RPCError `json:"error,omitempty"`
}

// RPCRequest is a JSON-RPC 2.0 request frame over the control stream.
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCResponse is a JSON-RPC 2.0 response frame over the control stream.
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}
