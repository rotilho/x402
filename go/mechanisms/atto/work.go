package atto

import (
	"context"
	"encoding/binary"
	"errors"
	"math/big"
	"time"

	"golang.org/x/crypto/blake2b"
)

const (
	initialInstantMS     = 1_704_067_200_000
	initialLiveThreshold = 8_589_934_591
	maxDateMS            = 8_640_000_000_000_000
)

// WorkThreshold returns the inclusive native threshold. ok is false before the work schedule.
func WorkThreshold(network string, timestamp int64) (threshold uint64, ok bool) {
	params, ok := networks[network]
	if !ok || timestamp < initialInstantMS {
		return 0, false
	}
	if timestamp > maxDateMS {
		return 0, true
	}

	years := time.UnixMilli(timestamp).UTC().Year() - 2024
	initial := initialLiveThreshold * params.factor
	// Even the largest initial threshold is less than 2^50.
	if years/2 >= 50 {
		return 0, true
	}
	divisor := uint64(1) << (years / 2)
	if years%2 != 0 {
		// Floor of sqrt(2 * divisor^2), even when the radicand exceeds uint64.
		n := new(big.Int).SetUint64(divisor)
		n.Mul(n, n).Lsh(n, 1)
		divisor = n.Sqrt(n).Uint64()
	}
	return initial / divisor, true
}

func workInput(request WorkRequest) ([40]byte, error) {
	var input [40]byte
	previous, err := ReadHex(request.Previous, 32)
	copy(input[8:], previous)
	return input, err
}

func VerifyWork(request WorkRequest, work []byte) bool {
	threshold, ok := WorkThreshold(request.Network, request.Timestamp)
	if !ok || len(work) != 8 {
		return false
	}
	input, err := workInput(request)
	if err != nil {
		return false
	}
	copy(input[:8], work)
	digest, _ := blake2b.New(8, nil)
	_, _ = digest.Write(input[:])
	return binary.LittleEndian.Uint64(digest.Sum(nil)) <= threshold
}

// GenerateWork performs a bounded local CPU search. Configure a worker on higher-difficulty networks.
func GenerateWork(ctx context.Context, request WorkRequest) (string, error) {
	threshold, ok := WorkThreshold(request.Network, request.Timestamp)
	if !ok {
		return "", errors.New("timestamp or network is outside the Atto work schedule")
	}
	input, err := workInput(request)
	if err != nil {
		return "", err
	}
	digest, _ := blake2b.New(8, nil)
	var sum [8]byte
	for nonce := uint64(0); nonce < 1_000_000; nonce++ {
		if nonce%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		binary.LittleEndian.PutUint64(input[:8], nonce)
		digest.Reset()
		_, _ = digest.Write(input[:])
		if binary.LittleEndian.Uint64(digest.Sum(sum[:0])) <= threshold {
			return Hex(input[:8]), nil
		}
	}
	return "", errors.New("local Atto work search exhausted, configure a work generator or worker URL")
}
