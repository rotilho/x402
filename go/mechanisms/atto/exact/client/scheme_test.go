package client

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	"github.com/x402-foundation/x402/go/v2/types"
)

const fixtureTime = 1789732800000

var errSignerUnavailable = errors.New("signer unavailable")

type fixtureSigner struct {
	key              ed25519.PrivateKey
	address          string
	account          *atto.Account
	err              error
	work, signature  string
	workErr, signErr error
}

func (s *fixtureSigner) Address() string { return s.address }
func (s *fixtureSigner) GetAccount(context.Context, string, string) (*atto.Account, error) {
	return s.account, s.err
}
func (s *fixtureSigner) GenerateWork(context.Context, atto.WorkRequest) (string, error) {
	return s.work, s.workErr
}
func (s *fixtureSigner) SignBlockHash(_ context.Context, hash [32]byte) (string, error) {
	if s.signature != "" || s.signErr != nil {
		return s.signature, s.signErr
	}
	return strings.ToLower(atto.Hex(ed25519.Sign(s.key, hash[:]))), nil
}

func fixture(t *testing.T) (*ExactAttoScheme, *fixtureSigner, types.PaymentRequirements) {
	t.Helper()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender, _ := atto.EncodeAddress(key[32:])
	payee, _ := atto.EncodeAddress([]byte(strings.Repeat("a", 32)))
	signer := &fixtureSigner{
		key: key, address: sender, work: "abcf000000000000",
		account: &atto.Account{
			Height: math.MaxUint64 - 1, Balance: atto.MaxAmount, LastTransactionTimestamp: fixtureTime,
			LastTransactionHash: "a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf",
		},
	}
	scheme := NewExactAttoScheme(signer)
	scheme.now = func() time.Time { return time.UnixMilli(fixtureTime) }
	return scheme, signer, types.PaymentRequirements{
		Scheme: atto.SchemeExact, Network: atto.NetworkLocal, Asset: atto.Asset, Amount: "500000000", PayTo: payee, MaxTimeoutSeconds: 60,
	}
}

func TestCreatePayment(t *testing.T) {
	s, signer, req := fixture(t)
	payload, err := s.CreatePaymentPayload(t.Context(), req, x402.PaymentPayloadContext{MaxAmountPerPayment: req.Amount})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(payload.Payload["transaction"])
	if err != nil {
		t.Fatal(err)
	}
	got, err := atto.ParseTransaction(raw, req.Network)
	if err != nil {
		t.Fatal(err)
	}
	if payload.X402Version != 2 || payload.Accepted.PayTo != req.PayTo || !got.VerifySignature() ||
		got.Height != math.MaxUint64 || got.Balance != atto.MaxAmount-500_000_000 ||
		got.Block.Address != signer.address || got.Block.ReceiverAddress != req.PayTo ||
		got.Timestamp != fixtureTime+1 || got.Transaction.Work != "ABCF000000000000" ||
		got.Block.Previous != strings.ToUpper(signer.account.LastTransactionHash) {
		t.Fatalf("unexpected payload %+v", payload)
	}
}

func TestClientRefusesInvalidOrExpiredPayments(t *testing.T) {
	for _, tt := range []struct {
		name, reason, limit string
		mutate              func(*fixtureSigner, *types.PaymentRequirements, *ExactAttoScheme)
	}{
		{"scheme", "supported Atto", "", func(_ *fixtureSigner, r *types.PaymentRequirements, _ *ExactAttoScheme) { r.Scheme = "bad" }},
		{"requirements", "asset atto", "", func(_ *fixtureSigner, r *types.PaymentRequirements, _ *ExactAttoScheme) { r.Asset = "bad" }},
		{"spend cap", "spend cap", "499999999", nil},
		{"same payee", "must differ", "", func(s *fixtureSigner, r *types.PaymentRequirements, _ *ExactAttoScheme) { r.PayTo = s.address }},
		{"signer address", "invalid Atto address", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) { s.address = "" }},
		{"node error", "signer unavailable", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) { s.err = errSignerUnavailable }},
		{"unopened", "unopened", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) { s.account = nil }},
		{"balance", "insufficient Atto balance", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) { s.account.Balance = 1 }},
		{"height", "unsupported Atto", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) {
			s.account.Height = math.MaxUint64
		}},
		{"timestamp wrap", "cannot advance", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) {
			s.account.LastTransactionTimestamp = math.MaxInt64
		}},
		{"future skew", "too far ahead", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) {
			s.account.LastTransactionTimestamp = fixtureTime + atto.MaxFutureMS
		}},
		{"malformed frontier", "previous", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) {
			s.account.LastTransactionHash = ""
		}},
		{"work error", "signer unavailable", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) {
			s.workErr = errSignerUnavailable
		}},
		{"false work", "invalid Atto work", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) { s.work = "0000000000000000" }},
		{"signing failed", "signer unavailable", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) {
			s.signErr = errSignerUnavailable
		}},
		{"signature format", "expected 64 bytes", "", func(s *fixtureSigner, _ *types.PaymentRequirements, _ *ExactAttoScheme) { s.signature = "bad" }},
		{"deadline while signing", "expired", "", func(_ *fixtureSigner, r *types.PaymentRequirements, s *ExactAttoScheme) {
			var reads int
			s.now = func() time.Time {
				reads++
				if reads == 1 {
					return time.UnixMilli(fixtureTime)
				}
				return time.UnixMilli(fixtureTime + int64(r.MaxTimeoutSeconds)*1000 + 2)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, signer, req := fixture(t)
			if tt.mutate != nil {
				tt.mutate(signer, &req, s)
			}
			if _, err := s.CreatePaymentPayload(t.Context(), req, x402.PaymentPayloadContext{MaxAmountPerPayment: tt.limit}); err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("want %q, got %v", tt.reason, err)
			}
		})
	}
}
