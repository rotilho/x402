package atto

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/x402-foundation/x402/go/v2/mechanisms/atto"
)

type reader struct{}

func (reader) GetAccount(context.Context, string, string) (*atto.Account, error) {
	return &atto.Account{Height: 4}, nil
}

const target = "A0A1A2A3A4A5A6A7A8A9AAABACADAEAFB0B1B2B3B4B5B6B7B8B9BABBBCBDBEBF"

func TestLocalSigner(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := NewClientSigner(seed[:31], ClientSignerOptions{Node: reader{}}); err == nil {
		t.Fatal("accepted truncated seed")
	}
	if _, err := NewClientSigner(seed, ClientSignerOptions{}); err == nil {
		t.Fatal("accepted missing account reader")
	}
	s, err := NewClientSigner(seed, ClientSignerOptions{Node: reader{}})
	if err != nil {
		t.Fatal(err)
	}
	key, err := atto.DecodeAddress(s.Address())
	if err != nil {
		t.Fatal(err)
	}
	var hash [32]byte
	hash[31] = 42
	signature, err := s.SignBlockHash(t.Context(), hash)
	raw, hexErr := atto.ReadHex(signature, 64)
	if err != nil || hexErr != nil || !ed25519.Verify(key, hash[:], raw) {
		t.Fatalf("invalid signature %q: %v", signature, err)
	}
	if account, err := s.GetAccount(t.Context(), atto.NetworkLocal, atto.Hex(key)); err != nil || account.Height != 4 {
		t.Fatalf("invalid account %+v: %v", account, err)
	}
	req := atto.WorkRequest{Network: atto.NetworkLocal, Timestamp: 1789732800000, Previous: target}
	work, err := s.GenerateWork(t.Context(), req)
	raw, hexErr = atto.ReadHex(work, 8)
	if err != nil || hexErr != nil || !atto.VerifyWork(req, raw) {
		t.Fatalf("invalid CPU work %q: %v", work, err)
	}
}

func TestWorkerRequestAndCustomPrecedence(t *testing.T) {
	req := atto.WorkRequest{Network: atto.NetworkLocal, Timestamp: 9_223_372_036_854_775_807, Previous: strings.ToLower(target)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.URL.Path != "/worker/works" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("invalid worker request %s %s: %v", r.Method, r.URL, err)
		}
		want := fmt.Sprintf(`{"network":"LOCAL","timestamp":9223372036854775807,"target":%q}`, target)
		if string(body) != want {
			t.Errorf("got %s, want %s", body, want)
		}
		fmt.Fprint(w, `{"work":"ABCF000000000000"}`)
	}))
	defer server.Close()
	signer, err := NewClientSigner(make([]byte, 32), ClientSignerOptions{Node: reader{}, WorkerURL: server.URL + "/worker/"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := signer.GenerateWork(t.Context(), req); err != nil || got != "ABCF000000000000" {
		t.Fatalf("unexpected worker result %q: %v", got, err)
	}
	for _, bad := range []atto.WorkRequest{{Network: "bad"}, {Network: atto.NetworkLocal, Previous: "bad"}} {
		if _, err := signer.GenerateWork(t.Context(), bad); err == nil {
			t.Fatal("worker accepted malformed input")
		}
	}
	signer, err = NewClientSigner(make([]byte, 32), ClientSignerOptions{
		Node: reader{}, WorkerURL: "bad URL", GenerateWork: func(_ context.Context, got atto.WorkRequest) (string, error) {
			if got != req {
				t.Errorf("work request changed: %+v", got)
			}
			return "custom work", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := signer.GenerateWork(t.Context(), req); err != nil || got != "custom work" {
		t.Fatalf("custom generator got %q: %v", got, err)
	}
}

func TestWorkerFailures(t *testing.T) {
	if _, err := NewClientSigner(make([]byte, 32), ClientSignerOptions{Node: reader{}, WorkerURL: "bad URL"}); err == nil {
		t.Fatal("accepted invalid worker URL")
	}
	for _, tt := range []struct {
		name, body string
		status     int
	}{
		{"http status", "", http.StatusBadGateway},
		{"redirect", "", http.StatusTemporaryRedirect},
		{"oversized", strings.Repeat(" ", 4097), http.StatusOK},
		{"malformed", "{", http.StatusOK},
		{"missing work", "{}", http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					t.Error("followed worker redirect")
				}
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			signer, err := NewClientSigner(make([]byte, 32), ClientSignerOptions{Node: reader{}, WorkerURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := signer.GenerateWork(t.Context(), atto.WorkRequest{Network: atto.NetworkLocal, Timestamp: 1789732800000, Previous: target}); err == nil {
				t.Fatal("expected worker error")
			}
		})
	}
}
