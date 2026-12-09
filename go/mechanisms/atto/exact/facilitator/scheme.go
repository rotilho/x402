// Package facilitator verifies and relays native Atto exact payments.
package facilitator

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/extensions/paymentidentifier"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	"github.com/x402-foundation/x402/go/v2/types"
)

// RecoveryBindingResolver binds the authenticated caller to the original application operation.
type RecoveryBindingResolver func(context.Context, types.PaymentPayload, types.PaymentRequirements, *x402.FacilitatorContext) (atto.AttoRecoveryBinding, error)

type Options struct {
	Node               atto.AttoNodeClient
	Store              atto.AttoSettlementStore
	Networks           []string
	EnableRecovery     bool
	GetRecoveryBinding RecoveryBindingResolver
}

type ExactAttoScheme struct {
	node               atto.AttoNodeClient
	store              atto.AttoSettlementStore
	networks           []string
	enableRecovery     bool
	getRecoveryBinding RecoveryBindingResolver
	now                func() time.Time
}

var _ x402.SchemeNetworkFacilitator = (*ExactAttoScheme)(nil)

func NewExactAttoScheme(options Options) (*ExactAttoScheme, error) {
	if isNil(options.Store) {
		return nil, errors.New("an AttoSettlementStore is required")
	}
	if isNil(options.Node) {
		return nil, errors.New("an Atto node client is required")
	}
	if options.EnableRecovery {
		durable, ok := options.Store.(atto.DurableAttoSettlementStore)
		if !ok || !durable.Durable() || options.GetRecoveryBinding == nil {
			return nil, errors.New("recovery requires a durable Atto settlement store and a binding resolver")
		}
	}
	return &ExactAttoScheme{
		node: options.Node, store: options.Store, networks: slices.Clone(options.Networks),
		enableRecovery: options.EnableRecovery, getRecoveryBinding: options.GetRecoveryBinding, now: time.Now,
	}, nil
}

func isNil(value interface{}) bool {
	if value == nil {
		return true
	}
	switch reflected := reflect.ValueOf(value); reflected.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
		return reflected.IsNil()
	default:
		return false
	}
}

func (*ExactAttoScheme) Scheme() string                               { return atto.SchemeExact }
func (*ExactAttoScheme) CaipFamily() string                           { return atto.CAIPFamily }
func (*ExactAttoScheme) GetExtra(x402.Network) map[string]interface{} { return nil }
func (*ExactAttoScheme) GetSigners(x402.Network) []string             { return []string{} }

func invalid(reason, payer string) *x402.VerifyResponse {
	return &x402.VerifyResponse{InvalidReason: reason, Payer: payer}
}

func (s *ExactAttoScheme) Verify(ctx context.Context, payload types.PaymentPayload, req types.PaymentRequirements, fctx *x402.FacilitatorContext) (*x402.VerifyResponse, error) {
	return s.verify(ctx, payload, req, fctx), nil
}

func (s *ExactAttoScheme) verify(ctx context.Context, payload types.PaymentPayload, req types.PaymentRequirements, fctx *x402.FacilitatorContext) *x402.VerifyResponse {
	checked, reason := validateOffline(payload, req, s.networks, len(s.networks) > 0)
	if reason != "" {
		return invalid(reason, checked.payer)
	}
	checkedResult := func(reason string) *x402.VerifyResponse {
		return &x402.VerifyResponse{IsValid: reason == "", Payer: checked.payer, InvalidReason: reason}
	}
	claim, err := s.store.Get(ctx, checked.key)
	if err != nil {
		return checkedResult("unexpected_verify_error")
	}
	if claim == nil || claim.State == atto.Rejected {
		reason, err = s.preflight(ctx, checked, req.MaxTimeoutSeconds)
		if err != nil {
			reason = "unexpected_verify_error"
		} else if reason == "" && claim != nil {
			reason = "invalid_exact_atto_chain_state"
		}
		return checkedResult(reason)
	}
	if claim.State == atto.InFlight {
		return checkedResult("unexpected_verify_error")
	}

	recovery, err := s.recoveryBinding(ctx, payload, req, fctx)
	if err != nil {
		return checkedResult("unexpected_verify_error")
	}
	mayRecover := claim.Terms == checked.terms && recovery != nil && recovery.Identifier != "" &&
		matchesAttribution(claim.Recovery, recovery)
	if claim.State == atto.Confirmed && !mayRecover {
		return checkedResult("invalid_exact_atto_chain_state")
	}
	confirmed, err := s.observeConfirmation(ctx, checked.key)
	if err != nil {
		return checkedResult("unexpected_verify_error")
	}
	if confirmed && mayRecover {
		result := checkedResult("invalid_exact_atto_already_settled")
		result.Extra = map[string]interface{}{"transaction": checked.key.Hash, "network": checked.key.Network}
		return result
	}
	if confirmed || claim.State == atto.Confirmed {
		return checkedResult("invalid_exact_atto_chain_state")
	}
	return checkedResult("unexpected_verify_error")
}

