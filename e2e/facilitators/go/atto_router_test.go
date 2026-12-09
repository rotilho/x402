package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	attoFacilitator "github.com/x402-foundation/x402/go/v2/mechanisms/atto/exact/facilitator"
	"github.com/x402-foundation/x402/go/v2/types"
)

type stubAttoNode struct {
	account   atto.Account
	pending   bool
	tx        *atto.Transaction
	confirmed bool
	submitCnt int
}

func (n *stubAttoNode) GetAccount(context.Context, string, string) (*atto.Account, error) {
	c := n.account
	return &c, nil
}

func (n *stubAttoNode) GetTransaction(context.Context, string, string) (*atto.Transaction, error) {
	if n.confirmed {
		return n.tx, nil
	}
	return nil, nil
}

func (n *stubAttoNode) SubmitTransaction(_ context.Context, _ string, tx atto.Transaction) (*atto.Transaction, error) {
	n.submitCnt++
	n.tx = &tx
	if n.pending {
		return nil, nil
	}
	n.confirmed = true
	return &tx, nil
}

func makeSignedAttoRequest(t *testing.T) ([]byte, atto.Account) {
	t.Helper()
	const prev = "A0A1A2A3A4A5A6A7A8A9AAABACADAEAFB0B1B2B3B4B5B6B7B8B9BABBBCBDBEBF"
	ts := time.Now().UnixMilli()
	payerKey := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender, _ := atto.EncodeAddress(payerKey[32:])
	payee, _ := atto.EncodeAddress([]byte(strings.Repeat("x", 32)))
	block, err := atto.DecodeBlock(atto.SendBlock{
		Type: "SEND", Network: "LOCAL", Algorithm: "V1", Address: sender, ReceiverAddress: payee,
		Previous: prev, Timestamp: json.Number(strings.TrimSpace(string(mustMarshal(ts)))).String(),
		Height: "2", Balance: "9500000000", Amount: "500000000",
	}, atto.NetworkLocal)
	if err != nil {
		t.Fatal(err)
	}
	work, err := atto.GenerateWork(t.Context(), atto.WorkRequest{
		Network: atto.NetworkLocal, Timestamp: ts, Previous: prev,
	})
	if err != nil {
		t.Fatal(err)
	}
	tx := atto.Transaction{Block: block.Block, Signature: atto.Hex(ed25519.Sign(payerKey, block.Hash[:])), Work: work}
	req := types.PaymentRequirements{
		Scheme: "exact", Network: atto.NetworkLocal, Asset: atto.Asset, Amount: tx.Block.Amount,
		PayTo: payee, MaxTimeoutSeconds: 60,
	}
	payload := types.PaymentPayload{X402Version: 2, Accepted: req, Payload: map[string]interface{}{"transaction": tx}}
	raw := mustMarshal(map[string]interface{}{
		"x402Version":         2,
		"paymentPayload":      payload,
		"paymentRequirements": req,
	})
	return raw, atto.Account{Height: 1, Balance: 10_000_000_000, LastTransactionHash: prev, LastTransactionTimestamp: ts - 1}
}

func mustMarshal(v interface{}) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func resetSettlementTracking() {
	verificationMutex.Lock()
	clear(verifiedPayments)
	clear(pendingPayments)
	clear(authEpoch)
	clear(activeAttempts)
	clear(inFlightCounts)
	nextAuthEpoch = 0
	verificationMutex.Unlock()
}

