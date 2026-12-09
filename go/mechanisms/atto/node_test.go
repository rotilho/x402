package atto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNodeWireProfile(t *testing.T) {
	payment, err := ParseTransaction([]byte(fixture), NetworkLocal)
	if err != nil {
		t.Fatal(err)
	}
	key := Hex(payment.PublicKey)
	payee := Hex(payment.ReceiverPublicKey)
	posted := make(chan map[string]json.RawMessage, 1)
	var confirmed []byte
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/node/accounts/"+key:
			fmt.Fprintf(w, `{"network":"LOCAL","algorithm":"V1","publicKey":%q,"version":65535,"height":18446744073709551615,"balance":18000000000000000000,"lastTransactionHash":%q,"lastTransactionTimestamp":-9223372036854775808}`, strings.ToLower(key), strings.ToLower(fixtureHash))
		case r.Method == "POST" && r.URL.String() == "/node/transactions/stream?deduplicate=true":
			if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/x-ndjson" {
				t.Error("invalid node request headers")
			}
			var tx map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&tx); err != nil {
				t.Error(err)
				http.Error(w, "", http.StatusBadRequest)
				return
			}
			var block map[string]json.RawMessage
			_ = json.Unmarshal(tx["block"], &block)
			posted <- block
			delete(block, "address")
			delete(block, "receiverAddress")
			tx["block"], _ = json.Marshal(block)
			confirmed, _ = json.Marshal(tx)
			fmt.Fprintln(w, string(confirmed))
		case r.Method == "GET" && r.URL.Path == "/node/transactions/"+fixtureHash:
			_, _ = w.Write(confirmed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := NewNodeClient(NodeOptions{URLs: map[string]string{NetworkLocal: server.URL + "/node/"}})
	if err != nil {
		t.Fatal(err)
	}
	account, err := client.GetAccount(t.Context(), NetworkLocal, strings.ToLower(key))
	if err != nil || account.Height != ^uint64(0) || account.Balance != MaxAmount ||
		account.Version != 65535 || account.LastTransactionTimestamp != -9223372036854775808 ||
		account.LastTransactionHash != fixtureHash {
		t.Fatalf("unexpected account %+v: %v", account, err)
	}
	tx := payment.Transaction
	tx.Block.Height, tx.Block.Balance, tx.Block.Amount = "18446744073709551615", "18000000000000000000", "17999999999999999999"
	tx.Block.Timestamp = "-9223372036854775808"
	confirmation, err := client.SubmitTransaction(t.Context(), NetworkLocal, tx)
	if err != nil || *confirmation != tx {
		t.Fatalf("unexpected confirmation %+v: %v", confirmation, err)
	}
	block := <-posted
	for name, expected := range map[string]string{
		"height": tx.Block.Height, "balance": tx.Block.Balance, "timestamp": tx.Block.Timestamp, "amount": tx.Block.Amount,
		"publicKey": fmt.Sprintf("%q", key), "receiverPublicKey": fmt.Sprintf("%q", payee), "receiverAlgorithm": `"V1"`,
	} {
		if got := string(block[name]); got != expected {
			t.Errorf("bad %s token: got %s want %s", name, got, expected)
		}
	}
	observed, err := client.GetTransaction(t.Context(), NetworkLocal, strings.ToLower(fixtureHash))
	if err != nil || *observed != tx {
		t.Fatalf("unexpected observed transaction %+v: %v", observed, err)
	}
	if absent, err := client.GetAccount(t.Context(), NetworkLocal, strings.Repeat("0", 64)); absent != nil || err != nil {
		t.Fatalf("unexpected absent account %+v: %v", absent, err)
	}
	if absent, err := client.GetTransaction(t.Context(), NetworkLocal, strings.Repeat("0", 64)); absent != nil || err != nil {
		t.Fatalf("unexpected absent transaction %+v: %v", absent, err)
	}
	if _, err := client.GetAccount(t.Context(), NetworkBeta, key); err == nil {
		t.Fatal("accepted unconfigured network")
	}
	if _, err := client.GetAccount(t.Context(), "unknown", key); err == nil {
		t.Fatal("accepted unsupported network")
	}
	if _, err := client.GetAccount(t.Context(), NetworkLocal, "bad key"); err == nil {
		t.Fatal("accepted invalid account key")
	}
	if _, err := client.GetTransaction(t.Context(), NetworkLocal, "bad hash"); err == nil {
		t.Fatal("accepted invalid tx hash")
	}
	tx.Block.Previous = "bad hash"
	if _, err := client.SubmitTransaction(t.Context(), NetworkLocal, tx); err == nil {
		t.Fatal("submitted invalid transaction")
	}
}

