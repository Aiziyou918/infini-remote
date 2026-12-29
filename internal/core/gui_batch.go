package core

import (
	"context"
	"errors"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Record the entire batch, including failures after partial delivery. Replaying
// individual steps could duplicate an action whose acknowledgement was lost.
func (s *Server) rpcGUIBatch(ctx context.Context, p protocol.GUIBatchParams) (*protocol.GUIBatchResult, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	hash, err := CanonicalParamsHash("gui.batch", p)
	if err != nil {
		return nil, err
	}
	entry, existing, replayed, err := s.ledger.AcquireRequest(ctx, p.RequestID, "gui.batch", hash)
	if err != nil {
		return nil, err
	}
	if replayed {
		var result protocol.GUIBatchResult
		if err := replayRecord(existing, &result); err != nil {
			return nil, err
		}
		return &result, nil
	}
	result, err := s.guiMgr.Batch(ctx, p)
	if err != nil {
		var rpcErr *protocol.RPCError
		if !errors.As(err, &rpcErr) {
			rpcErr = protocol.OutcomeUnknownError(err.Error(), nil)
		}
		if rpcErr.Details == nil {
			rpcErr.Details = make(map[string]any)
		}
		rpcErr.Details["request_id"] = p.RequestID
		_ = s.ledger.FinishRequest(p.RequestID, entry, "failed", nil, rpcErr, "")
		return nil, rpcErr
	}
	result.RequestID = p.RequestID
	if err := s.ledger.FinishRequest(p.RequestID, entry, "applied", result, nil, ""); err != nil {
		return nil, protocol.NewError(protocol.ErrInternal, false, protocol.SideEffectApplied,
			"GUI batch completed but its result could not be recorded", "Do not replay the actions.",
			map[string]any{"request_id": p.RequestID, "completed": result.Completed, "results": result.Results})
	}
	return result, nil
}
