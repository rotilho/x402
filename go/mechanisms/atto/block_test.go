package atto

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

const fixture = `{
  "block": {
    "type": "SEND", "network": "LOCAL", "version": 0, "algorithm": "V1",
    "address": "atto://aab2cb576phbbpq5odorrz2lycmwpzgwgcn2kdk7dxoimzaskuy3rg4s6qz6c",
    "height": "2", "balance": "9500000000", "timestamp": "1789732800000",
    "previous": "A0A1A2A3A4A5A6A7A8A9AAABACADAEAFB0B1B2B3B4B5B6B7B8B9BABBBCBDBEBF",
    "receiverAddress": "atto://aaqccirdeqssmjzifevcwlbnfyxtamjsgm2dknrxha4tuoz4hu7d76lv23r6q",
    "amount": "500000000"
  },
  "signature": "0859A4636878EC4A6D43F9198F6A49E09773122BBE7797F71866DCC965C602E5EC5598347729945455E840EC484DB88ECE606CA4E985C56AF2D7C1B6FBB6540D",
  "work": "ABCF000000000000"
}`

const fixtureHash = "DEDCDD3B58E06441BD653FA01B917A943C05EAFAABF140B24BADB07B2BD2EEE0"

func TestSpecVector(t *testing.T) {
	payment, err := ParseTransaction([]byte(fixture), NetworkLocal)
	if err != nil {
		t.Fatal(err)
	}
	if got := Hex(payment.Hash[:]); got != fixtureHash || !payment.VerifySignature() {
		t.Fatalf("unexpected hash/signature %s", got)
	}
	work := WorkRequest{NetworkLocal, payment.Timestamp, payment.Block.Previous}
	if !VerifyWork(work, payment.Work) {
		t.Fatal("spec work rejected on LOCAL")
	}
	work.Network = NetworkLive
	if VerifyWork(work, payment.Work) {
		t.Fatal("spec work accepted on LIVE")
	}
	work.Previous = "not hex"
	if VerifyWork(work, payment.Work) {
		t.Fatal("accepted malformed work target")
	}

	key := Hex(payment.PublicKey)
	receiver := Hex(payment.ReceiverPublicKey)
	compatible := strings.Replace(fixture, `"type": "SEND"`,
		`"publicKey":"`+strings.ToLower(key)+`","receiverAlgorithm":"V1","receiverPublicKey":"`+receiver+`","type":"SEND"`, 1)
	payment, err = ParseTransaction([]byte(compatible), NetworkLocal)
	if err != nil || Hex(payment.Hash[:]) != fixtureHash || payment.Block.PublicKey != "" {
		t.Fatalf("compatibility fields changed the normalized block: %v", err)
	}

	for _, alter := range []struct{ from, to string }{
		{`"version": 0`, `"version": null`},
		{`"version": 0`, `"version": 1`},
		{`"height": "2"`, `"height": 2`},
		{`"height": "2"`, `"height": "1"`},
		{`"height": "2"`, `"height": "18446744073709551616"`},
		{`"balance": "9500000000"`, `"balance": "18000000000000000001"`},
		{`"amount": "500000000"`, `"amount": "0"`},
		{`"timestamp": "1789732800000"`, `"timestamp": "-0"`},
		{`"timestamp": "1789732800000"`, `"timestamp": "9223372036854775808"`},
		{`"type": "SEND"`, `"publicKey":null,"type":"SEND"`},
		{`"type": "SEND"`, `"receiverAlgorithm":"","type":"SEND"`},
		{`"type": "SEND"`, `"publicKey":"` + receiver + `","type":"SEND"`},
		{`"type": "SEND"`, `"receiverPublicKey":"` + key + `","type":"SEND"`},
		{`"type": "SEND"`, `"receiverAlgorithm":"V2","type":"SEND"`},
		{`"type": "SEND"`, `"type":"OPEN"`},
		{payment.Block.ReceiverAddress, payment.Block.Address},
		{payment.Block.ReceiverAddress, "invalid"},
		{payment.Block.Address, "invalid"},
		{payment.Block.Previous, strings.Repeat("Z", 64)},
		{payment.Transaction.Signature, "00"},
		{payment.Transaction.Work, "00"},
	} {
		if _, err := ParseTransaction([]byte(strings.Replace(fixture, alter.from, alter.to, 1)), NetworkLocal); err == nil {
			t.Errorf("accepted %s", alter.to)
		}
	}
	for _, data := range []string{"[]", "null", `{"block":[]}`, `{"block":{"version":0},"signature":22}`} {
		if _, err := ParseTransaction([]byte(data), NetworkLocal); err == nil {
			t.Errorf("accepted %s", data)
		}
	}
	for _, integer := range []string{"", "-", "-00", "+1", "01", " 1", "1.0", "1e2", "184467440737095516160"} {
		if isDecimal(integer, true) {
			t.Errorf("accepted %q", integer)
		}
	}
}