func TestE2ERouterAttoHooksPendingRetryAndNetworkGuard(t *testing.T) {
	resetSettlementTracking()

	body, account := makeSignedAttoRequest(t)
	node := &stubAttoNode{account: account, pending: true}
	store, err := atto.NewInMemoryAttoSettlementStore(16)
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := attoFacilitator.NewExactAttoScheme(attoFacilitator.Options{
		Node: node, Store: store, Networks: []string{atto.NetworkLocal},
	})
	if err != nil {
		t.Fatal(err)
	}
	var afterVerifyCalled bool
	facilitator := x402.Newx402Facilitator().
		OnAfterVerify(func(ctx x402.FacilitatorVerifyResultContext) error {
			afterVerifyCalled = true
			if ctx.Result.IsValid {
				recordVerifiedPayment(hashBytes(ctx.PayloadBytes))
			}
			return nil
		}).
		OnBeforeSettle(handleBeforeSettle).
		OnAfterSettle(handleAfterSettle).
		OnSettleFailure(handleSettleFailure)
	facilitator.Register([]x402.Network{atto.NetworkLocal}, scheme)

	post := func(r http.Handler, path string, payload []byte) map[string]interface{} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status %d: %s", path, rec.Code, rec.Body.String())
		}
		var out map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s decode: %v", path, err)
		}
		return out
	}

	// Unconfigured network and disabled Atto return invalid_network.
	for _, allowed := range [][]string{{atto.NetworkBeta}, nil} {
		r := newFacilitatorRouter(facilitator, allowed)
		if got := post(r, "/verify", body)["invalidReason"]; got != "invalid_network" {
			t.Fatalf("allowed=%v verify got %v", allowed, got)
		}
		if got := post(r, "/settle", body)["errorReason"]; got != "invalid_network" {
			t.Fatalf("allowed=%v settle got %v", allowed, got)
		}
	}

	r := newFacilitatorRouter(facilitator, []string{atto.NetworkLocal})

	// Unverified settle is rejected by OnBeforeSettle hook with HTTP 200, errorReason, and request network.
	unverified := post(r, "/settle", body)
	if unverified["success"] != false ||
		unverified["errorReason"] != "Payment must be verified before settlement" ||
		unverified["network"] != atto.NetworkLocal {
		t.Fatalf("expected HTTP 200 verify-before-settle abort with network, got %v", unverified)
	}

	// Verify records the payment and runs hooks.
	verified := post(r, "/verify", body)
	if verified["isValid"] != true || !afterVerifyCalled {
		t.Fatalf("expected valid verify with hook, got %v hook=%v", verified, afterVerifyCalled)
	}

	// An already-canceled HTTP request context does not broadcast to the node.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	canceledReq := httptest.NewRequest(http.MethodPost, "/settle", bytes.NewReader(body)).WithContext(canceledCtx)
	canceledRec := httptest.NewRecorder()
	r.ServeHTTP(canceledRec, canceledReq)
	if canceledRec.Code != http.StatusOK || node.submitCnt != 0 {
		t.Fatalf("expected HTTP 200 with zero submissions for canceled settle, status=%d submits=%d body=%s",
			canceledRec.Code, node.submitCnt, canceledRec.Body.String())
	}

	// Re-verify because the canceled terminal error cleared initial verification tracking.
	if v2 := post(r, "/verify", body); v2["isValid"] != true {
		t.Fatalf("expected valid re-verify after canceled settle, got %v", v2)
	}

	// First live settle yields settlement_pending and preserves pending authorization beyond the 5-min verify TTL.
	pending := post(r, "/settle", body)
	if pending["errorReason"] != "settlement_pending" {
		t.Fatalf("expected settlement_pending, got %v", pending)
	}
	verificationMutex.Lock()
	for h := range verifiedPayments {
		verifiedPayments[h] = time.Now().Unix() - 301
	}
	verificationMutex.Unlock()

	// Once confirmed on the node, retry passes OnBeforeSettle even past 301s and settles without rebroadcasting.
	node.confirmed = true
	settled := post(r, "/settle", body)
	if settled["success"] != true {
		t.Fatalf("expected retry settlement success past 5-min verify TTL, got %v", settled)
	}
	if node.submitCnt != 1 {
		t.Fatalf("expected single submission, got %d", node.submitCnt)
	}
}

type stubErrFacilitator struct {
	settleErr error
}

func (s stubErrFacilitator) Verify(context.Context, []byte, []byte) (*x402.VerifyResponse, error) {
	return &x402.VerifyResponse{IsValid: true}, nil
}

func (s stubErrFacilitator) Settle(context.Context, []byte, []byte) (*x402.SettleResponse, error) {
	return nil, s.settleErr
}

