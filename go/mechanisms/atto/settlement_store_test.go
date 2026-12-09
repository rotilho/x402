package atto

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
)

func TestInMemorySettlementStore(t *testing.T) {
	ctx := t.Context()
	if _, err := NewInMemoryAttoSettlementStore(0); err == nil {
		t.Fatal("accepted empty capacity")
	}
	store, _ := NewInMemoryAttoSettlementStore(1)
	key := AttoSettlementKey{NetworkLocal, "aa"}
	other := AttoSettlementKey{NetworkBeta, "AA"}
	claim := AttoSettlementClaim{ID: "original", State: InFlight, Recovery: &AttoSettlementAttribution{Identifier: "first"}}
	var inserted atomic.Int32
	var workers sync.WaitGroup
	for range 32 {
		workers.Go(func() {
			existing, err := store.Claim(ctx, key, claim)
			if err != nil {
				t.Error(err)
			} else if existing == nil {
				inserted.Add(1)
			} else {
				existing.Recovery.Identifier = "changed"
			}
		})
	}
	workers.Wait()
	if inserted.Load() != 1 {
		t.Fatalf("%d claims inserted", inserted.Load())
	}
	claim.Recovery.Identifier = "caller mutation"
	if got, _ := store.Get(ctx, AttoSettlementKey{NetworkLocal, "AA"}); got.Recovery.Identifier != "first" {
		t.Fatal("store returned aliased state")
	}
	if err := store.Release(ctx, key, "wrong"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(ctx, other, claim); !errors.Is(err, ErrSettlementStoreFull) {
		t.Fatalf("evicted an in-flight claim: %v", err)
	}
	if ok, _ := store.Transition(ctx, key, "wrong", InFlight, Pending, ""); ok {
		t.Fatal("wrong owner transitioned claim")
	}
	if ok, err := store.Transition(ctx, key, claim.ID, InFlight, Pending, ""); !ok || err != nil {
		t.Fatalf("could not promote: %v", err)
	}
	_ = store.Release(ctx, key, claim.ID)
	if _, err := store.Claim(ctx, other, claim); !errors.Is(err, ErrSettlementStoreFull) {
		t.Fatalf("removed unresolved pending claim: %v", err)
	}
	if ok, err := store.Transition(ctx, key, claim.ID, Pending, Confirmed, ""); ok || err == nil {
		t.Fatal("accepted terminal transition without resolution ID")
	}
	if ok, err := store.Transition(ctx, key, claim.ID, Pending, Confirmed, "winner"); !ok || err != nil {
		t.Fatalf("could not confirm: %v", err)
	}
	if got, _ := store.Get(ctx, key); got.State != Confirmed || got.ResolutionID != "winner" {
		t.Fatalf("missing terminal resolution: %+v", got)
	}
	if _, err := store.Claim(ctx, other, claim); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.Get(ctx, key); got != nil {
		t.Fatalf("terminal claim should have evicted: %+v", got)
	}
	_ = store.Release(ctx, other, claim.ID)
	if got, _ := store.Get(ctx, other); got != nil {
		t.Fatal("release did not remove matching in-flight claim")
	}
}

func TestAccountStateOrderAndOverflow(t *testing.T) {
	tx, err := ParseTransaction([]byte(fixture), NetworkLocal)
	if err != nil {
		t.Fatal(err)
	}
	payment := tx.DecodedBlock
	account := Account{Height: 1, Balance: 10_000_000_000, LastTransactionHash: payment.Block.Previous, LastTransactionTimestamp: payment.Timestamp - 1}
	for _, tt := range []struct {
		name, reason string
		change       func(*Account, *DecodedBlock)
	}{
		{"valid", "", func(*Account, *DecodedBlock) {}},
		{"height wrap", "invalid_exact_atto_chain_state", func(a *Account, b *DecodedBlock) { a.Height = math.MaxUint64; b.Height = 0 }},
		{"version", "invalid_exact_atto_chain_state", func(a *Account, _ *DecodedBlock) { a.Version = 1 }},
		{"funding before timestamp", "insufficient_funds", func(a *Account, b *DecodedBlock) { a.Balance = b.Amount - 1; a.LastTransactionTimestamp = b.Timestamp }},
		{"balance wrap", "invalid_exact_atto_chain_state", func(a *Account, b *DecodedBlock) { b.Balance = math.MaxUint64; a.Balance = b.Amount }},
		{"strict timestamp", "invalid_exact_atto_timestamp", func(a *Account, b *DecodedBlock) { a.LastTransactionTimestamp = b.Timestamp }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := account, payment
			tt.change(&a, &b)
			if got := ValidateAccountState(b, &a, payment.Timestamp, 60); got != tt.reason {
				t.Fatalf("got %q want %q", got, tt.reason)
			}
		})
	}
}
