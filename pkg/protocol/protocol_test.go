package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestErrorSerializationAndSideEffects(t *testing.T) {
	cases := []struct {
		err      *RPCError
		wantCode ErrorCode
		wantSE   SideEffectState
	}{
		{ConflictError("hash mismatch", map[string]any{"current_hash": "abc"}), ErrConflict, SideEffectNone},
		{WaitTimeoutError("job-1", "timed out waiting"), ErrWaitTimeout, SideEffectApplied},
		{ExecTimeoutError("job-1", "timeout", nil), ErrExecTimeout, SideEffectApplied},
		{OutcomeUnknownError("crash window", map[string]any{"job_id": "job-2"}), ErrOutcomeUnknown, SideEffectUnknown},
		{IdempotencyMismatchError("req-1"), ErrIdempotencyMismatch, SideEffectNone},
		{CapabilityUnavailableError("gui_input", CapabilityStatus{State: CapSessionUnavailable, Reason: "session 0"}), ErrCapabilityUnavailable, SideEffectNone},
		{StaleGUIRefError("window moved", nil), ErrStaleGUIRef, SideEffectNone},
	}

	for _, tc := range cases {
		raw, err := json.Marshal(tc.err)
		if err != nil {
			t.Fatalf("marshal %s: %v", tc.wantCode, err)
		}
		var got RPCError
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.wantCode, err)
		}
		if got.Code != tc.wantCode {
			t.Fatalf("code mismatch: got %q want %q", got.Code, tc.wantCode)
		}
		if got.SideEffectState != tc.wantSE {
			t.Fatalf("side_effect_state mismatch for %s: got %q want %q", tc.wantCode, got.SideEffectState, tc.wantSE)
		}
		if got.RecoveryHint == "" {
			t.Fatalf("expected recovery hint for %s", tc.wantCode)
		}
		if !strings.Contains(got.Error(), string(tc.wantCode)) {
			t.Fatalf("Error() missing code: %s", got.Error())
		}
	}
}
