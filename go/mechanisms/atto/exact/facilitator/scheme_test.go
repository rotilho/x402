package facilitator

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/extensions/paymentidentifier"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	"github.com/x402-foundation/x402/go/v2/types"
)

var errUnavailable = errors.New("unavailable")

const previous = "A0A1A2A3A4A5A6A7A8A9AAABACADAEAFB0B1B2B3B4B5B6B7B8B9BABBBCBDBEBF"
const timestamp = 1789732800000

type testNode struct {
	account                            func() (*atto.Account, error)
	lookup                             func() (*atto.Transaction, error)
	submit                             func(atto.Transaction) (*atto.Transaction, error)
	accountReads, lookups, submissions atomic.Int32
}

func (n *testNode) GetAccount(context.Context, string, string) (*atto.Account, error) {
	n.accountReads.Add(1)
	return n.account()
}
func (n *testNode) GetTransaction(context.Context, string, string) (*atto.Transaction, error) {
	n.lookups.Add(1)
	return n.lookup()
}
func (n *testNode) SubmitTransaction(_ context.Context, _ string, tx atto.Transaction) (*atto.Transaction, error) {
	n.submissions.Add(1)
	return n.submit(tx)
}

type testStore struct {
	atto.AttoSettlementStore
	get        func(atto.AttoSettlementKey) (*atto.AttoSettlementClaim, error)
	claim      func(atto.AttoSettlementKey, atto.AttoSettlementClaim) (*atto.AttoSettlementClaim, error)
	transition func(atto.AttoSettlementKey, string, atto.AttoSettlementState, atto.AttoSettlementState, string) (bool, error)
	release    func(atto.AttoSettlementKey, string) error
}

func (*testStore) Durable() bool { return true }

func (s *testStore) Get(ctx context.Context, key atto.AttoSettlementKey) (*atto.AttoSettlementClaim, error) {
	if s.get != nil {
		return s.get(key)
	}
	return s.AttoSettlementStore.Get(ctx, key)
}
func (s *testStore) Claim(ctx context.Context, key atto.AttoSettlementKey, claim atto.AttoSettlementClaim) (*atto.AttoSettlementClaim, error) {
	if s.claim != nil {
		return s.claim(key, claim)
	}
	return s.AttoSettlementStore.Claim(ctx, key, claim)
}
func (s *testStore) Transition(ctx context.Context, key atto.AttoSettlementKey, id string, from, to atto.AttoSettlementState, resolutionID string) (bool, error) {
	if s.transition != nil {
		return s.transition(key, id, from, to, resolutionID)
	}
	return s.AttoSettlementStore.Transition(ctx, key, id, from, to, resolutionID)
}
func (s *testStore) Release(ctx context.Context, key atto.AttoSettlementKey, id string) error {
	if s.release != nil {
		return s.release(key, id)
	}
	return s.AttoSettlementStore.Release(ctx, key, id)
}

type harness struct {
	scheme  *ExactAttoScheme
	node    *testNode
	store   *testStore
	memory  *atto.InMemoryAttoSettlementStore
	payload types.PaymentPayload
	req     types.PaymentRequirements
	tx      atto.Transaction
	key     atto.AttoSettlementKey
	account atto.Account
	clock   atomic.Int64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	payerKey := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender, _ := atto.EncodeAddress(payerKey[32:])
	payee, _ := atto.EncodeAddress([]byte(strings.Repeat("x", 32)))
	block, err := atto.DecodeBlock(atto.SendBlock{
		Type: "SEND", Network: "LOCAL", Algorithm: "V1", Address: sender, ReceiverAddress: payee,
		Previous: previous, Timestamp: "1789732800000", Height: "2", Balance: "9500000000", Amount: "500000000",
	}, atto.NetworkLocal)
	if err != nil {
		t.Fatal(err)
	}
	tx := atto.Transaction{Block: block.Block, Signature: atto.Hex(ed25519.Sign(payerKey, block.Hash[:])), Work: "ABCF000000000000"}
	req := types.PaymentRequirements{
		Scheme: "exact", Network: atto.NetworkLocal, Asset: atto.Asset, Amount: tx.Block.Amount,
		PayTo: payee, MaxTimeoutSeconds: 60,
	}
	h := &harness{
		tx: tx, req: req, key: atto.AttoSettlementKey{Network: req.Network, Hash: atto.Hex(block.Hash[:])},
		account: atto.Account{Height: 1, Balance: 10_000_000_000, LastTransactionHash: previous, LastTransactionTimestamp: timestamp - 1},
		payload: types.PaymentPayload{X402Version: 2, Accepted: req, Payload: map[string]interface{}{"transaction": tx}},
	}
	h.memory, _ = atto.NewInMemoryAttoSettlementStore(4)
	h.store = &testStore{AttoSettlementStore: h.memory}
	h.node = &testNode{
		account: func() (*atto.Account, error) { return &h.account, nil },
		lookup:  func() (*atto.Transaction, error) { return nil, nil },
		submit:  func(tx atto.Transaction) (*atto.Transaction, error) { return &tx, nil },
	}
	h.configure(t, false, nil)
	return h
}

func (h *harness) configure(t *testing.T, recovery bool, binding RecoveryBindingResolver) {
	t.Helper()
	var err error
	h.scheme, err = NewExactAttoScheme(Options{Node: h.node, Store: h.store, EnableRecovery: recovery, GetRecoveryBinding: binding})
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Store(timestamp)
	h.scheme.now = func() time.Time { return time.UnixMilli(h.clock.Load()) }
}

