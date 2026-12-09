package server

import (
	"context"
	"errors"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	"github.com/x402-foundation/x402/go/v2/types"
)

// ExactAttoScheme offers native Atto payments in the authorization flow.
type ExactAttoScheme struct {
	moneyParsers []x402.MoneyParser
}

var _ x402.SchemeNetworkServer = (*ExactAttoScheme)(nil)
var _ x402.AssetDecimalsProvider = (*ExactAttoScheme)(nil)

func NewExactAttoScheme() *ExactAttoScheme { return &ExactAttoScheme{} }

func (*ExactAttoScheme) Scheme() string                     { return atto.SchemeExact }
func (*ExactAttoScheme) DefaultAssetTransferMethod() string { return atto.Native }

func (*ExactAttoScheme) PaymentFlows() map[string]x402.PaymentFlowConfig {
	return map[string]x402.PaymentFlowConfig{
		atto.Native: {Supported: []x402.PaymentFlowName{x402.PaymentFlowAuthorization}, Default: x402.PaymentFlowAuthorization},
	}
}

func (*ExactAttoScheme) GetAssetDecimals(asset string, network x402.Network) (int, bool) {
	if asset == atto.Asset && atto.NativeNetwork(string(network)) != "" {
		return atto.Decimals, true
	}
	return 0, false
}

// RegisterMoneyParser appends a conversion from money to atomic Atto units.
func (s *ExactAttoScheme) RegisterMoneyParser(parser x402.MoneyParser) *ExactAttoScheme {
	s.moneyParsers = append(s.moneyParsers, parser)
	return s
}

func (s *ExactAttoScheme) ParsePrice(price x402.Price, network x402.Network) (x402.AssetAmount, error) {
	if atto.NativeNetwork(string(network)) == "" {
		return x402.AssetAmount{}, errors.New("unsupported Atto network")
	}
	switch value := price.(type) {
	case x402.AssetAmount:
		_, err := atto.ValidateAmount(value.Asset, value.Amount)
		return value, err
	case map[string]interface{}:
		if amount, exists := value["amount"]; exists {
			units, _ := amount.(string)
			asset, _ := value["asset"].(string)
			extra, _ := value["extra"].(map[string]interface{})
			_, err := atto.ValidateAmount(asset, units)
			return x402.AssetAmount{Asset: asset, Amount: units, Extra: extra}, err
		}
	}
	if len(s.moneyParsers) > 0 {
		decimal, _, err := x402.ParseMoney(price)
		if err != nil {
			return x402.AssetAmount{}, err
		}
		for _, parser := range s.moneyParsers {
			result, err := parser(decimal, network)
			if err != nil {
				return x402.AssetAmount{}, err
			}
			if result != nil {
				_, err := atto.ValidateAmount(result.Asset, result.Amount)
				return *result, err
			}
		}
	}
	return x402.AssetAmount{}, errors.New("an Atto price requires an explicit atomic AssetAmount or a custom money parser")
}

func (s *ExactAttoScheme) EnhancePaymentRequirements(_ context.Context, req types.PaymentRequirements, _ types.SupportedKind, _ []string) (types.PaymentRequirements, error) {
	if req.Scheme != s.Scheme() || atto.NativeNetwork(req.Network) == "" {
		return types.PaymentRequirements{}, errors.New("expected exact payment requirements for a supported Atto network")
	}
	_, err := atto.ValidateRequirements(req)
	return req, err
}