func TestNodeRejectsMalformedCanonicalResponses(t *testing.T) {
	payment, err := ParseTransaction([]byte(fixture), NetworkLocal)
	if err != nil {
		t.Fatal(err)
	}
	key := Hex(payment.PublicKey)
	account := fmt.Sprintf(`{"network":"LOCAL","algorithm":"V1","publicKey":%q,"version":0,"height":2,"balance":100,"lastTransactionHash":%q,"lastTransactionTimestamp":0}`, key, fixtureHash)
	native := strings.NewReplacer(`"2"`, "2", `"9500000000"`, "9500000000", `"1789732800000"`, "1789732800000", `"500000000"`, "500000000").Replace(fixture)
	for _, tt := range []struct {
		name, body  string
		transaction bool
	}{
		{"account network", strings.Replace(account, "LOCAL", "LIVE", 1), false},
		{"account key", strings.Replace(account, key, fixtureHash, 1), false},
		{"account algorithm", strings.Replace(account, "V1", "V2", 1), false},
		{"account version", strings.Replace(account, `version":0`, `version":65536`, 1), false},
		{"quoted height", strings.Replace(account, `height":2`, `height":"2"`, 1), false},
		{"balance overflow", strings.Replace(account, "100", "18000000000000000001", 1), false},
		{"negative zero", strings.Replace(account, `Timestamp":0`, `Timestamp":-0`, 1), false},
		{"long timestamp", strings.Replace(account, `Timestamp":0`, `Timestamp":-123456789012345678901`, 1), false},
		{"bad frontier", strings.Replace(account, fixtureHash, "bad", 1), false},
		{"malformed", `{}` + `{}`, false},
		{"quoted native transaction fields", fixture, true},
		{"null sender", strings.Replace(native, `"address": "`+payment.Block.Address+`"`, `"address": null`, 1), true},
		{"bad derived sender", strings.Replace(native, `"address": "`+payment.Block.Address+`"`, `"publicKey":"BAD"`, 1), true},
		{"bad derived recipient", strings.Replace(native, `"receiverAddress": "`+payment.Block.ReceiverAddress+`"`, `"receiverAlgorithm":"V1","receiverPublicKey":"BAD"`, 1), true},
		{"mismatched recipient", strings.Replace(native, `"type": "SEND"`, `"receiverPublicKey":"`+key+`","type":"SEND"`, 1), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tt.body) }))
			defer server.Close()
			node, err := NewNodeClient(NodeOptions{URL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			if tt.transaction {
				_, err = node.GetTransaction(t.Context(), NetworkLocal, fixtureHash)
			} else {
				_, err = node.GetAccount(t.Context(), NetworkLocal, key)
			}
			if err == nil {
				t.Fatal("accepted faulty node response")
			}
		})
	}
}

func TestNodeTransport(t *testing.T) {
	for _, options := range []NodeOptions{
		{}, {URL: "ftp://host"}, {URL: "http://a?b"}, {URL: "http://a", URLs: map[string]string{NetworkBeta: "http://b"}},
		{URLs: map[string]string{"unknown": "http://a"}}, {URLs: map[string]string{NetworkBeta: ""}}, {URL: "http://a", Timeout: -1},
	} {
		if _, err := NewNodeClient(options); err == nil {
			t.Errorf("accepted configuration %+v", options)
		}
	}
	payment, err := ParseTransaction([]byte(fixture), NetworkLocal)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name    string
		handler http.HandlerFunc
		reason  string
	}{
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				t.Error("followed a redirect")
				return
			}
			http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
		}, "307"},
		{"http failure", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, "502"},
		{"oversized", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, strings.Repeat(" ", (1<<20)+1)) }, "exceeds"},
		{"malformed", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "{") }, "unexpected end"},
		{"unconfirmed", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, " \n") }, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()
			node, _ := NewNodeClient(NodeOptions{URL: server.URL})
			got, err := node.SubmitTransaction(t.Context(), NetworkLocal, payment.Transaction)
			if got != nil || (tt.reason == "" && err != nil) || (tt.reason != "" && (err == nil || !strings.Contains(err.Error(), tt.reason))) {
				t.Fatalf("unexpected response %+v: %v", got, err)
			}
			if tt.name == "redirect" {
				var status *NodeHTTPError
				if !errors.As(err, &status) || status.Status != http.StatusTemporaryRedirect {
					t.Fatalf("wrong redirect error %v", err)
				}
			}
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(40 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	node, _ := NewNodeClient(NodeOptions{URL: server.URL, Timeout: 5 * time.Millisecond})
	if _, err := node.GetAccount(t.Context(), NetworkLocal, Hex(payment.PublicKey)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wrong timeout error %v", err)
	}
}
