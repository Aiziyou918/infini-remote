package protocol

import "time"

// ---- System & Doctor ----

type SystemInfoResult struct {
	ProtocolVersion int          `json:"protocol_version"`
	RWDVersion      string       `json:"rwd_version"`
	RWDHash         string       `json:"rwd_hash"`
	OS              string       `json:"os"`
	Arch            string       `json:"arch"`
	User            string       `json:"user"`
	UserID          string       `json:"user_id"`
	PID             int          `json:"pid"`
	RunMode         string       `json:"run_mode"`
	StateDir        string       `json:"state_dir"`
	IPCEndpoint     string       `json:"ipc_endpoint"`
	SessionID       string       `json:"session_id,omitempty"`
	StartedAt       time.Time    `json:"started_at"`
	Capabilities    Capabilities `json:"capabilities"`
}

type DoctorReport struct {
	Info        SystemInfoResult `json:"info"`
	HasRipgrep  bool             `json:"has_ripgrep"`
	RipgrepPath string           `json:"ripgrep_path,omitempty"`
	Checks      []DoctorCheck    `json:"checks"`
}

type DoctorCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // OK, WARN, FAIL
	Message string `json:"message"`
}

// ---- Workspace ----

type WorkspaceEnvConfig struct {
	SetupScript string            `json:"setup_script,omitempty"`
	Shell       string            `json:"shell,omitempty"`
	Vars        map[string]string `json:"vars,omitempty"`
}

type WorkspaceRegisterParams struct {
	Name      string              `json:"name"`
	RootPath  string              `json:"root_path"`
	EnvConfig *WorkspaceEnvConfig `json:"env_config,omitempty"`
}

type WorkspaceInfo struct {
	Name        string              `json:"name"`
	RootPath    string              `json:"root_path"`
	EnvConfig   *WorkspaceEnvConfig `json:"env_config,omitempty"`
	EnvCachedAt *time.Time          `json:"env_cached_at,omitempty"`
	EnvCount    int                 `json:"env_count"`
	CreatedAt   time.Time           `json:"created_at"`
}

type WorkspaceListResult struct {
	Workspaces []WorkspaceInfo `json:"workspaces"`
}

type WorkspaceRemoveParams struct {
	Name string `json:"name"`
}

type WorkspaceEnvReloadParams struct {
	Name string `json:"name"`
}

// ---- File Operations (R3) ----

type FSReadParams struct {
	Workspace string `json:"workspace"`
	Path      string `json:"path"`
	Encoding  string `json:"encoding,omitempty"`
	Offset    int    `json:"offset,omitempty"`    // 1-based start line
	Limit     int    `json:"limit,omitempty"`     // max lines
	MaxBytes  int    `json:"max_bytes,omitempty"` // byte ceiling
}

type FSReadResult struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	TotalLines int    `json:"total_lines"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	Encoding   string `json:"encoding"`
	EOL        string `json:"eol"` // lf, crlf, cr, mixed, none
	Content    string `json:"content"`
	Truncated  bool   `json:"truncated"`
	IsBinary   bool   `json:"is_binary,omitempty"`
}

type FSEditParams struct {
	RequestID    string `json:"request_id,omitempty"`
	Workspace    string `json:"workspace"`
	Path         string `json:"path"`
	Encoding     string `json:"encoding,omitempty"`
	ExpectedHash string `json:"expected_hash"`
	OldText      string `json:"old_text"`
	NewText      string `json:"new_text"`
	ReplaceAll   bool   `json:"replace_all,omitempty"`
}

type FSEditResult struct {
	Path         string `json:"path"`
	OldSHA256    string `json:"old_sha256"`
	NewSHA256    string `json:"new_sha256"`
	Replacements int    `json:"replacements"`
	Size         int64  `json:"size"`
	Encoding     string `json:"encoding"`
	EOL          string `json:"eol"`
}

type FSWriteParams struct {
	RequestID     string `json:"request_id,omitempty"`
	Workspace     string `json:"workspace"`
	Path          string `json:"path"`
	Content       string `json:"content"`
	ExpectedHash  string `json:"expected_hash,omitempty"`
	ExpectAbsent  bool   `json:"expect_absent,omitempty"`
	CreateParents bool   `json:"create_parents,omitempty"`
	Mode          uint32 `json:"mode,omitempty"`
}

type FSWriteResult struct {
	Path      string `json:"path"`
	OldSHA256 string `json:"old_sha256,omitempty"`
	NewSHA256 string `json:"new_sha256"`
	Size      int64  `json:"size"`
	Created   bool   `json:"created"`
}

type FSSearchParams struct {
	Workspace         string   `json:"workspace"`
	Path              string   `json:"path,omitempty"`
	Query             string   `json:"query"`
	Regex             bool     `json:"regex,omitempty"`
	CaseSensitive     bool     `json:"case_sensitive,omitempty"`
	Globs             []string `json:"globs,omitempty"`
	MaxMatches        int      `json:"max_matches,omitempty"`
	MaxLineBytes      int      `json:"max_line_bytes,omitempty"`
	PreferBuiltinScan bool     `json:"prefer_builtin_scan,omitempty"`
}

type SearchMatch struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Column    int    `json:"column,omitempty"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

