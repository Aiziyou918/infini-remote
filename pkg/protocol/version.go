package protocol

const (
	// ProtocolVersion is the current wire protocol major version.
	ProtocolVersion = 1

	// HandshakePrefix marks the handshake line emitted on stdout by `rwd connect --stdio`.
	HandshakePrefix = "__RWD_HANDSHAKE_V1__ "

	// DefaultMaxHandshakeNoiseBytes bounds how many leading bytes of stdout noise
	// (MOTD, shell profile echoes) a client scans before aborting handshake.
	DefaultMaxHandshakeNoiseBytes = 64 * 1024

	// DefaultSearchLineLimitBytes is the default per-match UTF-8-safe truncation budget.
	DefaultSearchLineLimitBytes = 300
)

// BuildVersion and BuildHash can be overridden via -ldflags at build time.
var (
	BuildVersion = "0.1.0-dev"
	BuildHash    = "dev"
)

// CapabilityState describes the probed availability of a runtime capability.
type CapabilityState string

const (
	CapAvailable                CapabilityState = "available"
	CapUnsupported              CapabilityState = "unsupported"
	CapUnsupportedInCurrentMode CapabilityState = "unsupported_in_current_mode"
	CapPermissionRequired       CapabilityState = "permission_required"
	CapSessionUnavailable       CapabilityState = "session_unavailable"
)

// CapabilityStatus reports a single capability's probed state and explanation.
type CapabilityStatus struct {
	State   CapabilityState `json:"state"`
	Reason  string          `json:"reason,omitempty"`
	Details map[string]any  `json:"details,omitempty"`
}

// Capabilities reports all capabilities probed on the target runtime.
type Capabilities struct {
	FileCommit       CapabilityStatus `json:"file_commit"`
	JobSurvival      CapabilityStatus `json:"job_survival"`
	PTY              CapabilityStatus `json:"pty"`
	PortForward      CapabilityStatus `json:"port_forward"`
	GUIObserve       CapabilityStatus `json:"gui_observe"`
	GUIInput         CapabilityStatus `json:"gui_input"`
	GUIIsolatedInput CapabilityStatus `json:"gui_isolated_input"`
}

// HandshakeMeta is serialized as JSON after HandshakePrefix on stdout.
type HandshakeMeta struct {
	ProtocolVersion      int          `json:"protocol_version"`
	RWDVersion           string       `json:"rwd_version"`
	RWDHash              string       `json:"rwd_hash"`
	OS                   string       `json:"os"`
	Arch                 string       `json:"arch"`
	User                 string       `json:"user"`
	UserID               string       `json:"user_id"`
	RunMode              string       `json:"run_mode"`
	SessionID            string       `json:"session_id,omitempty"`
	GUISessionEpoch      string       `json:"gui_session_epoch,omitempty"`
	WindowsBackgroundGUI bool         `json:"windows_background_gui,omitempty"`
	Capabilities         Capabilities `json:"capabilities"`
}