func (h *harness) seed(t *testing.T, state atto.AttoSettlementState, recovery *atto.AttoSettlementAttribution) *atto.AttoSettlementClaim {
	t.Helper()
	claim := atto.AttoSettlementClaim{ID: "first", State: atto.InFlight, Terms: paymentTerms(h.req), Recovery: recovery}
	if taken, err := h.memory.Claim(t.Context(), h.key, claim); taken != nil || err != nil {
		t.Fatalf("seed claim: %+v %v", taken, err)
	}
	if state != atto.InFlight {
		if ok, err := h.memory.Transition(t.Context(), h.key, claim.ID, atto.InFlight, atto.Pending, ""); !ok || err != nil {
			t.Fatalf("seed pending: %v", err)
		}
	}
	if state == atto.Confirmed || state == atto.Rejected {
		if ok, err := h.memory.Transition(t.Context(), h.key, claim.ID, atto.Pending, state, "first-resolution"); !ok || err != nil {
			t.Fatalf("seed terminal: %v", err)
		}
	}
	got, _ := h.memory.Get(t.Context(), h.key)
	return got
}

func (h *harness) settle(t *testing.T, reason string) *x402.SettleResponse {
	t.Helper()
	got, err := h.scheme.Settle(t.Context(), h.payload, h.req, nil)
	if err != nil || got.ErrorReason != reason || got.Success != (reason == "") {
		t.Fatalf("settle %+v: %v, want %q", got, err, reason)
	}
	wantHash := ""
	if reason == "" || reason == "settlement_pending" {
		wantHash = h.key.Hash
	}
	if got.Transaction != wantHash || string(got.Network) != h.req.Network {
		t.Fatalf("settle returned wrong payment key: %+v", got)
	}
	return got
}

func (h *harness) verify(t *testing.T, reason string) *x402.VerifyResponse {
	t.Helper()
	got, err := h.scheme.Verify(t.Context(), h.payload, h.req, nil)
	if err != nil || got.InvalidReason != reason || got.IsValid != (reason == "") {
		t.Fatalf("verify %+v: %v, want %q", got, err, reason)
	}
	return got
}

func TestFacilitatorConstructionAndMetadata(t *testing.T) {
	h := newHarness(t)
	for _, options := range []Options{
		{}, {Node: h.node, Store: (*testStore)(nil)}, {Store: h.store}, {Store: h.store, Node: (*testNode)(nil)},
		{Node: h.node, Store: h.memory, EnableRecovery: true}, {Node: h.node, Store: h.store, EnableRecovery: true},
	} {
		if _, err := NewExactAttoScheme(options); err == nil {
			t.Errorf("accepted missing configuration %+v", options)
		}
	}
	if h.scheme.Scheme() != "exact" || h.scheme.CaipFamily() != "atto:*" || h.scheme.GetExtra(atto.NetworkLocal) != nil ||
		len(h.scheme.GetSigners(atto.NetworkLocal)) != 0 {
		t.Fatal("invalid supported metadata")
	}
}

func TestValidationReasonsInOrder(t *testing.T) {
	for _, tt := range []struct {
		reason string
		mutate func(*harness)
	}{
		{"invalid_x402_version", func(h *harness) { h.payload.X402Version = 1; h.req.Scheme = "other" }},
		{"invalid_scheme", func(h *harness) { h.req.Scheme = "other"; h.req.Network = "bad" }},
		{"invalid_network", func(h *harness) { h.req.Network = "atto:other"; h.req.Amount = "0" }},
		{"invalid_network", func(h *harness) { h.req.Network = atto.NetworkLive; h.req.Amount = "0" }},
		{"invalid_payment_requirements", func(h *harness) { h.req.Asset = "bad"; h.payload.Payload = nil }},
		{"invalid_payment_requirements", func(h *harness) { h.req.PayTo = "bad" }},
		{"invalid_payment_requirements", func(h *harness) { h.req.Amount = "050" }},
		{"invalid_payment_requirements", func(h *harness) { h.req.MaxTimeoutSeconds = 0 }},
		{"invalid_payment_requirements", func(h *harness) { h.req.Extra = map[string]interface{}{"assetTransferMethod": nil} }},
		{"invalid_payment_requirements", func(h *harness) { h.req.Extra = map[string]interface{}{"paymentFlow": "upfront"} }},
		{"invalid_payment_requirements", func(h *harness) { h.payload.Accepted.Amount = "0" }},
		{"invalid_payment_requirements", func(h *harness) { h.payload.Accepted.Amount = "500000001" }},
		{"invalid_payload", func(h *harness) { h.payload.Payload["transaction"] = nil }},
		{"invalid_payload", func(h *harness) { h.payload.Payload["transaction"] = make(chan int) }},
		{"invalid_exact_atto_recipient_mismatch", func(h *harness) {
			h.req.PayTo = h.tx.Block.Address
			h.payload.Accepted = h.req
			h.tx.Block.Amount = "1"
			h.payload.Payload["transaction"] = h.tx
		}},
		{"invalid_exact_atto_amount_mismatch", func(h *harness) { h.tx.Block.Amount = "1"; h.payload.Payload["transaction"] = h.tx }},
		{"invalid_exact_atto_signature", func(h *harness) {
			h.tx.Signature = strings.Repeat("00", 64)
			h.tx.Work = "0000000000000000"
			h.payload.Payload["transaction"] = h.tx
		}},
		{"invalid_exact_atto_pow", func(h *harness) { h.tx.Work = "0000000000000000"; h.payload.Payload["transaction"] = h.tx }},
	} {
		t.Run(tt.reason, func(t *testing.T) {
			h := newHarness(t)
			tt.mutate(h)
			h.verify(t, tt.reason)
			h.settle(t, tt.reason)
			if h.node.accountReads.Load() != 0 || h.node.lookups.Load() != 0 || h.node.submissions.Load() != 0 {
				t.Fatal("validation accessed canonical state before checking the transaction")
			}
		})
	}
}

