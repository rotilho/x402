package client

import (
	"context"
	"errors"
	"math"
	"math/big"
	"strconv"
	"time"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	"github.com/x402-foundation/x402/go/v2/types"
)

// ExactAttoScheme builds a signed SEND from the payer's confirmed frontier.
type ExactAttoScheme struct {
	signer atto.ClientAttoSigner
	now    func() time.Time
}

var _ x402.SchemeNetworkClient = (*ExactAttoScheme)(nil)

func NewExactAttoScheme(signer atto.ClientAttoSigner) *ExactAttoScheme {
	return &ExactAttoScheme{signer: signer, now: time.Now}
}

func (*ExactAttoScheme) Scheme() string { return atto.SchemeExact }

func (s *ExactAttoScheme) CreatePaymentPayload(ctx context.Context, req types.PaymentRequirements, payloadCtx x402.PaymentPayloadContext) (types.PaymentPayload, error) {
	network := atto.NativeNetwork(req.Network)
	if req.Scheme != s.Scheme() || network == "" {
		return types.PaymentPayload{}, errors.New("expected exact payment requirements for a supported Atto network")
	}
	amount, err := atto.ValidateRequirements(req)
	if err != nil {
		return types.PaymentPayload{}, err
	}
	if cap := payloadCtx.MaxAmountPerPayment; cap != "" {
		limit, ok := new(big.Int).SetString(cap, 10)
		if !ok || limit.Cmp(new(big.Int).SetUint64(amount)) < 0 {
			return types.PaymentPayload{}, errors.New("payment exceeds the Atto client spend cap")
		}
	}

	address := s.signer.Address()
	if address == req.PayTo {
		return types.PaymentPayload{}, errors.New("the Atto sender and recipient must differ")
	}
	publicKey, err := atto.DecodeAddress(address)
	if err != nil {
		return types.PaymentPayload{}, err
	}
	account, err := s.signer.GetAccount(ctx, req.Network, atto.Hex(publicKey))
	if err != nil {
		return types.PaymentPayload{}, err
	}
	if account == nil {
		return types.PaymentPayload{}, errors.New("the Atto payer account is unopened")
	}
	if account.Balance < amount {
		return types.PaymentPayload{}, errors.New("insufficient Atto balance")
	}
	if account.Version != 0 || account.Height == math.MaxUint64 {
		return types.PaymentPayload{}, errors.New("unsupported Atto account version or frontier")
	}
	now := s.now().UnixMilli()
	timestamp := now
	if account.LastTransactionTimestamp >= now {
		if account.LastTransactionTimestamp == math.MaxInt64 {
			return types.PaymentPayload{}, errors.New("the Atto sender timestamp cannot advance")
		}
		timestamp = account.LastTransactionTimestamp + 1
	}
	if atto.TimestampTooFarAhead(timestamp, now) {
		return types.PaymentPayload{}, errors.New("the Atto sender timestamp is too far ahead")
	}

	block, err := atto.DecodeBlock(atto.SendBlock{
		Type: "SEND", Network: network, Algorithm: "V1", Address: address, ReceiverAddress: req.PayTo,
		Height: strconv.FormatUint(account.Height+1, 10), Balance: strconv.FormatUint(account.Balance-amount, 10),
		Timestamp: strconv.FormatInt(timestamp, 10), Previous: account.LastTransactionHash,
		Amount: req.Amount,
	}, req.Network)
	if err != nil {
		return types.PaymentPayload{}, err
	}
	workRequest := atto.WorkRequest{Network: req.Network, Timestamp: timestamp, Previous: block.Block.Previous}
	generated, err := s.signer.GenerateWork(ctx, workRequest)
	if err != nil {
		return types.PaymentPayload{}, err
	}
	work, err := atto.ReadHex(generated, 8)
	if err != nil || !atto.VerifyWork(workRequest, work) {
		return types.PaymentPayload{}, errors.New("invalid Atto work from signer")
	}
	signed, err := s.signer.SignBlockHash(ctx, block.Hash)
	if err != nil {
		return types.PaymentPayload{}, err
	}
	signature, err := atto.ReadHex(signed, 64)
	if err != nil {
		return types.PaymentPayload{}, err
	}
	if atto.DeadlineExceeded(timestamp, s.now().UnixMilli(), req.MaxTimeoutSeconds) {
		return types.PaymentPayload{}, errors.New("the Atto payment expired during creation")
	}
	return types.PaymentPayload{
		X402Version: 2,
		Accepted:    req,
		Payload: map[string]interface{}{
			"transaction": atto.Transaction{Block: block.Block, Signature: atto.Hex(signature), Work: atto.Hex(work)},
		},
	}, nil
}