func (s *ExactAttoScheme) Settle(ctx context.Context, payload types.PaymentPayload, req types.PaymentRequirements, fctx *x402.FacilitatorContext) (*x402.SettleResponse, error) {
	checked, reason := validateOffline(payload, req, s.networks, len(s.networks) > 0)
	if reason != "" {
		return &x402.SettleResponse{ErrorReason: reason, Network: x402.Network(req.Network), Payer: checked.payer}, nil
	}
	reason = s.settle(ctx, checked, payload, req, fctx)
	result := &x402.SettleResponse{Success: reason == "", ErrorReason: reason, Network: x402.Network(checked.key.Network), Payer: checked.payer}
	if result.Success || reason == "settlement_pending" {
		result.Transaction = checked.key.Hash
	}
	return result, nil
}

func (s *ExactAttoScheme) settle(ctx context.Context, checked verifiedPayment, payload types.PaymentPayload, req types.PaymentRequirements, fctx *x402.FacilitatorContext) string {
	key := checked.key
	existing, err := s.store.Get(ctx, key)
	if err != nil {
		return "unexpected_settle_error"
	}
	if existing != nil && existing.State != atto.Pending {
		return "duplicate_settlement"
	}

	recovery, err := s.recoveryBinding(ctx, payload, req, fctx)
	if err != nil || (s.enableRecovery && recovery == nil && existing == nil) {
		return "unexpected_settle_error"
	}
	if existing != nil {
		return s.resumePending(ctx, checked, existing, recovery)
	}
	if ctx.Err() != nil {
		return "unexpected_settle_error"
	}

	claim := atto.AttoSettlementClaim{ID: uuid.NewString(), State: atto.InFlight, Terms: checked.terms, Recovery: recovery}
	taken, err := s.store.Claim(ctx, key, claim)
	if err != nil {
		if !errors.Is(err, atto.ErrSettlementStoreFull) {
			// A store can insert the claim and lose the acknowledgment.
			s.releaseInFlight(ctx, key, claim.ID)
		}
		return "unexpected_settle_error"
	}
	if taken != nil {
		return "duplicate_settlement"
	}

	// Recheck the frontier after claiming, including after a terminal record was evicted.
	reason, err := s.preflight(ctx, checked, req.MaxTimeoutSeconds)
	if err != nil || reason != "" {
		released := s.releaseInFlight(ctx, key, claim.ID)
		if err != nil || !released {
			return "unexpected_settle_error"
		}
		return reason
	}
	if reason := s.promoteToPending(ctx, key, claim.ID); reason != "" {
		return reason
	}

	// Resolve expired or canceled claims before calling SubmitTransaction so no unsent claim stays pending.
	if atto.DeadlineExceeded(checked.payment.Timestamp, s.now().UnixMilli(), req.MaxTimeoutSeconds) {
		return s.rejectUnsubmittedPending(ctx, key, claim.ID, "invalid_exact_atto_timestamp")
	}
	if ctx.Err() != nil {
		return s.rejectUnsubmittedPending(ctx, key, claim.ID, "unexpected_settle_error")
	}
	return s.broadcast(ctx, checked, claim.ID)
}

func (s *ExactAttoScheme) resumePending(ctx context.Context, checked verifiedPayment, claim *atto.AttoSettlementClaim, recovery *atto.AttoSettlementAttribution) string {
	if claim.State != atto.Pending || claim.Terms != checked.terms ||
		((s.enableRecovery || claim.Recovery != nil || recovery != nil) && !matchesAttribution(claim.Recovery, recovery)) {
		return "duplicate_settlement"
	}
	return s.reconcilePending(ctx, checked, claim.ID)
}

func matchesAttribution(original, supplied *atto.AttoSettlementAttribution) bool {
	return original != nil && supplied != nil && *original == *supplied
}