func TestFreshVerifyAndSettle(t *testing.T) {
	h := newHarness(t)
	h.payload.Accepted.Extra = map[string]interface{}{"assetTransferMethod": "native", "paymentFlow": "authorization"}
	if got := h.verify(t, ""); got.Payer != h.tx.Block.Address {
		t.Fatalf("wrong payer: %+v", got)
	}
	if claim, _ := h.memory.Get(t.Context(), h.key); claim != nil {
		t.Fatal("verify inserted a claim")
	}
	h.settle(t, "")
	h.settle(t, "duplicate_settlement")
	h.verify(t, "invalid_exact_atto_chain_state")
	if h.node.submissions.Load() != 1 || h.node.lookups.Load() != 0 {
		t.Fatal("replay touched node")
	}
}

func TestPreflightFailureReleasesClaim(t *testing.T) {
	for _, tt := range []struct {
		name, verify, settle string
		change               func(*harness)
	}{
		{"node unavailable", "unexpected_verify_error", "unexpected_settle_error", func(h *harness) { h.node.account = func() (*atto.Account, error) { return nil, errUnavailable } }},
		{"store unavailable", "unexpected_verify_error", "unexpected_settle_error", func(h *harness) {
			h.store.get = func(atto.AttoSettlementKey) (*atto.AttoSettlementClaim, error) { return nil, errUnavailable }
		}},
		{"unopened", "invalid_exact_atto_chain_state", "invalid_exact_atto_chain_state", func(h *harness) { h.node.account = func() (*atto.Account, error) { return nil, nil } }},
		{"insufficient", "insufficient_funds", "insufficient_funds", func(h *harness) { h.account.Balance = 1 }},
		{"expired", "invalid_exact_atto_timestamp", "invalid_exact_atto_timestamp", func(h *harness) { h.clock.Add(60_001) }},
		{"future", "invalid_exact_atto_timestamp", "invalid_exact_atto_timestamp", func(h *harness) { h.clock.Add(-60_001) }},
		{"inconsistent balance", "invalid_exact_atto_chain_state", "invalid_exact_atto_chain_state", func(h *harness) { h.account.Balance++ }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			tt.change(h)
			h.verify(t, tt.verify)
			h.settle(t, tt.settle)
			if claim, _ := h.memory.Get(t.Context(), h.key); claim != nil || h.node.submissions.Load() != 0 {
				t.Fatal("preflight failed after reserving or submitting the payment")
			}
		})
	}
}

func TestRejectedAndInFlightVerify(t *testing.T) {
	t.Run("in-flight skips recovery and observes nothing", func(t *testing.T) {
		h := newHarness(t)
		h.configure(t, true, func(context.Context, types.PaymentPayload, types.PaymentRequirements, *x402.FacilitatorContext) (atto.AttoRecoveryBinding, error) {
			t.Error("evaluated recovery for in-flight claim")
			return atto.AttoRecoveryBinding{}, errUnavailable
		})
		h.seed(t, atto.InFlight, nil)
		h.verify(t, "unexpected_verify_error")
		h.settle(t, "duplicate_settlement")
		if h.node.lookups.Load() != 0 || h.node.accountReads.Load() != 0 {
			t.Fatal("in-flight claim touched node")
		}
	})
	t.Run("rejected preserves preflight reason", func(t *testing.T) {
		h := newHarness(t)
		h.seed(t, atto.Rejected, nil)
		h.verify(t, "invalid_exact_atto_chain_state")
		h.clock.Add(60_001)
		h.verify(t, "invalid_exact_atto_timestamp")
		h.account.Height++
		h.verify(t, "invalid_exact_atto_chain_state")
		h.node.account = func() (*atto.Account, error) { return nil, errUnavailable }
		h.verify(t, "unexpected_verify_error")
		h.settle(t, "duplicate_settlement")
		if h.node.lookups.Load() != 0 {
			t.Fatal("rejected claim looked up history")
		}
	})
}

func TestClaimLostAcknowledgmentAndCapacity(t *testing.T) {
	h := newHarness(t)
	h.store.claim = func(key atto.AttoSettlementKey, claim atto.AttoSettlementClaim) (*atto.AttoSettlementClaim, error) {
		_, _ = h.memory.Claim(t.Context(), key, claim)
		return nil, errUnavailable
	}
	h.settle(t, "unexpected_settle_error")
	if claim, _ := h.memory.Get(t.Context(), h.key); claim != nil {
		t.Fatal("claim was not released after lost acknowledgment")
	}
	h.store.claim = func(atto.AttoSettlementKey, atto.AttoSettlementClaim) (*atto.AttoSettlementClaim, error) {
		return nil, atto.ErrSettlementStoreFull
	}
	h.store.release = func(atto.AttoSettlementKey, string) error {
		t.Error("released a claim refused at capacity")
		return errUnavailable
	}
	h.settle(t, "unexpected_settle_error")
	if h.node.submissions.Load() != 0 {
		t.Fatal("claim failure submitted transaction")
	}
}

func TestCompetingClaimReturnsDuplicate(t *testing.T) {
	h := newHarness(t)
	h.node.lookup = func() (*atto.Transaction, error) { return &h.tx, nil }
	h.store.claim = func(key atto.AttoSettlementKey, claim atto.AttoSettlementClaim) (*atto.AttoSettlementClaim, error) {
		return h.seed(t, atto.Pending, nil), nil
	}
	h.settle(t, "duplicate_settlement")
	if h.node.submissions.Load() != 0 {
		t.Fatal("rebroadcast a competing pending claim")
	}
}

