package atto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type NodeOptions struct {
	URL     string
	URLs    map[string]string
	Timeout time.Duration
}

type NodeClient struct {
	defaultURL string
	urls       map[string]string
	http       *http.Client
}

type NodeHTTPError struct {
	Status int
}

func (e *NodeHTTPError) Error() string {
	return fmt.Sprintf("Atto node returned HTTP %d", e.Status)
}

var _ AttoNodeClient = (*NodeClient)(nil)

func NewNodeClient(options NodeOptions) (*NodeClient, error) {
	if (options.URL == "") == (len(options.URLs) == 0) {
		return nil, errors.New("configure an Atto node URL or a map of network URLs")
	}
	if options.Timeout < 0 {
		return nil, errors.New("a negative Atto node timeout is invalid")
	}
	if options.Timeout == 0 {
		options.Timeout = 30 * time.Second
	}
	client := &NodeClient{
		urls: make(map[string]string, len(options.URLs)),
		http: &http.Client{
			Timeout: options.Timeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	if options.URL != "" {
		base, err := endpoint(options.URL)
		if err != nil {
			return nil, err
		}
		client.defaultURL = base
	}
	for network, value := range options.URLs {
		if NativeNetwork(network) == "" {
			return nil, fmt.Errorf("unsupported Atto network %q", network)
		}
		base, err := endpoint(value)
		if err != nil {
			return nil, err
		}
		client.urls[network] = base
	}
	return client, nil
}

func endpoint(value string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", errors.New("invalid Atto node URL")
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func (n *NodeClient) request(ctx context.Context, network, method, path string, body []byte) ([]byte, error) {
	if NativeNetwork(network) == "" {
		return nil, fmt.Errorf("unsupported Atto network %q", network)
	}
	base := n.defaultURL
	if base == "" {
		base = n.urls[network]
	}
	if base == "" {
		return nil, fmt.Errorf("no Atto node configured for %s", network)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/x-ndjson")
	}
	resp, err := n.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound && method == http.MethodGet {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &NodeHTTPError{Status: resp.StatusCode}
	}

	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("the Atto node response exceeds 1 MiB")
	}
	return data, nil
}

func (n *NodeClient) GetAccount(ctx context.Context, network, publicKey string) (*Account, error) {
	key, err := ReadHex(publicKey, 32)
	if err != nil {
		return nil, err
	}
	data, err := n.request(ctx, network, http.MethodGet, "accounts/"+Hex(key), nil)
	if err != nil || data == nil {
		return nil, err
	}

	var raw struct {
		Network                  string          `json:"network"`
		Algorithm                string          `json:"algorithm"`
		PublicKey                string          `json:"publicKey"`
		Version                  json.RawMessage `json:"version"`
		Height                   json.RawMessage `json:"height"`
		Balance                  json.RawMessage `json:"balance"`
		LastTransactionHash      string          `json:"lastTransactionHash"`
		LastTransactionTimestamp json.RawMessage `json:"lastTransactionTimestamp"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if raw.Network != NativeNetwork(network) || raw.Algorithm != "V1" || !strings.EqualFold(raw.PublicKey, Hex(key)) {
		return nil, errors.New("invalid Atto account identity")
	}
	version, err := readUint(string(raw.Version), 0, 65535)
	if err != nil {
		return nil, fmt.Errorf("account version: %w", err)
	}
	height, err := readUint(string(raw.Height), 1, ^uint64(0))
	if err != nil {
		return nil, fmt.Errorf("account height: %w", err)
	}
	balance, err := readUint(string(raw.Balance), 0, MaxAmount)
	if err != nil {
		return nil, fmt.Errorf("account balance: %w", err)
	}
	timestamp, err := readTimestamp(string(raw.LastTransactionTimestamp))
	if err != nil {
		return nil, fmt.Errorf("account timestamp: %w", err)
	}
	hash, err := ReadHex(raw.LastTransactionHash, 32)
	if err != nil {
		return nil, fmt.Errorf("account frontier: %w", err)
	}
	return &Account{Height: height, Balance: balance, Version: uint16(version),
		LastTransactionHash: Hex(hash), LastTransactionTimestamp: timestamp}, nil
}

func (n *NodeClient) GetTransaction(ctx context.Context, network, hash string) (*Transaction, error) {
	key, err := ReadHex(hash, 32)
	if err != nil {
		return nil, err
	}
	data, err := n.request(ctx, network, http.MethodGet, "transactions/"+Hex(key), nil)
	if err != nil || data == nil {
		return nil, err
	}
	payment, err := parseTransaction(data, network, true)
	if err != nil {
		return nil, err
	}
	return &payment.Transaction, nil
}

func (n *NodeClient) SubmitTransaction(ctx context.Context, network string, tx Transaction) (*Transaction, error) {
	payment, err := DecodeTransaction(tx, network)
	if err != nil {
		return nil, err
	}
	block := payment.Block
	block.PublicKey = Hex(payment.PublicKey)
	block.ReceiverAlgorithm = "V1"
	block.ReceiverPublicKey = Hex(payment.ReceiverPublicKey)
	body, err := json.Marshal(struct {
		Transaction
		Block struct {
			SendBlock
			Height    uint64 `json:"height"`
			Balance   uint64 `json:"balance"`
			Timestamp int64  `json:"timestamp"`
			Amount    uint64 `json:"amount"`
		} `json:"block"`
	}{
		Transaction: payment.Transaction,
		Block: struct {
			SendBlock
			Height    uint64 `json:"height"`
			Balance   uint64 `json:"balance"`
			Timestamp int64  `json:"timestamp"`
			Amount    uint64 `json:"amount"`
		}{block, payment.Height, payment.Balance, payment.Timestamp, payment.Amount},
	})
	if err != nil {
		return nil, err
	}
	data, err := n.request(ctx, network, http.MethodPost, "transactions/stream?deduplicate=true", body)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return nil, err
	}
	confirmed, err := parseTransaction(data, network, true)
	if err != nil {
		return nil, err
	}
	return &confirmed.Transaction, nil
}