func parsePaymentIdentifier(raw interface{}) (string, bool) {
	switch ext := raw.(type) {
	case paymentidentifier.PaymentIdentifierExtension:
		return validatePaymentIdentifierInfo(ext.Info)
	case *paymentidentifier.PaymentIdentifierExtension:
		if ext == nil {
			return "", false
		}
		return validatePaymentIdentifierInfo(ext.Info)
	case map[string]interface{}:
		info, _ := ext["info"].(map[string]interface{})
		required, ok := info["required"].(bool)
		if !ok {
			return "", false
		}
		id, present := info["id"]
		if !present {
			return "", !required
		}
		identifier, ok := id.(string)
		if !ok || !paymentidentifier.IsValidPaymentID(identifier) {
			return "", false
		}
		return identifier, true
	default:
		return "", false
	}
}

func validatePaymentIdentifierInfo(info paymentidentifier.PaymentIdentifierInfo) (string, bool) {
	if info.ID == "" {
		return "", !info.Required
	}
	if !paymentidentifier.IsValidPaymentID(info.ID) {
		return "", false
	}
	return info.ID, true
}

func (s *ExactAttoScheme) recoveryBinding(ctx context.Context, payload types.PaymentPayload, req types.PaymentRequirements, fctx *x402.FacilitatorContext) (*atto.AttoSettlementAttribution, error) {
	if !s.enableRecovery {
		return nil, nil
	}
	var identifier string
	if raw, present := payload.Extensions[paymentidentifier.PAYMENT_IDENTIFIER]; present {
		var ok bool
		identifier, ok = parsePaymentIdentifier(raw)
		if !ok {
			return nil, nil
		}
	}

	binding, err := s.getRecoveryBinding(ctx, payload, req, fctx)
	if err != nil || binding.CallerScope == "" || binding.RequestBinding == "" {
		return nil, err
	}
	return &atto.AttoSettlementAttribution{AttoRecoveryBinding: binding, Identifier: identifier}, nil
}

func (s *ExactAttoScheme) preflight(ctx context.Context, checked verifiedPayment, timeoutSeconds int) (string, error) {
	account, err := s.node.GetAccount(ctx, checked.key.Network, atto.Hex(checked.payment.PublicKey))
	if err != nil {
		return "", err
	}
	return atto.ValidateAccountState(checked.payment.DecodedBlock, account, s.now().UnixMilli(), timeoutSeconds), nil
}

func matchesConfirmation(key atto.AttoSettlementKey, transaction *atto.Transaction) (bool, error) {
	if transaction == nil {
		return false, nil
	}
	payment, err := atto.DecodeTransaction(*transaction, key.Network)
	if err != nil {
		return false, err
	}
	if atto.Hex(payment.Hash[:]) != key.Hash {
		return false, errors.New("the Atto confirmation hash does not match")
	}
	return true, nil
}

func (s *ExactAttoScheme) observeConfirmation(ctx context.Context, key atto.AttoSettlementKey) (bool, error) {
	transaction, err := s.node.GetTransaction(ctx, key.Network, key.Hash)
	if err != nil {
		return false, err
	}
	return matchesConfirmation(key, transaction)
}

func (s *ExactAttoScheme) broadcast(ctx context.Context, checked verifiedPayment, claimID string) string {
	key := checked.key
	tx, err := s.node.SubmitTransaction(ctx, key.Network, checked.payment.Transaction)
	if err == nil {
		if confirmed, _ := matchesConfirmation(key, tx); confirmed {
			return s.finishPending(ctx, key, claimID, atto.Confirmed)
		}
	}
	// The node may have accepted the SEND even when the response failed.
	return s.reconcilePending(ctx, checked, claimID)
}

func (s *ExactAttoScheme) reconcilePending(ctx context.Context, checked verifiedPayment, claimID string) string {
	key := checked.key
	confirmed, err := s.observeConfirmation(ctx, key)
	if err != nil {
		return "settlement_pending"
	}
	if confirmed {
		return s.finishPending(ctx, key, claimID, atto.Confirmed)
	}
	account, err := s.node.GetAccount(ctx, key.Network, atto.Hex(checked.payment.PublicKey))
	if err != nil || account == nil || account.Height < checked.payment.Height {
		return "settlement_pending"
	}
	if account.Height == checked.payment.Height && !strings.EqualFold(account.LastTransactionHash, key.Hash) {
		return s.finishPending(ctx, key, claimID, atto.Rejected)
	}

	// The frontier can advance after the first history lookup.
	confirmed, err = s.observeConfirmation(ctx, key)
	if err != nil {
		return "settlement_pending"
	}
	if confirmed {
		return s.finishPending(ctx, key, claimID, atto.Confirmed)
	}
	if account.Height > checked.payment.Height {
		return s.finishPending(ctx, key, claimID, atto.Rejected)
	}
	return "settlement_pending"
}
