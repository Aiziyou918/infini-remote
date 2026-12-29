package protocol

import (
	"fmt"
	"strings"
)

const (
	MaxGUIBatchActions       = 16
	DefaultGUIBatchTimeoutMs = 10000
	MaxGUIBatchTimeoutMs     = 30000
)

// All actions address the same observation. A later action must never silently
// resolve an old control_ref against a newly discovered control.
type GUIBatchParams struct {
	RequestID    string         `json:"request_id"`
	SnapshotID   string         `json:"snapshot_id"`
	SessionEpoch string         `json:"session_epoch,omitempty"`
	Actions      []GUIActParams `json:"actions"`
	TimeoutMs    int64          `json:"timeout_ms,omitempty"`
	ObserveAfter bool           `json:"observe_after,omitempty"`
}

type GUIBatchResult struct {
	RequestID     string            `json:"request_id"`
	Completed     int               `json:"completed"`
	Results       []GUIActResult    `json:"results"`
	ObservedAfter *GUIObserveResult `json:"observed_after,omitempty"`
}

// Validate checks the entire plan before any step can have a side effect.
// Live window, control and permission checks still run before each action.
func (p GUIBatchParams) Validate() error {
	if strings.TrimSpace(p.RequestID) == "" || strings.TrimSpace(p.SnapshotID) == "" {
		return NewError(ErrInvalidParams, false, SideEffectNone, "gui.batch requires request_id and snapshot_id", "", nil)
	}
	if len(p.Actions) == 0 || len(p.Actions) > MaxGUIBatchActions {
		return NewError(ErrInvalidParams, false, SideEffectNone, fmt.Sprintf("gui.batch requires 1 to %d actions", MaxGUIBatchActions), "", nil)
	}
	if p.TimeoutMs < 0 || p.TimeoutMs > MaxGUIBatchTimeoutMs {
		return NewError(ErrInvalidParams, false, SideEffectNone, fmt.Sprintf("timeout_ms must be between 0 and %d", MaxGUIBatchTimeoutMs), "", nil)
	}
	for i, a := range p.Actions {
		if reason := invalidBatchAction(a); reason != "" {
			return NewError(ErrInvalidParams, false, SideEffectNone, fmt.Sprintf("actions[%d]: %s", i, reason), "",
				map[string]any{"failed_index": i, "completed": 0, "partial": false, "results": []GUIActResult{}})
		}
	}
	return nil
}

func invalidBatchAction(a GUIActParams) string {
	if a.RequestID != "" || a.SnapshotID != "" || a.SessionEpoch != "" || a.ObserveAfter {
		return "request_id, snapshot_id, session_epoch and observe_after belong on the batch"
	}
	if a.LeaseDurationMs < 0 || a.LeaseDurationMs > 3000 {
		return "lease_duration_ms must be between 0 and 3000"
	}
	if a.Action != "key" && a.Keys != "" || a.Action != "scroll" && a.ScrollDelta != 0 ||
		a.Action != "set_text" && a.Action != "type" && a.Text != "" {
		return "keys, scroll_delta and text must match the requested action"
	}
	if strings.ContainsRune(a.Text, 0) || strings.ContainsRune(a.Keys, 0) {
		return "text and keys cannot contain NUL"
	}
	if (a.X == nil) != (a.Y == nil) || (a.X != nil && (a.ControlRef != "" || *a.X < 0 || *a.Y < 0)) {
		return "provide a control_ref or a pair of non-negative coordinates"
	}
	switch a.Action {
	case "invoke", "set_text":
		if a.ControlRef == "" {
			return "control_ref is required"
		}
	case "focus", "restore", "maximize":
		if a.ControlRef != "" || a.X != nil {
			return "window actions cannot target a control or point"
		}
	case "click", "double_click", "right_click", "scroll", "move":
		if a.X == nil && a.ControlRef == "" {
			return "a control_ref or coordinates are required"
		}
	case "key":
		if strings.TrimSpace(a.Keys) == "" || a.ControlRef != "" || a.X != nil {
			return "key requires keys without coordinates or a control_ref"
		}
	case "type":
	default:
		return "unknown GUI action"
	}
	return ""
}
