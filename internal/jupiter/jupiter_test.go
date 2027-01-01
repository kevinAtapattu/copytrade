package jupiter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"copytrade/internal/solana"
)

// A busy quote is asked for again; a refusal or a swap is not.
func TestQuoteAndSwap(t *testing.T) {
	quotes, swaps := 0, 0
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/swap":
			swaps++
			if swaps == 1 {
				w.WriteHeader(503)
				return
			}
			json.NewDecoder(r.Body).Decode(&body)
			w.Write([]byte(`{"swapTransaction":"AQID"}`))
		case r.URL.Query().Get("outputMint") == "BAD":
			quotes++
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"The token BAD is not tradable","errorCode":"TOKEN_NOT_TRADABLE"}`))
		case r.URL.Query().Get("outputMint") == "EMPTY":
			w.Write([]byte(`{"outAmount":"0"}`))
		default:
			if quotes++; quotes == 1 {
				w.WriteHeader(429)
				return
			}
			w.Write([]byte(`{"inAmount":"140000000","outAmount":"1569943113128","routePlan":[]}`))
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	j := NewJupiter(srv.URL + "/")
	j.Gap = time.Millisecond
	q, err := j.Quote(ctx, solana.WSOL, "GOOD", 140000000)
	if err != nil || q.OutAmount != 1569943113128 || quotes != 2 {
		t.Fatalf("got %+v err %v calls %d", q, err, quotes)
	}
	if _, err := j.Quote(ctx, solana.WSOL, "BAD", 1); err == nil || !strings.Contains(err.Error(), "TOKEN_NOT_TRADABLE") || quotes != 3 {
		t.Fatalf("want TOKEN_NOT_TRADABLE once, got %v calls %d", err, quotes)
	}
	if _, err := j.Quote(ctx, solana.WSOL, "EMPTY", 1); err == nil {
		t.Fatal("a quote of nothing must fail")
	}
	if _, err := j.Swap(ctx, q, "ME", 500000); err == nil || swaps != 1 {
		t.Fatalf("busy swap: %v, calls %d", err, swaps)
	}
	tx, err := j.Swap(ctx, q, "ME", 500000)
	sent, _ := body["quoteResponse"].(map[string]any)
	if err != nil || string(tx) != "\x01\x02\x03" || body["userPublicKey"] != "ME" || sent["inAmount"] != "140000000" {
		t.Fatalf("tx %v err %v body %v", tx, err, body)
	}
}
