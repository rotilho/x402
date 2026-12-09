package facilitator

import (
	"encoding/json"
	"slices"

	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	"github.com/x402-foundation/x402/go/v2/types"
)

type verifiedPayment struct {
	payment atto.DecodedPayment
	key     atto.AttoSettlementKey
	payer   string
	terms   string
}

func paymentTerms(req types.PaymentRequirements) string {
	// Method and flow are validated separately and resolve to the same defaults.
	terms, _ := json.Marshal([]interface{}{req.Scheme, req.Network, req.Asset, req.PayTo, req.Amount, req.MaxTimeoutSeconds})
	return string(terms)
}

func validateOffline(payload types.PaymentPayload, req types.PaymentRequirements, allowedNetworks []string, enforceAllowed bool) (verifiedPayment, string) {
	var checked verifiedPayment
	if payload.X402Version != 2 {
		return checked, "invalid_x402_version"
	}
	if req.Scheme != atto.SchemeExact {
		return checked, "invalid_scheme"
	}
	native := atto.NativeNetwork(req.Network)
	if native == "" || (enforceAllowed && !slices.Contains(allowedNetworks, req.Network)) {
		return checked, "invalid_network"
	}

	raw, marshalErr := json.Marshal(payload.Payload["transaction"])
	if got, ok := transactionNetwork(raw); ok && got != native {
		return checked, "invalid_network"
	}
	amount, err := atto.ValidateRequirements(req)
	if err != nil {
		return checked, "invalid_payment_requirements"
	}
	if _, err := atto.ValidateRequirements(payload.Accepted); err != nil {
		return checked, "invalid_payment_requirements"
	}
	checked.terms = paymentTerms(req)
	if paymentTerms(payload.Accepted) != checked.terms {
		return checked, "invalid_payment_requirements"
	}
	if marshalErr != nil {
		return checked, "invalid_payload"
	}
	payment, err := atto.ParseTransaction(raw, req.Network)
	if err != nil {
		return checked, "invalid_payload"
	}
	checked.payer = payment.Block.Address
	if payment.Block.ReceiverAddress != req.PayTo {
		return checked, "invalid_exact_atto_recipient_mismatch"
	}
	if payment.Amount != amount {
		return checked, "invalid_exact_atto_amount_mismatch"
	}
	if !payment.VerifySignature() {
		return checked, "invalid_exact_atto_signature"
	}
	if !atto.VerifyWork(atto.WorkRequest{Network: req.Network, Timestamp: payment.Timestamp, Previous: payment.Block.Previous}, payment.Work) {
		return checked, "invalid_exact_atto_pow"
	}
	checked.payment = payment
	checked.key = atto.AttoSettlementKey{Network: req.Network, Hash: atto.Hex(payment.Hash[:])}
	return checked, ""
}

// transactionNetwork reads only the native network so it can be checked before the transaction profile.
func transactionNetwork(raw json.RawMessage) (string, bool) {
	var transaction, block map[string]json.RawMessage
	if json.Unmarshal(raw, &transaction) != nil || json.Unmarshal(transaction["block"], &block) != nil {
		return "", false
	}
	var network *string
	if json.Unmarshal(block["network"], &network) != nil || network == nil {
		return "", false
	}
	return *network, true
}
