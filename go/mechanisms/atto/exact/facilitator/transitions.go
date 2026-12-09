package facilitator

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
)

const cleanupTimeout = 5 * time.Second

func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

func (s *ExactAttoScheme) releaseInFlight(ctx context.Context, key atto.AttoSettlementKey, id string) bool {
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	for attempt := range 2 {
		if err := s.store.Release(cctx, key, id); err == nil {
			return true
		}
		if current, err := s.store.Get(cctx, key); err == nil {
			if current == nil || current.ID != id {
				return true
			}
			if current.State != atto.InFlight {
				return false
			}
		}
		if attempt == 1 {
			return false
		}
	}
	return false
}

func (s *ExactAttoScheme) promoteToPending(ctx context.Context, key atto.AttoSettlementKey, id string) string {
	applied, err := s.store.Transition(ctx, key, id, atto.InFlight, atto.Pending, "")
	if err == nil {
		if applied {
			return ""
		}
		return "duplicate_settlement"
	}
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	current, err := s.store.Get(cctx, key)
	if err != nil || current == nil {
		return "unexpected_settle_error"
	}
	if current.ID != id {
		return "duplicate_settlement"
	}
	switch current.State {
	case atto.Pending:
		return ""
	case atto.InFlight:
		s.releaseInFlight(ctx, key, id)
		return "unexpected_settle_error"
	default:
		return "duplicate_settlement"
	}
}

func (s *ExactAttoScheme) rejectUnsubmittedPending(ctx context.Context, key atto.AttoSettlementKey, id, successReason string) string {
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	resolutionID := uuid.NewString()
	for range 2 {
		applied, err := s.store.Transition(cctx, key, id, atto.Pending, atto.Rejected, resolutionID)
		if err == nil {
			if applied {
				return successReason
			}
			return "duplicate_settlement"
		}
		current, err := s.store.Get(cctx, key)
		if err != nil || current == nil {
			return "unexpected_settle_error"
		}
		if current.ID != id {
			return "duplicate_settlement"
		}
		if current.State == atto.Rejected && current.ResolutionID == resolutionID {
			return successReason
		}
		if current.State != atto.Pending {
			return "duplicate_settlement"
		}
	}
	return "unexpected_settle_error"
}

func (s *ExactAttoScheme) finishPending(ctx context.Context, key atto.AttoSettlementKey, id string, state atto.AttoSettlementState) string {
	reason := ""
	if state == atto.Rejected {
		reason = "invalid_exact_atto_chain_state"
	}
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	resolutionID := uuid.NewString()
	applied, err := s.store.Transition(cctx, key, id, atto.Pending, state, resolutionID)
	if err == nil {
		if applied {
			return reason
		}
		return "duplicate_settlement"
	}

	// Only the winning terminal transition may report its outcome after a lost acknowledgment.
	current, err := s.store.Get(cctx, key)
	if err != nil {
		return "settlement_pending"
	}
	if current != nil && current.ID == id {
		if current.State == state && current.ResolutionID == resolutionID {
			return reason
		}
		if current.State == atto.Pending {
			return "settlement_pending"
		}
	}
	return "duplicate_settlement"
}
