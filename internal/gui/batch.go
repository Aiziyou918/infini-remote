package gui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

type workerBatchResult struct {
	Result   protocol.GUIBatchResult `json:"result"`
	RawImage []byte                  `json:"raw_image,omitempty"`
}

func checkActionContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return protocol.NewError(protocol.ErrExecTimeout, false, protocol.SideEffectNone,
			"Desktop action stopped: "+err.Error(), "Check the completed steps before continuing.", nil)
	}
	return nil
}

func batchError(index int, result protocol.GUIBatchResult, err error) error {
	var rpcErr *protocol.RPCError
	if !errors.As(err, &rpcErr) {
		rpcErr = protocol.OutcomeUnknownError(err.Error(), nil)
	}
	details := make(map[string]any)
	for k, v := range rpcErr.Details {
		details[k] = v
	}
	state := rpcErr.SideEffectState
	if result.Completed > 0 && state == protocol.SideEffectNone {
		state = protocol.SideEffectApplied
	}
	details["completed"] = result.Completed
	details["request_id"] = result.RequestID
	details["failed_index"] = index
	details["results"] = result.Results
	details["partial"] = state != protocol.SideEffectNone
	return protocol.NewError(rpcErr.Code, false, state,
		fmt.Sprintf("actions[%d]: %s", index, rpcErr.Message), rpcErr.RecoveryHint, details)
}

// Check every target against the original observation before submitting any
// input. actLocked repeats the live platform checks on each individual step.
func validateBatchTarget(s *StoredSnapshot, a protocol.GUIActParams, background, mainControl bool) error {
	if s.observeParams.ControlsOnly {
		if err := validateControlsOnlyAction(a); err != nil {
			return err
		}
	}
	if background && !(mainControl && a.AllowRealInput) &&
		(a.Action != "set_text" || a.ControlRef == "" || a.AllowRealInput || a.LeaseDurationMs != 0) {
		return backgroundInputDenied()
	}
	if a.ControlRef != "" && !slices.ContainsFunc(s.Captured.Controls, func(c StoredControl) bool {
		return c.Public.Ref == a.ControlRef
	}) {
		return protocol.StaleGUIRefError("control_ref not found in snapshot", map[string]any{"control_ref": a.ControlRef})
	}
	if a.X != nil {
		if _, _, err := MapImageToScreen(s.Captured, *a.X, *a.Y); err != nil {
			return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, err.Error(), "", nil)
		}
	}
	if (a.Action == "focus" || a.Action == "restore" || a.Action == "maximize") && s.Captured.WindowHandle == 0 {
		return protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone,
			"window actions require a window-scoped snapshot", "Observe the target window by title.", nil)
	}
	return nil
}

func (w *Worker) batch(ctx context.Context, p protocol.GUIBatchParams) (*workerBatchResult, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if p.TimeoutMs == 0 {
		p.TimeoutMs = protocol.DefaultGUIBatchTimeoutMs
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(p.TimeoutMs)*time.Millisecond)
	defer cancel()
	var out workerBatchResult
	result := &out.Result
	result.RequestID = p.RequestID
	result.Results = make([]protocol.GUIActResult, 0, len(p.Actions))
	// Serialize the whole plan against both single actions and other batches.
	// A pause, a human input callback or a status check never takes this gate.
	select {
	case w.actionGate <- struct{}{}:
		defer func() { <-w.actionGate }()
	case <-ctx.Done():
		return nil, batchError(0, *result, checkActionContext(ctx))
	}
	w.mu.Lock()
	snap := w.snapshots[p.SnapshotID]
	held, mainControl := w.heldLocked(), w.mainControlLocked()
	w.mu.Unlock()
	if held {
		return nil, batchError(0, *result, localHoldError())
	}
	if snap == nil || (p.SessionEpoch != "" && snap.SessionEpoch != p.SessionEpoch) {
		return nil, batchError(0, *result, protocol.StaleGUIRefError("snapshot or session epoch is stale", nil))
	}
	background := w.desktopMode() == "background"
	for i, a := range p.Actions {
		if err := validateBatchTarget(snap, a, background, mainControl); err != nil {
			return nil, batchError(i, *result, err)
		}
	}
	for i, a := range p.Actions {
		if err := checkActionContext(ctx); err != nil {
			return nil, batchError(i, *result, err)
		}
		a.SnapshotID, a.SessionEpoch = p.SnapshotID, snap.SessionEpoch
		a.ObserveAfter = p.ObserveAfter && i == len(p.Actions)-1
		step, raw, err := w.actLocked(ctx, a)
		if err != nil {
			return nil, batchError(i, *result, err)
		}
		result.ObservedAfter, out.RawImage = step.ObservedAfter, raw
		step.ObservedAfter = nil
		result.Results = append(result.Results, *step)
		if !step.Delivered {
			return nil, batchError(i, *result, protocol.OutcomeUnknownError("input delivery was not confirmed", nil))
		}
		result.Completed++
		if step.HumanYielded || step.FocusRestoreFailed {
			return nil, batchError(i, *result, protocol.NewError(protocol.ErrCapabilityUnavailable, false,
				protocol.SideEffectApplied, "desktop control was interrupted after delivery",
				"Check desktop status before continuing. Do not repeat delivered actions.",
				map[string]any{"human_yielded": step.HumanYielded, "focus_restore_failed": step.FocusRestoreFailed}))
		}
	}
	return &out, nil
}
