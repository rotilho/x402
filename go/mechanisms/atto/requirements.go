package atto

import (
	"errors"
	"math"
	"strings"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"
)

func ValidateAmount(asset, amount string) (uint64, error) {
	if asset != Asset {
		return 0, errors.New("an exact Atto payment requires asset atto")
	}
	return readUint(amount, 1, MaxAmount)
}

func ValidateRequirements(requirements types.PaymentRequirements) (uint64, error) {
	amount, err := ValidateAmount(requirements.Asset, requirements.Amount)
	if err != nil {
		return 0, err
	}
	if _, err := DecodeAddress(requirements.PayTo); err != nil {
		return 0, err
	}
	if requirements.MaxTimeoutSeconds <= 0 {
		return 0, errors.New("maxTimeoutSeconds must be positive")
	}
	if value, ok := requirements.Extra["assetTransferMethod"]; ok && value != Native {
		return 0, errors.New("an exact Atto payment requires the native method")
	}
	if value, ok := requirements.Extra["paymentFlow"]; ok && value != string(x402.PaymentFlowAuthorization) {
		return 0, errors.New("an exact Atto payment requires the authorization flow")
	}
	return amount, nil
}

// DeadlineExceeded compares the exact millisecond interval without multiplying the timeout.
func DeadlineExceeded(timestamp, now int64, timeoutSeconds int) bool {
	return now > timestamp && (uint64(now)-uint64(timestamp)-1)/1000 >= uint64(timeoutSeconds)
}

func TimestampTooFarAhead(timestamp, now int64) bool {
	return timestamp > now && uint64(timestamp)-uint64(now) > MaxFutureMS
}

func ValidateAccountState(payment DecodedBlock, account *Account, now int64, timeoutSeconds int) string {
	if account == nil || account.Height == math.MaxUint64 || payment.Height != account.Height+1 ||
		!strings.EqualFold(payment.Block.Previous, account.LastTransactionHash) || payment.Block.Version < account.Version {
		return "invalid_exact_atto_chain_state"
	}
	if account.Balance < payment.Amount {
		return "insufficient_funds"
	}
	if account.Balance-payment.Amount != payment.Balance {
		return "invalid_exact_atto_chain_state"
	}
	if payment.Timestamp <= account.LastTransactionTimestamp || TimestampTooFarAhead(payment.Timestamp, now) ||
		DeadlineExceeded(payment.Timestamp, now, timeoutSeconds) {
		return "invalid_exact_atto_timestamp"
	}
	return ""
}