func TestPromotionOutcomes(t *testing.T) {
	for _, tt := range []struct {
		name, reason string
		replace      bool
	}{
		{"false CAS", "duplicate_settlement", false},
		{"error before write", "unexpected_settle_error", false},
		{"lost acknowledgment", "", false},
		{"other owner", "duplicate_settlement", true},
		{"missing claim", "unexpected_settle_error", true},
		{"store read failed", "unexpected_settle_error", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.store.transition = func(key atto.AttoSettlementKey, id string, from, to atto.AttoSettlementState, resolution string) (bool, error) {
				if from != atto.InFlight {
					return h.memory.Transition(t.Context(), key, id, from, to, resolution)
				}
				if tt.replace {
					_ = h.memory.Release(t.Context(), key, id)
				}
				switch tt.name {
				case "false CAS":
					return false, nil
				case "lost acknowledgment":
					_, _ = h.memory.Transition(t.Context(), key, id, from, to, resolution)
				case "other owner":
					_, _ = h.memory.Claim(t.Context(), key, atto.AttoSettlementClaim{ID: "other", State: atto.InFlight})
				case "store read failed":
					h.store.get = func(atto.AttoSettlementKey) (*atto.AttoSettlementClaim, error) { return nil, errUnavailable }
				}
				return false, errUnavailable
			}
			h.settle(t, tt.reason)
			if got := h.node.submissions.Load(); (got == 1) != (tt.reason == "") {
				t.Fatalf("unexpected broadcasts: %d", got)
			}
			if tt.name == "error before write" {
				if claim, _ := h.memory.Get(t.Context(), h.key); claim != nil {
					t.Fatal("promotion failure stranded in-flight claim")
				}
			}
		})
	}
}

func TestDeadlineRecheckAndExpiryResolution(t *testing.T) {
	for _, tt := range []struct {
		name, reason string
		attempts     int
	}{
		{"direct", "invalid_exact_atto_timestamp", 1},
		{"lost acknowledgment", "invalid_exact_atto_timestamp", 1},
		{"second attempt", "invalid_exact_atto_timestamp", 2},
		{"raced resolution", "duplicate_settlement", 1},
		{"false CAS", "duplicate_settlement", 1},
		{"unavailable", "unexpected_settle_error", 2},
		{"read failed", "unexpected_settle_error", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			var attempts int
			var resolutionID string
			h.store.transition = func(key atto.AttoSettlementKey, id string, from, to atto.AttoSettlementState, resolution string) (bool, error) {
				if from == atto.InFlight {
					h.clock.Add(60_001)
					return h.memory.Transition(t.Context(), key, id, from, to, resolution)
				}
				attempts++
				if resolution == "" || (resolutionID != "" && resolutionID != resolution) {
					t.Error("terminal expiry did not reuse one resolution id")
				}
				resolutionID = resolution
				switch tt.name {
				case "lost acknowledgment":
					_, _ = h.memory.Transition(t.Context(), key, id, from, to, resolution)
					return false, errUnavailable
				case "second attempt":
					if attempts == 1 {
						return false, errUnavailable
					}
				case "raced resolution":
					_, _ = h.memory.Transition(t.Context(), key, id, from, to, "other")
					return false, errUnavailable
				case "false CAS":
					return false, nil
				case "unavailable":
					return false, errUnavailable
				case "read failed":
					h.store.get = func(atto.AttoSettlementKey) (*atto.AttoSettlementClaim, error) { return nil, errUnavailable }
					return false, errUnavailable
				}
				return h.memory.Transition(t.Context(), key, id, from, to, resolution)
			}
			h.settle(t, tt.reason)
			if attempts != tt.attempts || h.node.submissions.Load() != 0 {
				t.Fatalf("unexpected attempts %d or broadcasts %d", attempts, h.node.submissions.Load())
			}
			if tt.reason == "invalid_exact_atto_timestamp" {
				h.verify(t, tt.reason)
				h.settle(t, "duplicate_settlement")
			}
		})
	}
}

func TestPendingHistoryReconciliation(t *testing.T) {
	for _, tt := range []struct {
		name, reason                                                                 string
		frontier                                                                     uint64
		matchFrontier, lookupFailed, accountFailed, missingAccount, wrongTransaction bool
		confirmAfter                                                                 int32
		wantLookups                                                                  int32
	}{
		{name: "history already confirmed", confirmAfter: 1, wantLookups: 1},
		{name: "history unavailable", reason: "settlement_pending", lookupFailed: true, wantLookups: 1},
		{name: "history returned wrong hash", reason: "settlement_pending", wrongTransaction: true, wantLookups: 1},
		{name: "sender absent", reason: "settlement_pending", missingAccount: true, wantLookups: 1},
		{name: "sender unavailable", reason: "settlement_pending", accountFailed: true, wantLookups: 1},
		{name: "frontier behind", reason: "settlement_pending", frontier: 1, wantLookups: 1},
		{name: "same height displaced", reason: "invalid_exact_atto_chain_state", frontier: 2, wantLookups: 1},
		{name: "same height history caught up", frontier: 2, matchFrontier: true, confirmAfter: 2, wantLookups: 2},
		{name: "same height confirmation absent", reason: "settlement_pending", frontier: 2, matchFrontier: true, wantLookups: 2},
		{name: "advanced frontier history caught up", frontier: 3, confirmAfter: 2, wantLookups: 2},
		{name: "advanced frontier displaced", reason: "invalid_exact_atto_chain_state", frontier: 3, wantLookups: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.seed(t, atto.Pending, nil)
			h.clock.Add(600_000)
			h.account.Height = tt.frontier
			if tt.matchFrontier {
				h.account.LastTransactionHash = strings.ToLower(h.key.Hash)
			}
			h.store.claim = func(atto.AttoSettlementKey, atto.AttoSettlementClaim) (*atto.AttoSettlementClaim, error) {
				t.Error("attempted a fresh claim for pending settlement")
				return nil, errUnavailable
			}
			h.node.lookup = func() (*atto.Transaction, error) {
				if tt.lookupFailed {
					return nil, errUnavailable
				}
				if tt.wrongTransaction {
					tx := h.tx
					tx.Block.Amount = "1"
					return &tx, nil
				}
				if tt.confirmAfter > 0 && h.node.lookups.Load() >= tt.confirmAfter {
					return &h.tx, nil
				}
				return nil, nil
			}
			h.node.account = func() (*atto.Account, error) {
				if tt.accountFailed {
					return nil, errUnavailable
				}
				if tt.missingAccount {
					return nil, nil
				}
				return &h.account, nil
			}
			h.settle(t, tt.reason)
			if h.node.submissions.Load() != 0 || h.node.lookups.Load() != tt.wantLookups {
				t.Fatalf("unexpected lookups %d or broadcasts %d", h.node.lookups.Load(), h.node.submissions.Load())
			}
			if tt.confirmAfter == 1 && h.node.accountReads.Load() != 0 {
				t.Fatal("looked up frontier before canonical history")
			}
		})
	}
}

