package facilitator

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	"github.com/x402-foundation/x402/go/v2/types"
)

var jsonNumberPattern = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)

// Request is the outer /verify or /settle body. Keeping the nested objects raw
// lets the scheme apply version, scheme, and network checks before decoding terms.
type Request struct {
	X402Version         int             `json:"x402Version"`
	PaymentPayload      json.RawMessage `json:"paymentPayload"`
	PaymentRequirements json.RawMessage `json:"paymentRequirements"`
}

func (r *Request) Network() string {
	if r == nil {
		return ""
	}
	var selected struct {
		Network string `json:"network"`
	}
	_ = json.Unmarshal(r.PaymentRequirements, &selected)
	return selected.Network
}

// TargetsAtto lets a multi-network facilitator route malformed Atto requests
// using either the selected or echoed network.
func (r *Request) TargetsAtto() bool {
	if r == nil {
		return false
	}
	if strings.HasPrefix(r.Network(), "atto:") {
		return true
	}
	var echoed struct {
		Accepted struct {
			Network string `json:"network"`
		} `json:"accepted"`
	}
	_ = json.Unmarshal(r.PaymentPayload, &echoed)
	return strings.HasPrefix(echoed.Accepted.Network, "atto:")
}

// ValidateRequest validates an outer Atto request strictly before dispatching to x402Facilitator
// so registered hooks execute while malformed requests still receive Atto wire error reasons.
func ValidateRequest(request *Request, allowedNetworks ...string) (payloadBytes, reqBytes []byte, reason, payer string) {
	payload, req, payloadBytes, reqBytes, reason := decodeRequest(request, allowedNetworks, true)
	if reason != "" {
		return nil, nil, reason, ""
	}
	checked, reason := validateOffline(payload, req, allowedNetworks, true)
	if reason != "" {
		return nil, nil, reason, checked.payer
	}
	return payloadBytes, reqBytes, "", ""
}

func (s *ExactAttoScheme) VerifyRequest(ctx context.Context, request *Request, fctx *x402.FacilitatorContext) (*x402.VerifyResponse, error) {
	payload, req, _, _, reason := decodeRequest(request, s.networks, len(s.networks) > 0)
	if reason != "" {
		return invalid(reason, ""), nil
	}
	return s.Verify(ctx, payload, req, fctx)
}

func (s *ExactAttoScheme) SettleRequest(ctx context.Context, request *Request, fctx *x402.FacilitatorContext) (*x402.SettleResponse, error) {
	payload, req, _, _, reason := decodeRequest(request, s.networks, len(s.networks) > 0)
	if reason != "" {
		return &x402.SettleResponse{ErrorReason: reason, Network: x402.Network(request.Network())}, nil
	}
	return s.Settle(ctx, payload, req, fctx)
}

type requirementFields types.PaymentRequirements

func decodeRequest(request *Request, allowedNetworks []string, enforceAllowed bool) (payload types.PaymentPayload, req types.PaymentRequirements, payloadBytes, reqBytes []byte, reason string) {
	if request == nil || request.X402Version != 2 {
		return payload, req, nil, nil, "invalid_x402_version"
	}
	var envelope struct {
		X402Version int                    `json:"x402Version"`
		Resource    *types.ResourceInfo    `json:"resource"`
		Payload     json.RawMessage        `json:"payload"`
		Accepted    json.RawMessage        `json:"accepted"`
		Extensions  map[string]interface{} `json:"extensions"`
	}
	envelopeErr := json.Unmarshal(request.PaymentPayload, &envelope)
	if envelope.X402Version != 2 {
		return payload, req, nil, nil, "invalid_x402_version"
	}
	var selected struct {
		Scheme  string `json:"scheme"`
		Network string `json:"network"`
	}
	_ = json.Unmarshal(request.PaymentRequirements, &selected)
	if selected.Scheme != atto.SchemeExact {
		return payload, req, nil, nil, "invalid_scheme"
	}
	native := atto.NativeNetwork(selected.Network)
	if native == "" || (enforceAllowed && !slices.Contains(allowedNetworks, selected.Network)) {
		return payload, req, nil, nil, "invalid_network"
	}

	var raw map[string]json.RawMessage
	_ = json.Unmarshal(envelope.Payload, &raw)
	if got, ok := transactionNetwork(raw["transaction"]); ok && got != native {
		return payload, req, nil, nil, "invalid_network"
	}

	var proposed, accepted requirementFields
	normReq, reqChanged, reqOK := decodeTerms(request.PaymentRequirements, &proposed)
	normAccepted, acceptedChanged, acceptedOK := decodeTerms(envelope.Accepted, &accepted)
	if !reqOK || !acceptedOK {
		return payload, req, nil, nil, "invalid_payment_requirements"
	}
	reqBytes = request.PaymentRequirements
	if reqChanged {
		reqBytes = normReq
	}
	payloadBytes = request.PaymentPayload
	if acceptedChanged {
		var rawEnvelope map[string]json.RawMessage
		if json.Unmarshal(request.PaymentPayload, &rawEnvelope) != nil {
			return payload, req, nil, nil, "invalid_payment_requirements"
		}
		rawEnvelope["accepted"] = normAccepted
		marshaled, err := json.Marshal(rawEnvelope)
		if err != nil {
			return payload, req, nil, nil, "invalid_payment_requirements"
		}
		payloadBytes = marshaled
	}

	req = types.PaymentRequirements(proposed)
	payload = types.PaymentPayload{
		X402Version: envelope.X402Version, Accepted: types.PaymentRequirements(accepted),
		Resource: envelope.Resource, Extensions: envelope.Extensions,
	}
	decoder := json.NewDecoder(bytes.NewReader(envelope.Payload))
	decoder.UseNumber()
	if envelopeErr != nil || decoder.Decode(&payload.Payload) != nil {
		// The offline validator still checks the terms before reporting a missing transaction.
		payload.Payload = nil
	}
	return payload, req, payloadBytes, reqBytes, ""
}

func decodeTerms(raw json.RawMessage, fields *requirementFields) ([]byte, bool, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false, false
	}
	if extra, present := obj["extra"]; present && bytes.Equal(bytes.TrimSpace(extra), []byte("null")) {
		return nil, false, false
	}
	timeoutRaw, present := obj["maxTimeoutSeconds"]
	if !present {
		return nil, false, false
	}
	timeout, ok := parseIntegralTimeout(timeoutRaw)
	if !ok {
		return nil, false, false
	}
	canonical := strconv.Itoa(timeout)
	normalized := raw
	changed := string(bytes.TrimSpace(timeoutRaw)) != canonical
	if changed {
		obj["maxTimeoutSeconds"] = json.RawMessage(canonical)
		var err error
		normalized, err = json.Marshal(obj)
		if err != nil {
			return nil, false, false
		}
	}
	return normalized, changed, json.Unmarshal(normalized, fields) == nil
}

func parseIntegralTimeout(raw json.RawMessage) (int, bool) {
	token := string(bytes.TrimSpace(raw))
	if len(token) == 0 || len(token) > 64 || !jsonNumberPattern.MatchString(token) {
		return 0, false
	}
	if idx := strings.IndexAny(token, "eE"); idx >= 0 {
		exp, err := strconv.Atoi(token[idx+1:])
		if err != nil || exp < -64 || exp > 64 {
			return 0, false
		}
	}
	rat, ok := new(big.Rat).SetString(token)
	if !ok || !rat.IsInt() || !rat.Num().IsInt64() {
		return 0, false
	}
	value := rat.Num().Int64()
	if value <= 0 || value > int64(math.MaxInt) {
		return 0, false
	}
	return int(value), true
}
