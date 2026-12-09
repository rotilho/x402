package atto

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/blake2b"
)

const addressPrefix = "atto://"

var addressEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func EncodeAddress(publicKey []byte) (string, error) {
	if len(publicKey) != ed25519.PublicKeySize {
		return "", errors.New("an Atto V1 public key must have 32 bytes")
	}
	var data [38]byte
	copy(data[1:33], publicKey)
	checksum, _ := blake2b.New(5, nil)
	_, _ = checksum.Write(data[:33])
	copy(data[33:], checksum.Sum(nil))
	return addressPrefix + addressEncoding.EncodeToString(data[:]), nil
}

func DecodeAddress(address string) ([]byte, error) {
	if len(address) != len(addressPrefix)+61 || !strings.HasPrefix(address, addressPrefix) {
		return nil, errors.New("invalid Atto address")
	}
	data, err := addressEncoding.DecodeString(address[len(addressPrefix):])
	if err != nil || len(data) != 38 || data[0] != 0 {
		return nil, errors.New("invalid Atto address")
	}
	key := data[1:33]
	canonical, _ := EncodeAddress(key)
	if canonical != address {
		return nil, errors.New("invalid Atto address")
	}
	return key, nil
}

func ReadHex(value string, length int) ([]byte, error) {
	if len(value) != length*2 {
		return nil, fmt.Errorf("expected %d bytes of Atto hex", length)
	}
	return hex.DecodeString(value)
}

func Hex(value []byte) string {
	return strings.ToUpper(hex.EncodeToString(value))
}