func TestUncertainBroadcastIsNeverRebroadcast(t *testing.T) {
	h := newHarness(t)
	h.node.submit = func(atto.Transaction) (*atto.Transaction, error) { return nil, errUnavailable }
	h.settle(t, "settlement_pending")
	h.verify(t, "unexpected_verify_error")
	h.clock.Add(3600_000)
	h.settle(t, "settlement_pending")
	h.node.lookup = func() (*atto.Transaction, error) { return &h.tx, nil }
	h.settle(t, "")
	h.settle(t, "duplicate_settlement")
	if h.node.submissions.Load() != 1 {
		t.Fatal("attempted another broadcast")
	}
}

func TestTerminalTransitionReconcilesOnlyItsOwnAcknowledgment(t *testing.T) {
	for _, tt := range []struct {
		name, reason                     string
		apply, replace, failRead, reject bool
	}{
		{"confirmed lost ack", "", true, false, false, false},
		{"rejected lost ack", "invalid_exact_atto_chain_state", true, false, false, true},
		{"different resolution", "duplicate_settlement", true, true, false, false},
		{"still pending", "settlement_pending", false, false, false, false},
		{"read failed", "settlement_pending", true, false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.seed(t, atto.Pending, nil)
			if tt.reject {
				h.account.Height = 2
			} else {
				h.node.lookup = func() (*atto.Transaction, error) { return &h.tx, nil }
			}
			h.store.transition = func(key atto.AttoSettlementKey, id string, from, to atto.AttoSettlementState, resolution string) (bool, error) {
				if resolution == "" {
					t.Error("terminal transition did not carry resolution ID")
				}
				if tt.replace {
					resolution = "somebody-else"
				}
				if tt.apply {
					_, _ = h.memory.Transition(t.Context(), key, id, from, to, resolution)
				}
				if tt.failRead {
					h.store.get = func(atto.AttoSettlementKey) (*atto.AttoSettlementClaim, error) { return nil, errUnavailable }
				}
				return false, errUnavailable
			}
			h.settle(t, tt.reason)
		})
	}
}

func TestConcurrentFinalizersWithLostAcknowledgments(t *testing.T) {
	h := newHarness(t)
	h.seed(t, atto.Pending, nil)
	h.node.lookup = func() (*atto.Transaction, error) { return &h.tx, nil }
	started := make(chan struct{})
	waitForWinner := make(chan struct{})
	var attempts atomic.Int32
	h.store.transition = func(key atto.AttoSettlementKey, id string, from, to atto.AttoSettlementState, resolution string) (bool, error) {
		if attempts.Add(1) == 1 {
			close(started)
			<-waitForWinner
		}
		_, _ = h.memory.Transition(t.Context(), key, id, from, to, resolution)
		return false, errUnavailable
	}
	loser := make(chan *x402.SettleResponse, 1)
	go func() {
		res, _ := h.scheme.Settle(t.Context(), h.payload, h.req, nil)
		loser <- res
	}()
	<-started
	winner, err := h.scheme.Settle(t.Context(), h.payload, h.req, nil)
	close(waitForWinner)
	if got := <-loser; got.Success || got.ErrorReason != "duplicate_settlement" {
		t.Fatalf("loser returned %+v", got)
	}
	if err != nil || !winner.Success || winner.Transaction != h.key.Hash || h.node.submissions.Load() != 0 {
		t.Fatalf("unexpected winner %+v %v", winner, err)
	}
}

func TestConcurrentFirstBroadcast(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{})
	finish := make(chan struct{})
	h.node.submit = func(tx atto.Transaction) (*atto.Transaction, error) {
		close(started)
		<-finish
		return &tx, nil
	}
	first := make(chan *x402.SettleResponse, 1)
	go func() {
		res, _ := h.scheme.Settle(t.Context(), h.payload, h.req, nil)
		first <- res
	}()
	<-started
	second, err := h.scheme.Settle(t.Context(), h.payload, h.req, nil)
	close(finish)
	if err != nil || second.Success || second.ErrorReason != "settlement_pending" {
		t.Fatalf("concurrent caller got %+v: %v", second, err)
	}
	if got := <-first; !got.Success || h.node.submissions.Load() != 1 {
		t.Fatalf("first caller got %+v, broadcasts %d", got, h.node.submissions.Load())
	}
}

