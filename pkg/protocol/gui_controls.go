package protocol

import (
	"strings"
	"time"
)

// Older servers ignore unknown JSON fields. A distinct method makes them
// reject a controls-only request before starting a screenshot.
func (p GUIObserveParams) Method() string {
	if p.ControlsOnly {
		return "gui.observe_controls"
	}
	return "gui.observe"
}

func (p GUIWaitParams) Method() string {
	if p.ControlsOnly {
		return "gui.wait_controls"
	}
	return "gui.wait"
}

func (p GUIWaitParams) Validate() error {
	// Leave room for connection setup in the CLI and MCP request budgets.
	const maxMS = (1<<63 - 1 - int64(2*time.Minute)) / int64(time.Millisecond)
	if p.TimeoutMs < 0 || p.PollMs < 0 || p.TimeoutMs > maxMS || p.PollMs > maxMS {
		return NewError(ErrInvalidParams, false, SideEffectNone, "invalid timeout_ms or poll_ms", "Use non-negative durations in milliseconds.", nil)
	}
	return GUIObserveParams{WindowTitle: p.WindowTitle, Desktop: p.Desktop, ControlsOnly: p.ControlsOnly}.ValidateControlsOnly()
}

func (p GUIObserveParams) ValidateControlsOnly() error {
	if !p.ControlsOnly {
		return nil
	}
	if strings.TrimSpace(p.WindowTitle) == "" || strings.ContainsRune(p.WindowTitle, 0) || p.Desktop != "" ||
		p.InlineImage || p.Format != "" || p.Quality != 0 || p.MaxWidth != 0 {
		return NewError(ErrInvalidParams, false, SideEffectNone,
			"controls_only requires a macOS window_title and no image or desktop options",
			"Specify one visible window. Omit format, quality, max_width, include_image_base64 and desktop.", nil)
	}
	return nil
}
