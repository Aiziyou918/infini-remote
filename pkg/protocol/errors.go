package protocol

import "fmt"

// SideEffectState describes what is known about whether an operation's side effect occurred.
type SideEffectState string

const (
	SideEffectNone    SideEffectState = "none"
	SideEffectApplied SideEffectState = "applied"
	SideEffectUnknown SideEffectState = "unknown"
)

// ErrorCode defines stable machine-readable error codes shared by CLI, JSON, and MCP.
type ErrorCode string

const (
	ErrConflict              ErrorCode = "E_CONFLICT"
	ErrWaitTimeout           ErrorCode = "E_WAIT_TIMEOUT"
	ErrExecTimeout           ErrorCode = "E_EXEC_TIMEOUT"
	ErrOutcomeUnknown        ErrorCode = "E_OUTCOME_UNKNOWN"
	ErrIdempotencyMismatch   ErrorCode = "E_IDEMPOTENCY_MISMATCH"
	ErrCapabilityUnavailable ErrorCode = "E_CAPABILITY_UNAVAILABLE"
	ErrStaleGUIRef           ErrorCode = "E_STALE_GUI_REF"
	ErrOutsideWorkspace      ErrorCode = "E_OUTSIDE_WORKSPACE"
	ErrNotFound              ErrorCode = "E_NOT_FOUND"
	ErrNotUnique             ErrorCode = "E_NOT_UNIQUE"
	ErrPermissionDenied      ErrorCode = "E_PERMISSION_DENIED"
	ErrInvalidParams         ErrorCode = "E_INVALID_PARAMS"
	ErrVersionMismatch       ErrorCode = "E_VERSION_MISMATCH"
	ErrConnect               ErrorCode = "E_CONNECT"
	ErrInternal              ErrorCode = "E_INTERNAL"
)

// RPCError is the canonical structured error returned across RPC, CLI --json, and MCP.
type RPCError struct {
	Code            ErrorCode       `json:"code"`
	Retryable       bool            `json:"retryable"`
	SideEffectState SideEffectState `json:"side_effect_state"`
	Message         string          `json:"message"`
	RecoveryHint    string          `json:"recovery_hint,omitempty"`
	Details         map[string]any  `json:"details,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	if e.RecoveryHint != "" {
		return fmt.Sprintf("%s (%s): %s [%s]", e.Code, e.SideEffectState, e.Message, e.RecoveryHint)
	}
	return fmt.Sprintf("%s (%s): %s", e.Code, e.SideEffectState, e.Message)
}

func NewError(code ErrorCode, retryable bool, sideEffect SideEffectState, msg, hint string, details map[string]any) *RPCError {
	return &RPCError{
		Code:            code,
		Retryable:       retryable,
		SideEffectState: sideEffect,
		Message:         msg,
		RecoveryHint:    hint,
		Details:         details,
	}
}

func ConflictError(msg string, details map[string]any) *RPCError {
	return NewError(
		ErrConflict,
		false,
		SideEffectNone,
		msg,
		"Read the current file hash and context snippet, then resubmit a revised patch.",
		details,
	)
}

func WaitTimeoutError(jobID string, msg string) *RPCError {
	return NewError(
		ErrWaitTimeout,
		true,
		SideEffectApplied,
		msg,
		"Job is still running; call job.wait, job.inspect, or job.logs with job_id.",
		map[string]any{"job_id": jobID},
	)
}

func ExecTimeoutError(jobID, reason string, details map[string]any) *RPCError {
	if details == nil {
		details = map[string]any{}
	}
	details["job_id"] = jobID
	details["exit_reason"] = reason
	return NewError(
		ErrExecTimeout,
		false,
		SideEffectApplied,
		"job exceeded execution_timeout_ms and was terminated",
		"Inspect terminal state and tail logs using job.logs or job.inspect.",
		details,
	)
}

func OutcomeUnknownError(msg string, details map[string]any) *RPCError {
	return NewError(
		ErrOutcomeUnknown,
		false,
		SideEffectUnknown,
		msg,
		"Inspect state via job.inspect, re-read target file, or re-run gui.observe before retrying.",
		details,
	)
}

func IdempotencyMismatchError(requestID string) *RPCError {
	return NewError(
		ErrIdempotencyMismatch,
		false,
		SideEffectNone,
		fmt.Sprintf("request_id %q was previously used with different parameters", requestID),
		"Verify the prior request or generate a fresh request_id for a new logical operation.",
		map[string]any{"request_id": requestID},
	)
}

func CapabilityUnavailableError(capName string, status CapabilityStatus) *RPCError {
	return NewError(
		ErrCapabilityUnavailable,
		false,
		SideEffectNone,
		fmt.Sprintf("capability %q is %s: %s", capName, status.State, status.Reason),
		"Grant required permissions, switch host runtime mode, or fall back to text workflow.",
		map[string]any{
			"capability": capName,
			"state":      status.State,
			"reason":     status.Reason,
			"details":    status.Details,
		},
	)
}

func StaleGUIRefError(msg string, details map[string]any) *RPCError {
	return NewError(
		ErrStaleGUIRef,
		false,
		SideEffectNone,
		msg,
		"Call gui.observe to obtain a fresh snapshot, session_epoch, and control references.",
		details,
	)
}