func TestConfirmedRecoveryRequiresOriginalAttributionAndHistory(t *testing.T) {
	h := newHarness(t)
	binding := atto.AttoRecoveryBinding{CallerScope: "authenticated caller", RequestBinding: "original operation"}
	h.configure(t, true, func(context.Context, types.PaymentPayload, types.PaymentRequirements, *x402.FacilitatorContext) (atto.AttoRecoveryBinding, error) {
		return binding, nil
	})
	extension := func(id interface{}, required interface{}) map[string]interface{} {
		return map[string]interface{}{"payment-identifier": map[string]interface{}{"info": map[string]interface{}{"required": required, "id": id}}}
	}
	const id = "original-request-id"
	for _, malformed := range []map[string]interface{}{
		extension(nil, true), extension(id, nil), extension("too-short", true), extension("invalid?chars---", true),
		{"payment-identifier": nil},
		{"payment-identifier": map[string]interface{}{"info": map[string]interface{}{"required": true}}},
	} {
		h.payload.Extensions = malformed
		h.settle(t, "unexpected_settle_error")
	}
	if h.node.submissions.Load() != 0 {
		t.Fatal("invalid recovery authorization allowed a broadcast")
	}
	h.payload.Extensions = extension(id, true)
	h.settle(t, "")
	h.verify(t, "invalid_exact_atto_chain_state")
	h.node.lookup = func() (*atto.Transaction, error) { return nil, errUnavailable }
	h.verify(t, "unexpected_verify_error")
	h.node.lookup = func() (*atto.Transaction, error) { return &h.tx, nil }
	h.clock.Add(60_001)
	res := h.verify(t, "invalid_exact_atto_already_settled")
	if res.Extra["transaction"] != h.key.Hash || res.Extra["network"] != h.key.Network {
		t.Fatalf("incorrect recovery evidence: %+v", res)
	}
	for _, mm := range []map[string]interface{}{nil, extension("some-other-payment", true), extension(nil, false)} {
		h.payload.Extensions = mm
		h.verify(t, "invalid_exact_atto_chain_state")
	}
	h.payload.Extensions = extension(id, false)
	binding.CallerScope = "other caller"
	h.verify(t, "invalid_exact_atto_chain_state")
	binding.CallerScope = "authenticated caller"
	binding.RequestBinding = "different operation"
	h.verify(t, "invalid_exact_atto_chain_state")
	binding.RequestBinding = "original operation"
	h.req.MaxTimeoutSeconds++
	h.payload.Accepted = h.req
	h.verify(t, "invalid_exact_atto_chain_state")
	h.settle(t, "duplicate_settlement")
}

func TestRecoveryPendingMatchesTermsAndOriginalAbsence(t *testing.T) {
	h := newHarness(t)
	binding := atto.AttoRecoveryBinding{CallerScope: "scope", RequestBinding: "request"}
	h.configure(t, true, func(context.Context, types.PaymentPayload, types.PaymentRequirements, *x402.FacilitatorContext) (atto.AttoRecoveryBinding, error) {
		return binding, nil
	})
	h.node.submit = func(atto.Transaction) (*atto.Transaction, error) { return nil, nil }
	h.settle(t, "settlement_pending")
	h.req.MaxTimeoutSeconds++
	h.payload.Accepted = h.req
	h.settle(t, "duplicate_settlement")
	h.req.MaxTimeoutSeconds--
	h.payload.Accepted = h.req
	h.payload.Extensions = map[string]interface{}{
		"payment-identifier": map[string]interface{}{"info": map[string]interface{}{"required": false, "id": "new-payment-id-123"}},
	}
	h.settle(t, "duplicate_settlement")
	h.payload.Extensions = map[string]interface{}{
		"payment-identifier": map[string]interface{}{"info": map[string]interface{}{"required": false}},
	}
	h.node.lookup = func() (*atto.Transaction, error) { return &h.tx, nil }
	h.verify(t, "invalid_exact_atto_chain_state")
	h.settle(t, "")
	h.verify(t, "invalid_exact_atto_chain_state")
}

func TestRecoveryResolverErrorsFailClosed(t *testing.T) {
	h := newHarness(t)
	h.configure(t, true, func(context.Context, types.PaymentPayload, types.PaymentRequirements, *x402.FacilitatorContext) (atto.AttoRecoveryBinding, error) {
		return atto.AttoRecoveryBinding{}, errUnavailable
	})
	h.settle(t, "unexpected_settle_error")
	h.seed(t, atto.Pending, nil)
	h.verify(t, "unexpected_verify_error")
	h.settle(t, "unexpected_settle_error")
	if h.node.submissions.Load() != 0 || h.node.lookups.Load() != 0 {
		t.Fatal("resolver failure touched canonical history")
	}
}

func TestOuterRequestValidation(t *testing.T) {
	h := newHarness(t)
	payload, err := json.Marshal(h.payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(h.req)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, reason, network string
		request               *Request
	}{
		{"nil", "invalid_x402_version", "", nil},
		{"empty", "invalid_x402_version", "", &Request{}},
		{"outer version", "invalid_x402_version", atto.NetworkLocal, &Request{1, payload, req}},
		{"inner version", "invalid_x402_version", atto.NetworkLocal, &Request{2, []byte(`{"x402Version":1}`), req}},
		{"malformed payload", "invalid_x402_version", atto.NetworkLocal, &Request{2, []byte(`[]`), req}},
		{"scheme before network", "invalid_scheme", "unknown", &Request{2, payload, []byte(`{"scheme":"bad","network":"unknown"}`)}},
		{"network", "invalid_network", "not CAIP", &Request{2, payload, []byte(`{"scheme":"exact","network":"not CAIP"}`)}},
		{"network before requirements", "invalid_network", atto.NetworkBeta, &Request{2, payload, []byte(`{"scheme":"exact","network":"atto:beta"}`)}},
		{"malformed terms", "invalid_payment_requirements", atto.NetworkLocal, &Request{2, payload, []byte(`{"scheme":"exact","network":"atto:local","asset":[]}`)}},
		{"null extra", "invalid_payment_requirements", atto.NetworkLocal, &Request{2, payload, []byte(strings.TrimSuffix(string(req), "}") + `,"extra":null}`)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v, err := h.scheme.VerifyRequest(t.Context(), tt.request, nil)
			if err != nil || v.IsValid || v.InvalidReason != tt.reason {
				t.Fatalf("verify %+v: %v", v, err)
			}
			s, err := h.scheme.SettleRequest(t.Context(), tt.request, nil)
			if err != nil || s.Success || s.ErrorReason != tt.reason || s.Transaction != "" || string(s.Network) != tt.network {
				t.Fatalf("settle %+v: %v", s, err)
			}
		})
	}
	valid := &Request{2, payload, req}
	if !valid.TargetsAtto() || !(&Request{PaymentPayload: payload}).TargetsAtto() || (*Request)(nil).TargetsAtto() {
		t.Fatal("Atto request routing failed")
	}
	if got, err := h.scheme.VerifyRequest(t.Context(), valid, nil); err != nil || !got.IsValid {
		t.Fatalf("verify %+v: %v", got, err)
	}
	if got, err := h.scheme.SettleRequest(t.Context(), valid, nil); err != nil || !got.Success {
		t.Fatalf("settle %+v: %v", got, err)
	}
}

