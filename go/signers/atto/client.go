// Package atto provides a local Ed25519 signer for Atto payments.
package atto

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
)

type ClientSignerOptions struct {
	// Node reads the confirmed sender frontier.
	Node atto.AccountReader
	// WorkerURL points to a work server with a POST /works endpoint.
	WorkerURL string
	// GenerateWork takes precedence over WorkerURL and local CPU search.
	GenerateWork atto.WorkGenerator
}

type ClientSigner struct {
	key     ed25519.PrivateKey
	address string
	node    atto.AccountReader
	work    atto.WorkGenerator
}

var _ atto.ClientAttoSigner = (*ClientSigner)(nil)

// NewClientSigner uses a raw 32-byte Ed25519 seed and the selected work source.
func NewClientSigner(seed []byte, options ClientSignerOptions) (*ClientSigner, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("an Atto Ed25519 seed must have 32 bytes")
	}
	if options.Node == nil {
		return nil, errors.New("an Atto account reader is required")
	}
	key := ed25519.NewKeyFromSeed(seed)
	address, err := atto.EncodeAddress(key[ed25519.SeedSize:])
	if err != nil {
		return nil, err
	}
	work := options.GenerateWork
	if work == nil {
		work = atto.GenerateWork
		if options.WorkerURL != "" {
			work, err = httpWorker(options.WorkerURL)
			if err != nil {
				return nil, err
			}
		}
	}
	return &ClientSigner{key: key, address: address, node: options.Node, work: work}, nil
}

func (s *ClientSigner) Address() string { return s.address }

func (s *ClientSigner) GetAccount(ctx context.Context, network, publicKey string) (*atto.Account, error) {
	return s.node.GetAccount(ctx, network, publicKey)
}

func (s *ClientSigner) SignBlockHash(_ context.Context, hash [32]byte) (string, error) {
	return atto.Hex(ed25519.Sign(s.key, hash[:])), nil
}

func (s *ClientSigner) GenerateWork(ctx context.Context, request atto.WorkRequest) (string, error) {
	return s.work(ctx, request)
}

func httpWorker(baseURL string) (atto.WorkGenerator, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, errors.New("invalid Atto worker URL")
	}
	endpoint := strings.TrimRight(parsed.String(), "/") + "/works"
	client := &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return func(ctx context.Context, work atto.WorkRequest) (string, error) {
		network := atto.NativeNetwork(work.Network)
		if network == "" {
			return "", errors.New("unsupported Atto work network")
		}
		target, err := atto.ReadHex(work.Previous, 32)
		if err != nil {
			return "", err
		}
		body, err := json.Marshal(struct {
			Network   string `json:"network"`
			Timestamp int64  `json:"timestamp"`
			Target    string `json:"target"`
		}{network, work.Timestamp, atto.Hex(target)})
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("the Atto worker returned HTTP %d", resp.StatusCode)
		}
		var result struct {
			Work string `json:"work"`
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
		if err != nil {
			return "", err
		}
		if len(data) > 4096 {
			return "", errors.New("the Atto worker response exceeds 4 KiB")
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return "", err
		}
		if result.Work == "" {
			return "", errors.New("the Atto worker response is missing work")
		}
		return result.Work, nil
	}, nil
}
