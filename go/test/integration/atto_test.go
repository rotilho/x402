//go:build integration

package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	x402 "github.com/x402-foundation/x402/go/v2"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	"github.com/x402-foundation/x402/go/v2/http/nethttp"
	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
	attoclient "github.com/x402-foundation/x402/go/v2/mechanisms/atto/exact/client"
	attofacilitator "github.com/x402-foundation/x402/go/v2/mechanisms/atto/exact/facilitator"
	attoserver "github.com/x402-foundation/x402/go/v2/mechanisms/atto/exact/server"
	attosigner "github.com/x402-foundation/x402/go/v2/signers/atto"
)

func TestAttoMockNode(t *testing.T) {
	const previous = "A0A1A2A3A4A5A6A7A8A9AAABACADAEAFB0B1B2B3B4B5B6B7B8B9BABBBCBDBEBF"
	seed := make([]byte, 32)
	payee, _ := atto.EncodeAddress(make([]byte, 32))

	var nodeMu sync.Mutex
	var publicKey, confirmation, hash string
	submissions := 0
	nodeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nodeMu.Lock()
		defer nodeMu.Unlock()
		switch {
		case r.URL.Path == "/accounts/"+publicKey && r.Method == http.MethodGet:
			fmt.Fprintf(w, `{"network":"LOCAL","algorithm":"V1","publicKey":%q,"version":0,"height":9007199254740992,"balance":17999999999999999999,"lastTransactionHash":%q,"lastTransactionTimestamp":1704067199999}`, publicKey, previous)
		case r.Method == http.MethodPost && r.URL.String() == "/transactions/stream?deduplicate=true":
			var tx map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&tx); err != nil {
				http.Error(w, "bad transaction", http.StatusBadRequest)
				return
			}
			var block map[string]json.RawMessage
			if err := json.Unmarshal(tx["block"], &block); err != nil {
				http.Error(w, "bad block", http.StatusBadRequest)
				return
			}
			if string(block["height"]) != "9007199254740993" ||
				string(block["balance"]) != "17999999999998999999" || string(block["amount"]) != "1000000" ||
				string(block["publicKey"]) != fmt.Sprintf("%q", publicKey) || string(block["receiverAlgorithm"]) != `"V1"` {
				t.Errorf("lossy or incomplete native block: %s", tx["block"])
			}
			native, _ := json.Marshal(tx)
			for _, field := range []string{"height", "balance", "timestamp", "amount"} {
				block[field], _ = json.Marshal(string(block[field]))
			}
			tx["block"], _ = json.Marshal(block)
			raw, _ := json.Marshal(tx)
			payment, err := atto.ParseTransaction(raw, atto.NetworkLocal)
			if err != nil || !payment.VerifySignature() ||
				!atto.VerifyWork(atto.WorkRequest{Network: atto.NetworkLocal, Timestamp: payment.Timestamp, Previous: previous}, payment.Work) {
				t.Errorf("submitted invalid payment: %v", err)
				http.Error(w, "invalid payment", http.StatusBadRequest)
				return
			}
			hash, confirmation = atto.Hex(payment.Hash[:]), string(native)
			submissions++
			w.Header().Set("Content-Type", "application/x-ndjson")
			fmt.Fprintln(w, confirmation)
		case r.Method == http.MethodGet && r.URL.Path == "/transactions/"+hash && confirmation != "":
			fmt.Fprintln(w, confirmation)
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeServer.Close()

	node, err := atto.NewNodeClient(atto.NodeOptions{URL: nodeServer.URL})
	if err != nil {
		t.Fatal(err)
	}
	signer, err := attosigner.NewClientSigner(seed, attosigner.ClientSignerOptions{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := atto.DecodeAddress(signer.Address())
	nodeMu.Lock()
	publicKey = atto.Hex(key)
	nodeMu.Unlock()

	settlement := runAttoHTTPPayment(t, atto.NetworkLocal, payee, node, signer)
	nodeMu.Lock()
	defer nodeMu.Unlock()
	if settlement.Transaction != hash || submissions != 1 {
		t.Fatalf("settled %s, expected %s after one broadcast, saw %d", settlement.Transaction, hash, submissions)
	}
}

func TestAttoLiveNode(t *testing.T) {
	nodeURL := os.Getenv("ATTO_TEST_NODE_URL")
	workerURL := os.Getenv("ATTO_TEST_WORKER_URL")
	privateKey := os.Getenv("ATTO_TEST_PRIVATE_KEY")
	payee := os.Getenv("ATTO_TEST_PAY_TO")
	if nodeURL == "" || workerURL == "" || privateKey == "" || payee == "" {
		t.Skip("set ATTO_TEST_NODE_URL, ATTO_TEST_WORKER_URL, ATTO_TEST_PRIVATE_KEY, and ATTO_TEST_PAY_TO")
	}
	network := os.Getenv("ATTO_TEST_NETWORK")
	if network == "" {
		network = atto.NetworkBeta
	}
	if atto.NativeNetwork(network) == "" || network == atto.NetworkLive {
		t.Fatal("ATTO_TEST_NETWORK must select an Atto test network")
	}
	seed, err := atto.ReadHex(privateKey, 32)
	if err != nil {
		t.Fatal(err)
	}
	node, err := atto.NewNodeClient(atto.NodeOptions{URLs: map[string]string{network: nodeURL}})
	if err != nil {
		t.Fatal(err)
	}
	signer, err := attosigner.NewClientSigner(seed, attosigner.ClientSignerOptions{Node: node, WorkerURL: workerURL})
	if err != nil {
		t.Fatal(err)
	}
	settlement := runAttoHTTPPayment(t, network, payee, node, signer)
	if confirmed, err := node.GetTransaction(t.Context(), network, settlement.Transaction); err != nil || confirmed == nil {
		t.Fatalf("read settled SEND: %v", err)
	}
}

func runAttoHTTPPayment(t *testing.T, network, payee string, node atto.AttoNodeClient, signer atto.ClientAttoSigner) *x402.SettleResponse {
	t.Helper()
	ctx := t.Context()
	store, err := atto.NewInMemoryAttoSettlementStore(4)
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := attofacilitator.NewExactAttoScheme(attofacilitator.Options{Node: node, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	facilitator := x402.Newx402Facilitator().Register([]x402.Network{x402.Network(network)}, scheme)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /supported", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(facilitator.GetSupported())
	})

	var settled *attofacilitator.Request
	var settledMu sync.Mutex
	for _, path := range []string{"/verify", "/settle"} {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			var request *attofacilitator.Request
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				request = nil
			}
			encoder := json.NewEncoder(w)
			w.Header().Set("Content-Type", "application/json")
			if path == "/verify" {
				result, _ := scheme.VerifyRequest(r.Context(), request, nil)
				_ = encoder.Encode(result)
				return
			}
			result, _ := scheme.SettleRequest(r.Context(), request, nil)
			if result.Success {
				settledMu.Lock()
				settled = request
				settledMu.Unlock()
			}
			_ = encoder.Encode(result)
		})
	}
	relay := httptest.NewServer(mux)
	defer relay.Close()

	facilitatorClient := x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: relay.URL})
	middleware := nethttp.X402Payment(nethttp.Config{
		Routes: x402http.RoutesConfig{"GET /resource": {
			Accepts: x402http.PaymentOptions{{
				Network: x402.Network(network), Scheme: atto.SchemeExact, PayTo: payee,
				Price: x402.AssetAmount{Asset: atto.Asset, Amount: "1000000"},
			}},
		}},
		Facilitator: facilitatorClient,
		Schemes:     []nethttp.SchemeConfig{{Network: x402.Network(network), Server: attoserver.NewExactAttoScheme()}},
	})
	server := httptest.NewServer(middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "paid")
	})))
	defer server.Close()

	client := x402.Newx402Client().SetSpendControls(x402.SpendControls{AllowedAssets: []x402.SpendControlAsset{{
		Network: x402.Network(network), Asset: atto.Asset, MaxAmountPerPayment: "1000000",
	}}}).Register(atto.CAIPFamily, attoclient.NewExactAttoScheme(signer))
	httpClient := x402http.Newx402HTTPClient(client)
	wrapper := x402http.WrapHTTPClientWithPayment(server.Client(), httpClient)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/resource", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := wrapper.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "paid" {
		t.Fatalf("paid HTTP response %d: %s (%v)", resp.StatusCode, body, err)
	}
	settlement, err := httpClient.GetPaymentSettleResponse(map[string]string{"PAYMENT-RESPONSE": resp.Header.Get("PAYMENT-RESPONSE")})
	if err != nil || !settlement.Success || settlement.Payer != signer.Address() || string(settlement.Network) != network {
		t.Fatalf("wire settlement %+v: %v", settlement, err)
	}
	settledMu.Lock()
	request := settled
	settledMu.Unlock()
	if request == nil {
		t.Fatal("missing successful settlement request")
	}
	duplicate, err := facilitatorClient.Settle(ctx, request.PaymentPayload, request.PaymentRequirements)
	if err != nil || duplicate.Success || duplicate.ErrorReason != "duplicate_settlement" {
		t.Fatalf("settlement replay %+v: %v", duplicate, err)
	}
	for _, tt := range []struct{ field, old, updated, reason string }{
		{"version", `"x402Version":2`, `"x402Version":1`, "invalid_x402_version"},
		{"scheme", `"scheme":"exact"`, `"scheme":"unknown"`, "invalid_scheme"},
		{"network", `"network":"` + network + `"`, `"network":"atto:unknown"`, "invalid_network"},
	} {
		raw, _ := json.Marshal(request)
		// Outer version comes first. The last scheme and network belong to the selected requirements.
		i := strings.LastIndex(string(raw), tt.old)
		if tt.field == "version" {
			i = strings.Index(string(raw), tt.old)
		}
		if i < 0 {
			t.Fatalf("missing %s in request", tt.field)
		}
		altered := string(raw[:i]) + tt.updated + string(raw[i+len(tt.old):])
		for _, path := range []string{"/verify", "/settle"} {
			call, err := http.NewRequestWithContext(ctx, http.MethodPost, relay.URL+path, bytes.NewBufferString(altered))
			if err != nil {
				t.Fatal(err)
			}
			reply, err := relay.Client().Do(call)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(reply.Body)
			_ = reply.Body.Close()
			if err != nil || reply.StatusCode != http.StatusOK || !strings.Contains(string(body), tt.reason) {
				t.Fatalf("%s %s returned %d %s: %v", path, tt.field, reply.StatusCode, body, err)
			}
		}
	}
	return settlement
}