type FSSearchResult struct {
	Engine    string        `json:"engine"` // rg or builtin
	Matches   []SearchMatch `json:"matches"`
	Truncated bool          `json:"truncated"`
}

type FSGlobParams struct {
	Workspace  string `json:"workspace"`
	Pattern    string `json:"pattern"`
	MaxResults int    `json:"max_results,omitempty"`
}

type FSGlobResult struct {
	Paths     []string `json:"paths"`
	Truncated bool     `json:"truncated"`
}

type FSStatParams struct {
	Workspace string `json:"workspace"`
	Path      string `json:"path"`
}

type FSStatResult struct {
	Path    string    `json:"path"`
	Exists  bool      `json:"exists"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	Mode    uint32    `json:"mode"`
	ModTime time.Time `json:"mod_time,omitempty"`
	SHA256  string    `json:"sha256,omitempty"`
}

// ---- Jobs & Execution (R4) ----

type JobState string

const (
	JobStatePending   JobState = "pending"
	JobStateRunning   JobState = "running"
	JobStateSucceeded JobState = "succeeded"
	JobStateFailed    JobState = "failed"
	JobStateCancelled JobState = "cancelled"
	JobStateTimedOut  JobState = "timed_out"
	JobStateUnknown   JobState = "unknown"
)

type JobStartParams struct {
	RequestID          string            `json:"request_id"`
	Workspace          string            `json:"workspace,omitempty"`
	Command            string            `json:"command,omitempty"`
	Argv               []string          `json:"argv,omitempty"`
	Cwd                string            `json:"cwd,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	PTY                bool              `json:"pty,omitempty"`
	Cols               int               `json:"cols,omitempty"`
	Rows               int               `json:"rows,omitempty"`
	WaitTimeoutMs      int64             `json:"wait_timeout_ms,omitempty"`
	ExecutionTimeoutMs int64             `json:"execution_timeout_ms,omitempty"`
}