type ctxAwareStore struct {
	base           atto.AttoSettlementStore
	afterPromote   func()
	dropPromoteAck bool
	resolutionIDs  []string
	expiryFailOnce bool
}

func (s *ctxAwareStore) Get(ctx context.Context, key atto.AttoSettlementKey) (*atto.AttoSettlementClaim, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.base.Get(ctx, key)
}

func (s *ctxAwareStore) Claim(ctx context.Context, key atto.AttoSettlementKey, claim atto.AttoSettlementClaim) (*atto.AttoSettlementClaim, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.base.Claim(ctx, key, claim)
}

func (s *ctxAwareStore) Transition(ctx context.Context, key atto.AttoSettlementKey, id string, from, to atto.AttoSettlementState, resolutionID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if resolutionID != "" {
		s.resolutionIDs = append(s.resolutionIDs, resolutionID)
	}
	if s.expiryFailOnce && from == atto.Pending && to == atto.Rejected {
		s.expiryFailOnce = false
		return false, errUnavailable
	}
	applied, err := s.base.Transition(ctx, key, id, from, to, resolutionID)
	if from == atto.InFlight && to == atto.Pending {
		if s.afterPromote != nil {
			s.afterPromote()
		}
		if s.dropPromoteAck {
			s.dropPromoteAck = false
			return false, context.Canceled
		}
	}
	return applied, err
}

func (s *ctxAwareStore) Release(ctx context.Context, key atto.AttoSettlementKey, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.base.Release(ctx, key, id)
}

func TestCancellationCleanupBeforeBroadcast(t *testing.T) {
	t.Run("preflight cancel releases in-flight claim", func(t *testing.T) {
		h := newHarness(t)
		store := &ctxAwareStore{base: h.memory}
		scheme, err := NewExactAttoScheme(Options{Node: h.node, Store: store})
		if err != nil {
			t.Fatal(err)
		}
		scheme.now = h.scheme.now

		ctx, cancel := context.WithCancel(t.Context())
		firstCall := true
		h.node.account = func() (*atto.Account, error) {
			if firstCall {
				firstCall = false
				cancel()
				return nil, context.Canceled
			}
			return &h.account, nil
		}

		res, err := scheme.Settle(ctx, h.payload, h.req, nil)
		if err != nil || res.ErrorReason != "unexpected_settle_error" {
			t.Fatalf("unexpected settle result: %+v %v", res, err)
		}
		if h.node.submissions.Load() != 0 {
			t.Fatalf("expected zero submissions, got %d", h.node.submissions.Load())
		}
		if claim, _ := h.memory.Get(t.Context(), h.key); claim != nil {
			t.Fatalf("expected released claim, got %+v", claim)
		}
		retry, err := scheme.Settle(t.Context(), h.payload, h.req, nil)
		if err != nil || !retry.Success {
			t.Fatalf("expected retry success after release, got %+v %v", retry, err)
		}
	})

	for _, dropAck := range []bool{false, true} {
		name := "cancel after promote"
		if dropAck {
			name = "cancel during promote lost ack"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			ctx, cancel := context.WithCancel(t.Context())
			store := &ctxAwareStore{base: h.memory, afterPromote: cancel, dropPromoteAck: dropAck}
			scheme, err := NewExactAttoScheme(Options{Node: h.node, Store: store})
			if err != nil {
				t.Fatal(err)
			}
			scheme.now = h.scheme.now

			res, err := scheme.Settle(ctx, h.payload, h.req, nil)
			if err != nil || res.ErrorReason != "unexpected_settle_error" {
				t.Fatalf("unexpected settle result: %+v %v", res, err)
			}
			if h.node.submissions.Load() != 0 {
				t.Fatalf("expected zero submissions, got %d", h.node.submissions.Load())
			}
			claim, _ := h.memory.Get(t.Context(), h.key)
			if claim == nil || claim.State != atto.Rejected {
				t.Fatalf("expected rejected terminal claim, got %+v", claim)
			}
			if _, err := uuid.Parse(claim.ID); err != nil {
				t.Fatalf("claim ID is not a UUID: %q (%v)", claim.ID, err)
			}
			if _, err := uuid.Parse(claim.ResolutionID); err != nil {
				t.Fatalf("resolution ID is not a UUID: %q (%v)", claim.ResolutionID, err)
			}
		})
	}
}

