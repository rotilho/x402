package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	attoFacilitator "github.com/x402-foundation/x402/go/v2/mechanisms/atto/exact/facilitator"
	"github.com/x402-foundation/x402/go/v2/types"
)

type stubAttoNode struct {
	account atto.Account
	tx      *atto.Transaction
}

func (n *stubAttoNode) GetAccount(context.Context, string, string) (*atto.Account, error) {
	copy := n.account
	return &copy, nil
}

func (n *stubAttoNode) GetTransaction(context.Context, string, string) (*atto.Transaction, error) {
	return n.tx, nil
}

func (n *stubAttoNode) SubmitTransaction(_ context.Context, _ string, tx atto.Transaction) (*atto.Transaction, error) {
	n.tx = &tx
	return &tx, nil
}

func sampleAttoBody(t *testing.T, timeoutToken string) ([]byte, atto.Account) {
	t.Helper()
	const prev = "A0A1A2A3A4A5A6A7A8A9AAABACADAEAFB0B1B2B3B4B5B6B7B8B9BABBBCBDBEBF"
	ts := time.Now().UnixMilli()
	payerKey := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender, _ := atto.EncodeAddress(payerKey[32:])
	payee, _ := atto.EncodeAddress([]byte(strings.Repeat("x", 32)))
	block, err := atto.DecodeBlock(atto.SendBlock{
		Type: "SEND", Network: "LOCAL", Algorithm: "V1", Address: sender, ReceiverAddress: payee,
		Previous: prev, Timestamp: strconv.FormatInt(ts, 10), Height: "2", Balance: "9500000000", Amount: "500000000",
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
	raw, _ := json.Marshal(map[string]interface{}{
		"x402Version":         2,
		"paymentPayload":      payload,
		"paymentRequirements": req,
	})
	if timeoutToken != "" {
		raw = []byte(strings.ReplaceAll(string(raw), `"maxTimeoutSeconds":60`, `"maxTimeoutSeconds":`+timeoutToken))
	}
	return raw, atto.Account{Height: 1, Balance: 10_000_000_000, LastTransactionHash: prev, LastTransactionTimestamp: ts - 1}
}

func TestAllNetworksRouterAttoHooksAndNetworkGuard(t *testing.T) {
	body, account := sampleAttoBody(t, "60.0")
	node := &stubAttoNode{account: account}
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
	facilitator := x402.Newx402Facilitator()
	facilitator.Register([]x402.Network{atto.NetworkLocal}, scheme)

	var afterVerifyCalled, afterSettleCalled bool
	facilitator.OnAfterVerify(func(x402.FacilitatorVerifyResultContext) error {
		afterVerifyCalled = true
		return nil
	})
	facilitator.OnAfterSettle(func(x402.FacilitatorSettleResultContext) error {
		afterSettleCalled = true
		return nil
	})

	post := func(r http.Handler, path string, payload []byte) map[string]interface{} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned status %d: %s", path, rec.Code, rec.Body.String())
		}
		var out map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s invalid json: %v", path, err)
		}
		return out
	}

	// Unconfigured network and disabled Atto return HTTP 200 invalid_network.
	for _, allowed := range [][]string{{atto.NetworkBeta}, nil} {
		r := newAllNetworksRouter(facilitator, allowed)
		if got := post(r, "/verify", body)["invalidReason"]; got != "invalid_network" {
			t.Fatalf("allowed=%v verify got %v", allowed, got)
		}
		if got := post(r, "/settle", body)["errorReason"]; got != "invalid_network" {
			t.Fatalf("allowed=%v settle got %v", allowed, got)
		}
	}

	r := newAllNetworksRouter(facilitator, []string{atto.NetworkLocal})
	if got := post(r, "/verify", []byte(`{}`))["invalidReason"]; got != "invalid_x402_version" {
		t.Fatalf("empty verify got %v", got)
	}
	v := post(r, "/verify", body)
	if v["isValid"] != true {
		t.Fatalf("expected valid verify with 60.0 timeout, got %v", v)
	}
	if !afterVerifyCalled {
		t.Fatal("expected OnAfterVerify hook to fire")
	}
	s := post(r, "/settle", body)
	if s["success"] != true {
		t.Fatalf("expected successful settle with 60.0 timeout, got %v", s)
	}
	if !afterSettleCalled {
		t.Fatal("expected OnAfterSettle hook to fire")
	}
}
