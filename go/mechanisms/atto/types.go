package atto

import "context"

// SendBlock is the x402 SEND profile. The native 64-bit fields use decimal strings.
type SendBlock struct {
	Type              string `json:"type"`
	Network           string `json:"network"`
	Version           uint16 `json:"version"`
	Algorithm         string `json:"algorithm"`
	Address           string `json:"address"`
	Height            string `json:"height"`
	Balance           string `json:"balance"`
	Timestamp         string `json:"timestamp"`
	Previous          string `json:"previous"`
	ReceiverAddress   string `json:"receiverAddress"`
	Amount            string `json:"amount"`
	PublicKey         string `json:"publicKey,omitempty"`
	ReceiverAlgorithm string `json:"receiverAlgorithm,omitempty"`
	ReceiverPublicKey string `json:"receiverPublicKey,omitempty"`
}

type Transaction struct {
	Block     SendBlock `json:"block"`
	Signature string    `json:"signature"`
	Work      string    `json:"work"`
}

type Account struct {
	Height                   uint64
	Balance                  uint64
	Version                  uint16
	LastTransactionHash      string
	LastTransactionTimestamp int64
}

// AccountReader reads an account from confirmed state. A nil account means canonical absence.
type AccountReader interface {
	GetAccount(ctx context.Context, network, publicKey string) (*Account, error)
}

// AttoNodeClient accesses a trusted canonical node. A nil transaction reports
// canonical absence on lookup or an unconfirmed submission on publication.
type AttoNodeClient interface {
	AccountReader
	GetTransaction(ctx context.Context, network, hash string) (*Transaction, error)
	SubmitTransaction(ctx context.Context, network string, tx Transaction) (*Transaction, error)
}

type WorkRequest struct {
	Network   string
	Timestamp int64
	Previous  string
}

type WorkGenerator func(ctx context.Context, request WorkRequest) (string, error)

type ClientAttoSigner interface {
	Address() string
	GetAccount(ctx context.Context, network, publicKey string) (*Account, error)
	GenerateWork(ctx context.Context, request WorkRequest) (string, error)
	SignBlockHash(ctx context.Context, hash [32]byte) (string, error)
}