func TestUUIDFormatForExpiryAndFinalizer(t *testing.T) {
	h := newHarness(t)
	store := &ctxAwareStore{
		base:           h.memory,
		afterPromote:   func() { h.clock.Store(timestamp + 60_001) },
		expiryFailOnce: true,
	}
	scheme, err := NewExactAttoScheme(Options{Node: h.node, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	scheme.now = func() time.Time { return time.UnixMilli(h.clock.Load()) }
	res, err := scheme.Settle(t.Context(), h.payload, h.req, nil)
	if err != nil || res.ErrorReason != "invalid_exact_atto_timestamp" {
		t.Fatalf("unexpected result: %+v %v", res, err)
	}
	if len(store.resolutionIDs) != 2 || store.resolutionIDs[0] != store.resolutionIDs[1] {
		t.Fatalf("expected one reused expiry resolution ID, got %v", store.resolutionIDs)
	}
	if _, err := uuid.Parse(store.resolutionIDs[0]); err != nil {
		t.Fatalf("expiry resolution ID is not a UUID: %q", store.resolutionIDs[0])
	}

	h2 := newHarness(t)
	res2, err := h2.scheme.Settle(t.Context(), h2.payload, h2.req, nil)
	if err != nil || !res2.Success {
		t.Fatalf("unexpected confirm result: %+v %v", res2, err)
	}
	claim, _ := h2.memory.Get(t.Context(), h2.key)
	if _, err := uuid.Parse(claim.ID); err != nil {
		t.Fatalf("claim ID not UUID: %q", claim.ID)
	}
	if _, err := uuid.Parse(claim.ResolutionID); err != nil {
		t.Fatalf("finalizer resolution ID not UUID: %q", claim.ResolutionID)
	}
}

func TestRecoveryAcceptsSDKPaymentIdentifierExtension(t *testing.T) {
	h := newHarness(t)
	h.configure(t, true, func(context.Context, types.PaymentPayload, types.PaymentRequirements, *x402.FacilitatorContext) (atto.AttoRecoveryBinding, error) {
		return atto.AttoRecoveryBinding{CallerScope: "caller-1", RequestBinding: "GET /paid"}, nil
	})
	exts := map[string]interface{}{
		paymentidentifier.PAYMENT_IDENTIFIER: map[string]interface{}{
			"info": map[string]interface{}{"required": true},
		},
	}
	if err := paymentidentifier.AppendPaymentIdentifierToExtensions(exts, "pay_sdk_typed_id_12345"); err != nil {
		t.Fatal(err)
	}
	payload := h.payload
	payload.Extensions = exts
	res, err := h.scheme.Settle(t.Context(), payload, h.req, nil)
	if err != nil || !res.Success {
		t.Fatalf("expected typed extension settle success, got %+v %v", res, err)
	}
	h.node.lookup = func() (*atto.Transaction, error) { return &h.tx, nil }
	extVal := exts[paymentidentifier.PAYMENT_IDENTIFIER].(paymentidentifier.PaymentIdentifierExtension)
	ptrPayload := h.payload
	ptrPayload.Extensions = map[string]interface{}{paymentidentifier.PAYMENT_IDENTIFIER: &extVal}
	v, err := h.scheme.Verify(t.Context(), ptrPayload, h.req, nil)
	if err != nil || v.InvalidReason != "invalid_exact_atto_already_settled" {
		t.Fatalf("expected confirmed recovery with pointer extension, got %+v %v", v, err)
	}

	nullIDPayload := h.payload
	nullIDPayload.Extensions = map[string]interface{}{
		paymentidentifier.PAYMENT_IDENTIFIER: map[string]interface{}{
			"info": map[string]interface{}{"required": false, "id": nil},
		},
	}
	vNull, _ := h.scheme.Verify(t.Context(), nullIDPayload, h.req, nil)
	if vNull.InvalidReason != "invalid_exact_atto_chain_state" {
		t.Fatalf("expected explicit null id to fail recovery, got %+v", vNull)
	}
}

func TestIntegralFloatTimeoutAndConfiguredNetworks(t *testing.T) {
	h := newHarness(t)
	reqJSON, _ := json.Marshal(h.req)
	payloadJSON, _ := json.Marshal(h.payload)
	withTimeout := func(raw []byte, tok string) []byte {
		return []byte(strings.ReplaceAll(string(raw), `"maxTimeoutSeconds":60`, `"maxTimeoutSeconds":`+tok))
	}
	for _, validTok := range []string{"60.0", "6e1"} {
		r := &Request{2, withTimeout(payloadJSON, validTok), withTimeout(reqJSON, validTok)}
		pBytes, rBytes, reason, _ := ValidateRequest(r, atto.NetworkLocal)
		if reason != "" {
			t.Fatalf("expected timeout %s accepted, got %s", validTok, reason)
		}
		if !strings.Contains(string(rBytes), `"maxTimeoutSeconds":60`) || !strings.Contains(string(pBytes), `"maxTimeoutSeconds":60`) {
			t.Fatalf("expected canonicalized integer timeout for %s: req=%s payload=%s", validTok, rBytes, pBytes)
		}
		v, err := h.scheme.VerifyRequest(t.Context(), r, nil)
		if err != nil || !v.IsValid {
			t.Fatalf("VerifyRequest timeout %s failed: %+v %v", validTok, v, err)
		}
	}
	for _, badTok := range []string{"60.5", "0.0", "-60.0", "1e1000", `"60"`} {
		r := &Request{2, withTimeout(payloadJSON, badTok), withTimeout(reqJSON, badTok)}
		if _, _, reason, _ := ValidateRequest(r, atto.NetworkLocal); reason != "invalid_payment_requirements" {
			t.Fatalf("expected invalid_payment_requirements for %s, got %s", badTok, reason)
		}
	}

	validReq := &Request{2, payloadJSON, reqJSON}
	if _, _, reason, _ := ValidateRequest(validReq, atto.NetworkBeta); reason != "invalid_network" {
		t.Fatalf("expected invalid_network for unconfigured network, got %s", reason)
	}
	if _, _, reason, _ := ValidateRequest(validReq); reason != "invalid_network" {
		t.Fatalf("expected invalid_network when Atto disabled, got %s", reason)
	}
	betaOnly, err := NewExactAttoScheme(Options{Node: h.node, Store: h.memory, Networks: []string{atto.NetworkBeta}})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := betaOnly.Verify(t.Context(), h.payload, h.req, nil); v.InvalidReason != "invalid_network" {
		t.Fatalf("expected invalid_network on beta-only scheme, got %+v", v)
	}
	if h.node.accountReads.Load() != 2 {
		// Only the two valid VerifyRequest calls above should touch the node.
		t.Fatalf("expected unconfigured network not to call node, reads=%d", h.node.accountReads.Load())
	}
}