func TestE2ESettleTrackingHooksAndErrorMapping(t *testing.T) {
	resetSettlementTracking()

	payloadBytes := []byte(`{"payload":"pending-case"}`)
	reqs := types.PaymentRequirements{Scheme: "exact", Network: atto.NetworkLocal}
	h := hashBytes(payloadBytes)

	verificationMutex.Lock()
	verifiedPayments[h] = time.Now().Unix()
	verificationMutex.Unlock()

	// Competing duplicate_settlement before or after settlement_pending does not revoke retry authorization.
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{PayloadBytes: payloadBytes, Requirements: reqs},
		Result:                   &x402.SettleResponse{ErrorReason: "duplicate_settlement"},
	})
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{PayloadBytes: payloadBytes, Requirements: reqs},
		Result:                   &x402.SettleResponse{ErrorReason: x402.ErrSettlementPending},
	})
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{PayloadBytes: payloadBytes, Requirements: reqs},
		Result:                   &x402.SettleResponse{ErrorReason: "duplicate_settlement"},
	})
	verificationMutex.Lock()
	verifiedPayments[h] = time.Now().Unix() - 301
	verificationMutex.Unlock()

	if res, err := handleBeforeSettle(x402.FacilitatorSettleContext{PayloadBytes: payloadBytes, Requirements: reqs}); err != nil || (res != nil && res.Abort) {
		t.Fatalf("expected pending retry to remain authorized after duplicate_settlement, got res=%+v err=%v", res, err)
	}

	// Typed settlement_pending errors returned via OnSettleFailure preserve pending retry authorization.
	evmPayload := []byte(`{"payload":"evm-pending"}`)
	evmReqs := types.PaymentRequirements{Scheme: "exact", Network: "eip155:84532"}
	evmHash := hashBytes(evmPayload)
	verificationMutex.Lock()
	verifiedPayments[evmHash] = time.Now().Unix() - 301
	verificationMutex.Unlock()

	pendingErr := fmt.Errorf("wrapped: %w", x402.NewSettleError(x402.ErrSettlementPending, "0xpayer", "eip155:84532", "0xtx", "receipt wait failed"))
	if _, err := handleSettleFailure(x402.FacilitatorSettleFailureContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{PayloadBytes: evmPayload, Requirements: evmReqs},
		Error:                    pendingErr,
	}); err != nil {
		t.Fatalf("handleSettleFailure error: %v", err)
	}
	if res, err := handleBeforeSettle(x402.FacilitatorSettleContext{PayloadBytes: evmPayload, Requirements: evmReqs}); err != nil || (res != nil && res.Abort) {
		t.Fatalf("expected error-form settlement_pending to retain retry authorization, got res=%+v err=%v", res, err)
	}

	// Terminal failure clears both verified and pending authorization maps.
	terminalErr := x402.NewSettleError("transaction_failed", "0xpayer", "eip155:84532", "0xtx", "reverted")
	_, _ = handleSettleFailure(x402.FacilitatorSettleFailureContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{PayloadBytes: evmPayload, Requirements: evmReqs},
		Error:                    terminalErr,
	})
	if res, _ := handleBeforeSettle(x402.FacilitatorSettleContext{PayloadBytes: evmPayload, Requirements: evmReqs}); res == nil || !res.Abort {
		t.Fatalf("expected terminal failure to revoke authorization, got res=%+v", res)
	}

	// Router falls back to the request network when SettleError.Network is empty and forwards SettleError.Extra.
	settleErr := &x402.SettleError{
		ErrorReason:  x402.ErrSettlementPending,
		ErrorMessage: "pending detail",
		Transaction:  "0xtx",
		Payer:        "0xpayer",
		Extra:        map[string]interface{}{"attempt": float64(1)},
	}
	r := newFacilitatorRouter(stubErrFacilitator{settleErr: settleErr}, nil)
	raw := mustMarshal(map[string]interface{}{
		"x402Version":         2,
		"paymentPayload":      map[string]interface{}{},
		"paymentRequirements": map[string]interface{}{"network": "eip155:84532"},
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/settle", bytes.NewReader(raw)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if out["network"] != "eip155:84532" {
		t.Fatalf("expected fallback network eip155:84532, got %v", out["network"])
	}
	extra, _ := out["extra"].(map[string]interface{})
	if extra["attempt"] != float64(1) {
		t.Fatalf("expected extra.attempt=1, got %v", out["extra"])
	}

	// Late settlement_pending (response or error form) after terminal completion must not restore authorization.
	settledPayload := []byte(`{"payload":"terminal-then-pending"}`)
	settledHash := hashBytes(settledPayload)
	recordVerifiedPayment(settledHash)
	ctx1, id1 := withSettleAttempt(t.Context())
	defer releaseSettleAttempt(id1)
	ctx2, id2 := withSettleAttempt(t.Context())
	defer releaseSettleAttempt(id2)
	if res, err := handleBeforeSettle(x402.FacilitatorSettleContext{Ctx: ctx1, PayloadBytes: settledPayload, Requirements: reqs}); err != nil || (res != nil && res.Abort) {
		t.Fatalf("expected attempt 1 authorized, got res=%+v err=%v", res, err)
	}
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{Ctx: ctx1, PayloadBytes: settledPayload, Requirements: reqs},
		Result:                   &x402.SettleResponse{ErrorReason: x402.ErrSettlementPending},
	})
	ctx1Retry, id1Retry := withSettleAttempt(t.Context())
	defer releaseSettleAttempt(id1Retry)
	if res, err := handleBeforeSettle(x402.FacilitatorSettleContext{Ctx: ctx1Retry, PayloadBytes: settledPayload, Requirements: reqs}); err != nil || (res != nil && res.Abort) {
		t.Fatalf("expected retry 1 authorized, got res=%+v err=%v", res, err)
	}
	if res, err := handleBeforeSettle(x402.FacilitatorSettleContext{Ctx: ctx2, PayloadBytes: settledPayload, Requirements: reqs}); err != nil || (res != nil && res.Abort) {
		t.Fatalf("expected retry 2 authorized, got res=%+v err=%v", res, err)
	}
	// Retry 1 confirms first and clears tracking.
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{Ctx: ctx1Retry, PayloadBytes: settledPayload, Requirements: reqs},
		Result:                   &x402.SettleResponse{Success: true},
	})
	// Retry 2 finishes late with settlement_pending (and a direct untracked error-form callback also arrives late).
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{Ctx: ctx2, PayloadBytes: settledPayload, Requirements: reqs},
		Result:                   &x402.SettleResponse{ErrorReason: x402.ErrSettlementPending},
	})
	_, _ = handleSettleFailure(x402.FacilitatorSettleFailureContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{PayloadBytes: settledPayload, Requirements: reqs},
		Error:                    pendingErr,
	})
	if res, _ := handleBeforeSettle(x402.FacilitatorSettleContext{PayloadBytes: settledPayload, Requirements: reqs}); res == nil || !res.Abort {
		t.Fatalf("expected late settlement_pending not to revive authorization, got res=%+v", res)
	}

	// Late settlement_pending from a completed generation cannot promote a fresh verification,
	// an outstanding attempt from the old generation cannot suppress unexpected_settle_error cleanup
	// for the fresh generation, and terminal cleanup retires all tracking map entries.
	resetSettlementTracking()
	reverifyPayload := []byte(`{"payload":"reverify-epoch"}`)
	reverifyHash := hashBytes(reverifyPayload)
	recordVerifiedPayment(reverifyHash)
	oldCtx1, oldID1 := withSettleAttempt(t.Context())
	defer releaseSettleAttempt(oldID1)
	oldCtx2, oldID2 := withSettleAttempt(t.Context())
	defer releaseSettleAttempt(oldID2)
	oldCtx3, oldID3 := withSettleAttempt(t.Context())
	defer releaseSettleAttempt(oldID3)
	_, _ = handleBeforeSettle(x402.FacilitatorSettleContext{Ctx: oldCtx1, PayloadBytes: reverifyPayload, Requirements: reqs})
	_, _ = handleBeforeSettle(x402.FacilitatorSettleContext{Ctx: oldCtx2, PayloadBytes: reverifyPayload, Requirements: reqs})
	_, _ = handleBeforeSettle(x402.FacilitatorSettleContext{Ctx: oldCtx3, PayloadBytes: reverifyPayload, Requirements: reqs})
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{Ctx: oldCtx1, PayloadBytes: reverifyPayload, Requirements: reqs},
		Result:                   &x402.SettleResponse{Success: true},
	})
	verificationMutex.RLock()
	_, epochRetained := authEpoch[reverifyHash]
	verificationMutex.RUnlock()
	if epochRetained {
		t.Fatalf("expected authEpoch entry retired after terminal cleanup")
	}
	recordVerifiedPayment(reverifyHash)
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{Ctx: oldCtx2, PayloadBytes: reverifyPayload, Requirements: reqs},
		Result:                   &x402.SettleResponse{ErrorReason: x402.ErrSettlementPending},
	})
	verificationMutex.RLock()
	revivedPending := pendingPayments[reverifyHash]
	verificationMutex.RUnlock()
	if revivedPending {
		t.Fatalf("expected stale settlement_pending not to mark fresh verification pending")
	}
	newCtx, newID := withSettleAttempt(t.Context())
	defer releaseSettleAttempt(newID)
	if res, err := handleBeforeSettle(x402.FacilitatorSettleContext{Ctx: newCtx, PayloadBytes: reverifyPayload, Requirements: reqs}); err != nil || (res != nil && res.Abort) {
		t.Fatalf("expected fresh generation attempt authorized, got res=%+v err=%v", res, err)
	}
	// While oldCtx3 from the retired generation is still outstanding, newCtx failing clears the fresh generation.
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{Ctx: newCtx, PayloadBytes: reverifyPayload, Requirements: reqs},
		Result:                   &x402.SettleResponse{ErrorReason: "unexpected_settle_error"},
	})
	if res, _ := handleBeforeSettle(x402.FacilitatorSettleContext{PayloadBytes: reverifyPayload, Requirements: reqs}); res == nil || !res.Abort {
		t.Fatalf("expected stale-generation attempt not to suppress fresh-generation cleanup, got res=%+v", res)
	}
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{Ctx: oldCtx3, PayloadBytes: reverifyPayload, Requirements: reqs},
		Result:                   &x402.SettleResponse{ErrorReason: x402.ErrSettlementPending},
	})
	verificationMutex.RLock()
	leaked := len(verifiedPayments) + len(pendingPayments) + len(authEpoch) + len(activeAttempts) + len(inFlightCounts)
	verificationMutex.RUnlock()
	if leaked != 0 {
		t.Fatalf("expected all tracking maps empty after retired attempts drain, remaining=%d", leaked)
	}

	// An expired caller does not evict verifiedPayments while an earlier fresh attempt is still in flight.
	inflightPayload := []byte(`{"payload":"inflight-ttl"}`)
	inflightHash := hashBytes(inflightPayload)
	recordVerifiedPayment(inflightHash)
	activeCtx, activeID := withSettleAttempt(t.Context())
	defer releaseSettleAttempt(activeID)
	if res, err := handleBeforeSettle(x402.FacilitatorSettleContext{Ctx: activeCtx, PayloadBytes: inflightPayload, Requirements: reqs}); err != nil || (res != nil && res.Abort) {
		t.Fatalf("expected fresh attempt authorized, got res=%+v err=%v", res, err)
	}
	verificationMutex.Lock()
	verifiedPayments[inflightHash] = time.Now().Unix() - 301
	verificationMutex.Unlock()
	if res, _ := handleBeforeSettle(x402.FacilitatorSettleContext{PayloadBytes: inflightPayload, Requirements: reqs}); res == nil || !res.Abort {
		t.Fatalf("expected expired late caller to abort, got res=%+v", res)
	}
	_ = handleAfterSettle(x402.FacilitatorSettleResultContext{
		FacilitatorSettleContext: x402.FacilitatorSettleContext{Ctx: activeCtx, PayloadBytes: inflightPayload, Requirements: reqs},
		Result:                   &x402.SettleResponse{ErrorReason: x402.ErrSettlementPending},
	})
	if res, err := handleBeforeSettle(x402.FacilitatorSettleContext{PayloadBytes: inflightPayload, Requirements: reqs}); err != nil || (res != nil && res.Abort) {
		t.Fatalf("expected in-flight attempt transitioning to pending to retain retry authorization, got res=%+v err=%v", res, err)
	}
}