func TestAddressCanonicalEncoding(t *testing.T) {
	key := make([]byte, 32)
	canonical, err := EncodeAddress(key)
	if err != nil {
		t.Fatal(err)
	}
	mutated := canonical[:len(canonical)-1] + string(canonical[len(canonical)-1]+1)
	unexpectedAlgorithm := "atto://b" + canonical[len(addressPrefix)+1:]
	for _, address := range []string{mutated, unexpectedAlgorithm, strings.ToUpper(canonical), canonical[:30] + "\n" + canonical[31:], canonical + "a"} {
		if _, err := DecodeAddress(address); err == nil {
			t.Errorf("accepted %q", address)
		}
	}
	if _, err := EncodeAddress(key[:31]); err == nil {
		t.Fatal("accepted truncated key")
	}
}

func TestWorkScheduleAndSearch(t *testing.T) {
	for _, tt := range []struct {
		network   string
		year      int
		threshold uint64
	}{
		{NetworkLive, 2024, 8_589_934_591},
		{NetworkBeta, 2025, 85_899_345_910},
		{NetworkDev, 2027, 429_496_729_550},
		{NetworkLocal, 2026, 429_496_729_550_000},
		{NetworkLive, 2029, 1_717_986_918},
		{NetworkLocal, 2125, 0},
	} {
		got, ok := WorkThreshold(tt.network, time.Date(tt.year, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli())
		if !ok || got != tt.threshold {
			t.Errorf("%s %d: %d %v", tt.network, tt.year, got, ok)
		}
	}
	if got, ok := WorkThreshold(NetworkLocal, math.MaxInt64); got != 0 || !ok {
		t.Fatalf("unexpected threshold above Date max: %d %v", got, ok)
	}

	var transaction Transaction
	if err := json.Unmarshal([]byte(fixture), &transaction); err != nil {
		t.Fatal(err)
	}
	req := WorkRequest{NetworkLocal, 1789732800000, transaction.Block.Previous}
	raw, err := GenerateWork(t.Context(), req)
	work, hexErr := ReadHex(raw, 8)
	if err != nil || hexErr != nil || !VerifyWork(req, work) {
		t.Fatalf("CPU search returned invalid work %q: %v", raw, err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := GenerateWork(cancelled, req); err == nil {
		t.Fatal("CPU search ignored cancellation")
	}
	req.Network = "unknown"
	if _, err := GenerateWork(t.Context(), req); err == nil {
		t.Fatal("CPU search accepted unknown network")
	}
	req.Network, req.Timestamp = NetworkLocal, initialInstantMS-1
	if VerifyWork(req, work) {
		t.Fatal("accepted work before the schedule")
	}
	req.Timestamp, req.Previous = initialInstantMS, "invalid"
	if _, err := GenerateWork(t.Context(), req); err == nil {
		t.Fatal("CPU search accepted invalid target")
	}
}

func TestDeadlineAndFutureBounds(t *testing.T) {
	for _, tt := range []struct {
		timestamp, now int64
		timeout        int
		expired        bool
	}{
		{50, 1050, 1, false}, {50, 1051, 1, true},
		{math.MaxInt64, math.MinInt64, 1, false},
		{math.MinInt64, math.MaxInt64, math.MaxInt, false},
		{math.MinInt64, math.MaxInt64, 1, true},
	} {
		if got := DeadlineExceeded(tt.timestamp, tt.now, tt.timeout); got != tt.expired {
			t.Errorf("deadline %+v: %v", tt, got)
		}
	}
	if TimestampTooFarAhead(math.MinInt64, math.MaxInt64) || !TimestampTooFarAhead(math.MaxInt64, math.MinInt64) ||
		TimestampTooFarAhead(60_000, 0) || !TimestampTooFarAhead(60_001, 0) {
		t.Fatal("incorrect future skew")
	}
}