type JobInfo struct {
	JobID        string     `json:"job_id"`
	RequestID    string     `json:"request_id"`
	Workspace    string     `json:"workspace,omitempty"`
	Command      string     `json:"command,omitempty"`
	Argv         []string   `json:"argv,omitempty"`
	Cwd          string     `json:"cwd"`
	PTY          bool       `json:"pty"`
	State        JobState   `json:"state"`
	PID          int        `json:"pid,omitempty"` // Child process ID, once confirmed by the shim.
	ExitCode     *int       `json:"exit_code,omitempty"`
	ExitReason   string     `json:"exit_reason,omitempty"`
	StdoutSize   int64      `json:"stdout_size"`
	StderrSize   int64      `json:"stderr_size"`
	PTYSize      int64      `json:"pty_size,omitempty"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	SurvivalMode string     `json:"survival_mode,omitempty"`
}

type JobStartResult struct {
	Job          JobInfo `json:"job"`
	Deduplicated bool    `json:"deduplicated,omitempty"`
	StdoutTail   string  `json:"stdout_tail,omitempty"`
	StderrTail   string  `json:"stderr_tail,omitempty"`
	PTYTail      string  `json:"pty_tail,omitempty"`
	WaitTimedOut bool    `json:"wait_timed_out,omitempty"`
}

type JobInspectParams struct {
	JobID string `json:"job_id"`
}

type JobListParams struct {
	Workspace string `json:"workspace,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

type JobListResult struct {
	Jobs []JobInfo `json:"jobs"`
}

type JobWaitParams struct {
	JobID         string `json:"job_id"`
	WaitTimeoutMs int64  `json:"wait_timeout_ms"`
}

type JobLogsParams struct {
	JobID    string `json:"job_id"`
	Stream   string `json:"stream,omitempty"` // stdout, stderr, pty (default stdout or pty)
	Cursor   int64  `json:"cursor,omitempty"`
	MaxBytes int    `json:"max_bytes,omitempty"`
}

type JobLogsResult struct {
	JobID      string   `json:"job_id"`
	Stream     string   `json:"stream"`
	Cursor     int64    `json:"cursor"`
	NextCursor int64    `json:"next_cursor"`
	Data       string   `json:"data"`
	EOF        bool     `json:"eof"`
	JobState   JobState `json:"job_state"`
}

type JobCancelParams struct {
	JobID string `json:"job_id"`
}

type JobInputParams struct {
	JobID string `json:"job_id"`
	Data  string `json:"data"`
	Cols  int    `json:"cols,omitempty"`
	Rows  int    `json:"rows,omitempty"`
}

// ---- Transfer & Artifacts (R5) ----

type TransferInitParams struct {
	RequestID     string `json:"request_id,omitempty"`
	Workspace     string `json:"workspace"`
	Path          string `json:"path"`
	Size          int64  `json:"size,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
	Resume        bool   `json:"resume,omitempty"`
	CreateParents bool   `json:"create_parents,omitempty"`
}

type TransferInitResult struct {
	Token  string `json:"token"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

type ArtifactRegisterParams struct {
	Workspace string `json:"workspace"`
	Path      string `json:"path"`
	JobID     string `json:"job_id,omitempty"`
}

type ArtifactInfo struct {
	ArtifactID string    `json:"artifact_id"`
	Workspace  string    `json:"workspace"`
	JobID      string    `json:"job_id,omitempty"`
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	CreatedAt  time.Time `json:"created_at"`
}

type ArtifactListParams struct {
	Workspace string `json:"workspace,omitempty"`
	JobID     string `json:"job_id,omitempty"`
}

type ArtifactListResult struct {
	Artifacts []ArtifactInfo `json:"artifacts"`
}

type ArtifactDownloadParams struct {
	ArtifactID string `json:"artifact_id"`
	Offset     int64  `json:"offset,omitempty"`
}

// ---- GUI / Desktop Control (R8) ----

type Rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type GUIControl struct {
	Ref            string `json:"ref"`
	Name           string `json:"name"`
	Role           string `json:"role"`
	Class          string `json:"class,omitempty"`
	Value          string `json:"value,omitempty"`
	ValueTruncated bool   `json:"value_truncated,omitempty"`
	Bounds         Rect   `json:"bounds"`
	Enabled        bool   `json:"enabled"`
}

type BrowserParams struct {
	Action         string `json:"action"`
	PageID         string `json:"page_id,omitempty"`
	URL            string `json:"url,omitempty"`
	Ref            string `json:"ref,omitempty"`
	Text           string `json:"text,omitempty"`
	AllowRealInput bool   `json:"allow_real_input,omitempty"`
}

// A screen fallback returns a real GUI observation, never a browser page ID.
type BrowserScreenResult struct {
	Provider          string            `json:"provider"`
	NavigationPending bool              `json:"navigation_pending"`
	Snapshot          *GUIObserveResult `json:"snapshot"`
	Next              string            `json:"next"`
}

// Inline screenshots leave 56 KiB for the rest of a 256 KiB text response
// after standard Base64 encoding.
const MaxInlineImageBytes = 150 << 10

type GUIObserveParams struct {
	Desktop         string `json:"desktop,omitempty"`
	UsageID         string `json:"usage_id,omitempty"`
	WindowTitle     string `json:"window_title,omitempty"`
	IncludeControls bool   `json:"include_controls,omitempty"`
	ControlsOnly    bool   `json:"controls_only,omitempty"`
	MaxWidth        int    `json:"max_width,omitempty"`
	Format          string `json:"format,omitempty"`  // png or jpeg
	Quality         int    `json:"quality,omitempty"` // JPEG, 1..100
	InlineImage     bool   `json:"inline_image,omitempty"`
}

type GUIObserveResult struct {
	MainControlAllowed bool         `json:"main_control_allowed,omitempty"`
	DesktopMode        string       `json:"desktop_mode,omitempty"`
	UsageID            string       `json:"usage_id,omitempty"`
	SnapshotID         string       `json:"snapshot_id"`
	SessionEpoch       string       `json:"session_epoch"`
	ImageWidth         int          `json:"image_width"`
	ImageHeight        int          `json:"image_height"`
	ScreenBounds       Rect         `json:"screen_bounds"`
	WindowTitle        string       `json:"window_title,omitempty"`
	WindowBounds       *Rect        `json:"window_bounds,omitempty"`
	WindowMinimized    bool         `json:"window_minimized,omitempty"`
	DPIScale           float64      `json:"dpi_scale"`
	ImageMime          string       `json:"image_mime"`
	ImageToken         string       `json:"image_token,omitempty"`
	ImageSHA256        string       `json:"image_sha256,omitempty"`
	ImageSize          int64        `json:"image_size,omitempty"`
	ImageBase64        string       `json:"image_base64,omitempty"`
	Controls           []GUIControl `json:"controls,omitempty"`
	ControlsOnly       bool         `json:"controls_only,omitempty"`
	LeaseActive        bool         `json:"lease_active"`
	OverlayVisible     bool         `json:"overlay_visible"`
	HumanYielded       bool         `json:"human_yielded,omitempty"`
}

type GUIActParams struct {
	RequestID       string `json:"request_id"`
	SnapshotID      string `json:"snapshot_id"`
	SessionEpoch    string `json:"session_epoch"`
	Action          string `json:"action"` // click, double_click, right_click, type, set_text, invoke, key, scroll, move, focus, restore, maximize
	ControlRef      string `json:"control_ref,omitempty"`
	X               *int   `json:"x,omitempty"`
	Y               *int   `json:"y,omitempty"`
	Text            string `json:"text,omitempty"`
	Keys            string `json:"keys,omitempty"`
	ScrollDelta     int    `json:"scroll_delta,omitempty"`
	AllowRealInput  bool   `json:"allow_real_input,omitempty"`
	LeaseDurationMs int64  `json:"lease_duration_ms,omitempty"`
	ObserveAfter    bool   `json:"observe_after,omitempty"`
}

type GUIActResult struct {
	Delivered                bool                `json:"delivered"`
	Mechanism                string              `json:"mechanism"` // control_api, ui_automation, send_input, window_api
	UsedRealInput            bool                `json:"used_real_input"`
	HumanYielded             bool                `json:"human_yielded,omitempty"`
	FocusRestoreFailed       bool                `json:"focus_restore_failed,omitempty"`
	Warning                  string              `json:"warning,omitempty"`
	SaveVerificationRequired bool                `json:"save_verification_required,omitempty"`
	TextRunesDelivered       *int                `json:"text_runes_delivered,omitempty"`
	TextRunesInjected        *int                `json:"text_runes_injected,omitempty"`
	TextRunesConfirmed       *int                `json:"text_runes_confirmed,omitempty"`
	TextVerification         GUITextVerification `json:"text_verification,omitempty"`
	ObservedAfter            *GUIObserveResult   `json:"observed_after,omitempty"`
}

type GUITextVerification string

const (
	GUITextSettled     GUITextVerification = "settled"
	GUITextPending     GUITextVerification = "pending"
	GUITextUnavailable GUITextVerification = "unavailable"
)

type GUIWaitParams struct {
	Desktop      string `json:"desktop,omitempty"`
	UsageID      string `json:"usage_id,omitempty"`
	WindowTitle  string `json:"window_title,omitempty"`
	ControlName  string `json:"control_name,omitempty"`
	ControlsOnly bool   `json:"controls_only,omitempty"`
	TimeoutMs    int64  `json:"timeout_ms,omitempty"`
	PollMs       int64  `json:"poll_ms,omitempty"`
}

type GUIWaitResult struct {
	Matched  bool              `json:"matched"`
	Snapshot *GUIObserveResult `json:"snapshot,omitempty"`
}

type GUILeaseParams struct {
	Desktop    string `json:"desktop,omitempty"`
	UsageID    string `json:"usage_id,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type GUILeaseStatus struct {
	MainControlAllowed bool       `json:"main_control_allowed,omitempty"`
	NoticeMode         string     `json:"notice_mode,omitempty"`
	DesktopMode        string     `json:"desktop_mode,omitempty"`
	UsageID            string     `json:"usage_id,omitempty"`
	UsageEndedByUser   bool       `json:"usage_ended_by_user,omitempty"`
	Active             bool       `json:"active"`
	SessionEpoch       string     `json:"session_epoch"`
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
	HumanYielded       bool       `json:"human_yielded"`
	YieldReason        string     `json:"yield_reason,omitempty"`
	EmergencyKey       string     `json:"emergency_key,omitempty"`
	OverlayVisible     bool       `json:"overlay_visible"`
	FocusRestoreFailed bool       `json:"focus_restore_failed,omitempty"`
	Warning            string     `json:"warning,omitempty"`
}