func isDecimal(value string, signed bool) bool {
	if len(value) == 0 || len(value) > 20 {
		return false
	}
	if signed && value[0] == '-' {
		value = value[1:]
		if len(value) == 0 || value[0] == '0' {
			return false
		}
	}
	if len(value) > 1 && value[0] == '0' {
		return false
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func readUint(value string, minValue, maxValue uint64) (uint64, error) {
	if !isDecimal(value, false) {
		return 0, errors.New("expected a canonical Atto unsigned integer")
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil || n < minValue || n > maxValue {
		return 0, errors.New("unsigned integer out of Atto range")
	}
	return n, nil
}

func readTimestamp(value string) (int64, error) {
	if !isDecimal(value, true) {
		return 0, errors.New("expected a canonical Atto timestamp")
	}
	return strconv.ParseInt(value, 10, 64)
}

type DecodedBlock struct {
	Block             SendBlock
	Hash              [32]byte
	PublicKey         []byte
	ReceiverPublicKey []byte
	Height            uint64
	Balance           uint64
	Timestamp         int64
	Amount            uint64
}

// DecodeBlock validates and hashes the 134-byte native SEND block.
func DecodeBlock(block SendBlock, network string) (DecodedBlock, error) {
	params, ok := networks[network]
	if !ok || block.Type != "SEND" || block.Network != params.native || block.Version != 0 || block.Algorithm != "V1" {
		return DecodedBlock{}, errors.New("invalid Atto SEND block tag, network, version, or algorithm")
	}
	sender, err := DecodeAddress(block.Address)
	if err != nil {
		return DecodedBlock{}, err
	}
	receiver, err := DecodeAddress(block.ReceiverAddress)
	if err != nil {
		return DecodedBlock{}, err
	}
	if bytes.Equal(sender, receiver) ||
		(block.PublicKey != "" && !strings.EqualFold(block.PublicKey, Hex(sender))) ||
		(block.ReceiverAlgorithm != "" && block.ReceiverAlgorithm != "V1") ||
		(block.ReceiverPublicKey != "" && !strings.EqualFold(block.ReceiverPublicKey, Hex(receiver))) {
		return DecodedBlock{}, errors.New("invalid Atto sender or recipient fields")
	}

	height, err := readUint(block.Height, 2, ^uint64(0))
	if err != nil {
		return DecodedBlock{}, fmt.Errorf("height: %w", err)
	}
	balance, err := readUint(block.Balance, 0, MaxAmount)
	if err != nil {
		return DecodedBlock{}, fmt.Errorf("balance: %w", err)
	}
	timestamp, err := readTimestamp(block.Timestamp)
	if err != nil {
		return DecodedBlock{}, fmt.Errorf("timestamp: %w", err)
	}
	amount, err := readUint(block.Amount, 1, MaxAmount)
	if err != nil {
		return DecodedBlock{}, fmt.Errorf("amount: %w", err)
	}
	previous, err := ReadHex(block.Previous, 32)
	if err != nil {
		return DecodedBlock{}, fmt.Errorf("previous: %w", err)
	}

	var native [134]byte
	native[0], native[1] = 2, params.blockByte
	copy(native[5:37], sender)
	binary.LittleEndian.PutUint64(native[37:45], height)
	binary.LittleEndian.PutUint64(native[45:53], balance)
	binary.LittleEndian.PutUint64(native[53:61], uint64(timestamp))
	copy(native[61:93], previous)
	copy(native[94:126], receiver)
	binary.LittleEndian.PutUint64(native[126:134], amount)

	block.Previous = Hex(previous)
	block.PublicKey, block.ReceiverAlgorithm, block.ReceiverPublicKey = "", "", ""
	return DecodedBlock{
		Block: block, Hash: blake2b.Sum256(native[:]), PublicKey: sender, ReceiverPublicKey: receiver,
		Height: height, Balance: balance, Timestamp: timestamp, Amount: amount,
	}, nil
}

type DecodedPayment struct {
	DecodedBlock
	Transaction Transaction
	Signature   []byte
	Work        []byte
}

func DecodeTransaction(tx Transaction, network string) (DecodedPayment, error) {
	block, err := DecodeBlock(tx.Block, network)
	if err != nil {
		return DecodedPayment{}, err
	}
	signature, err := ReadHex(tx.Signature, ed25519.SignatureSize)
	if err != nil {
		return DecodedPayment{}, err
	}
	work, err := ReadHex(tx.Work, 8)
	if err != nil {
		return DecodedPayment{}, err
	}
	tx = Transaction{Block: block.Block, Signature: Hex(signature), Work: Hex(work)}
	return DecodedPayment{DecodedBlock: block, Transaction: tx, Signature: signature, Work: work}, nil
}

func (payment DecodedPayment) VerifySignature() bool {
	return ed25519.Verify(payment.PublicKey, payment.Hash[:], payment.Signature)
}

// ParseTransaction decodes and validates the x402 transaction profile.
func ParseTransaction(data []byte, network string) (DecodedPayment, error) {
	return parseTransaction(data, network, false)
}

func parseTransaction(data []byte, network string, native bool) (DecodedPayment, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return DecodedPayment{}, err
	}
	var block map[string]json.RawMessage
	if err := json.Unmarshal(envelope["block"], &block); err != nil {
		return DecodedPayment{}, err
	}
	var tx Transaction
	for name, dest := range map[string]*string{"signature": &tx.Signature, "work": &tx.Work} {
		if err := json.Unmarshal(envelope[name], dest); err != nil {
			return DecodedPayment{}, err
		}
	}
	if string(block["version"]) != "0" {
		return DecodedPayment{}, errors.New("expected Atto SEND version 0")
	}
	for name, dest := range map[string]*string{
		"type": &tx.Block.Type, "network": &tx.Block.Network, "algorithm": &tx.Block.Algorithm,
		"address": &tx.Block.Address, "previous": &tx.Block.Previous, "receiverAddress": &tx.Block.ReceiverAddress,
		"publicKey": &tx.Block.PublicKey, "receiverAlgorithm": &tx.Block.ReceiverAlgorithm, "receiverPublicKey": &tx.Block.ReceiverPublicKey,
	} {
		value, exists := block[name]
		if !exists {
			continue
		}
		if err := json.Unmarshal(value, dest); err != nil || *dest == "" {
			return DecodedPayment{}, fmt.Errorf("invalid Atto %s", name)
		}
	}
	for name, dest := range map[string]*string{
		"height": &tx.Block.Height, "balance": &tx.Block.Balance, "timestamp": &tx.Block.Timestamp, "amount": &tx.Block.Amount,
	} {
		if native {
			*dest = string(block[name])
		} else if err := json.Unmarshal(block[name], dest); err != nil {
			return DecodedPayment{}, err
		}
	}
	var err error
	if native && tx.Block.Address == "" && tx.Block.Algorithm == "V1" {
		tx.Block.Address, err = addressFromHex(tx.Block.PublicKey)
		if err != nil {
			return DecodedPayment{}, err
		}
	}
	if native && tx.Block.ReceiverAddress == "" && tx.Block.ReceiverAlgorithm == "V1" {
		tx.Block.ReceiverAddress, err = addressFromHex(tx.Block.ReceiverPublicKey)
		if err != nil {
			return DecodedPayment{}, err
		}
	}
	return DecodeTransaction(tx, network)
}

func addressFromHex(value string) (string, error) {
	key, err := ReadHex(value, 32)
	if err != nil {
		return "", err
	}
	return EncodeAddress(key)
}
