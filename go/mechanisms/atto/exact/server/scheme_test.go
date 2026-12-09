package server

import (
	"errors"
	"testing"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	"github.com/x402-foundation/x402/go/v2/types"
)

func TestExplicitPriceAndSupportedTerms(t *testing.T) {
	s := NewExactAttoScheme()
	if s.Scheme() != "exact" || s.DefaultAssetTransferMethod() != "native" || s.PaymentFlows()["native"].Default != x402.PaymentFlowAuthorization {
		t.Fatal("wrong Atto flow")
	}
	if decimals, ok := s.GetAssetDecimals("atto", atto.NetworkLive); !ok || decimals != 9 {
		t.Fatalf("decimals %d: %v", decimals, ok)
	}
	if _, ok := s.GetAssetDecimals("USD", atto.NetworkLive); ok {
		t.Fatal("advertised a USD asset")
	}
	for _, tt := range []struct {
		price   x402.Price
		network x402.Network
		ok      bool
	}{
		{x402.AssetAmount{Asset: "atto", Amount: "1"}, atto.NetworkLocal, true},
		{x402.AssetAmount{Asset: "atto", Amount: "0"}, atto.NetworkLocal, false},
		{x402.AssetAmount{Asset: "not-atto", Amount: "1"}, atto.NetworkLocal, false},
		{map[string]interface{}{"asset": "atto", "amount": "1"}, atto.NetworkBeta, true},
		{map[string]interface{}{"asset": "atto", "amount": 1}, atto.NetworkBeta, false},
		{x402.AssetAmount{Asset: "atto", Amount: "1"}, "ato:bad", false},
		{"$1", atto.NetworkLocal, false},
	} {
		got, err := s.ParsePrice(tt.price, tt.network)
		if tt.ok && (err != nil || got.Asset != "atto" || got.Amount != "1") {
			t.Fatalf("invalid result %+v %v", got, err)
		}
		if !tt.ok && err == nil {
			t.Fatalf("accepted invalid price %+v", tt.price)
		}
	}
	payee, _ := atto.EncodeAddress(make([]byte, 32))
	req := types.PaymentRequirements{Scheme: "exact", Network: atto.NetworkLocal, Asset: "atto", Amount: "1", PayTo: payee, MaxTimeoutSeconds: 10}
	if got, err := s.EnhancePaymentRequirements(t.Context(), req, types.SupportedKind{Extra: map[string]interface{}{"ignore": true}}, nil); err != nil || len(got.Extra) != 0 || got.PayTo != payee {
		t.Fatalf("enhancement changed requirements %+v: %v", got, err)
	}
	req.MaxTimeoutSeconds = 0
	if _, err := s.EnhancePaymentRequirements(t.Context(), req, types.SupportedKind{}, nil); err == nil {
		t.Fatal("accepted invalid timeout")
	}
	req.Scheme = "upto"
	if _, err := s.EnhancePaymentRequirements(t.Context(), req, types.SupportedKind{}, nil); err == nil {
		t.Fatal("accepted wrong scheme")
	}
}

func TestCustomMoneyParsers(t *testing.T) {
	s := NewExactAttoScheme().RegisterMoneyParser(func(string, x402.Network) (*x402.AssetAmount, error) { return nil, nil })
	if _, err := s.ParsePrice("$1", atto.NetworkBeta); err == nil {
		t.Fatal("empty parser chain converted money")
	}
	s.RegisterMoneyParser(func(amount string, network x402.Network) (*x402.AssetAmount, error) {
		if amount != "1.50" || network != atto.NetworkBeta {
			t.Errorf("unexpected parser input: %q, %q", amount, network)
		}
		return &x402.AssetAmount{Asset: "atto", Amount: "1500000000"}, nil
	})
	if got, err := s.ParsePrice("$1.50", atto.NetworkBeta); err != nil || got.Amount != "1500000000" {
		t.Fatalf("money conversion %+v: %v", got, err)
	}
	if _, err := s.ParsePrice(struct{}{}, atto.NetworkBeta); err == nil {
		t.Fatal("accepted invalid money input")
	}
	s = NewExactAttoScheme().RegisterMoneyParser(func(string, x402.Network) (*x402.AssetAmount, error) { return nil, errors.New("rate missing") })
	if _, err := s.ParsePrice("$1", atto.NetworkBeta); err == nil || err.Error() != "rate missing" {
		t.Fatalf("unexpected parser error %v", err)
	}
}
