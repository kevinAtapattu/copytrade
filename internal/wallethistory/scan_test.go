package wallethistory

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"copytrade/internal/curve"
	"copytrade/internal/history"
	"copytrade/internal/model"
	"copytrade/internal/solana"
)

const (
	mint   = "So11111111111111111111111111111111111111112"
	wallet = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
)

var now = time.Now().UTC().Truncate(time.Second)

// fakeRPC is a local JSON-RPC server. Signatures starting "buy" or "hop" hold a
// pump.fun buy of 100 tokens; a hop leaves the balance unchanged; "gone" is missing.
type fakeRPC struct {
	sigs []solana.SigInfo
	hits map[string]int
}

func (f *fakeRPC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string `json:"method"`
		Params []any  `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.hits[req.Method]++
	var res any
	switch req.Method {
	case "getSignaturesForAddress":
		start := 0
		if b, ok := req.Params[1].(map[string]any)["before"]; ok {
			for i, s := range f.sigs {
				if s.Signature == b {
					start = i + 1
				}
			}
		}
		res = f.sigs[start:min(start+pageSize, len(f.sigs))]
	case "getTransaction":
		sig := req.Params[0].(string)
		f.hits[sig]++
		if strings.HasPrefix(sig, "gone") {
			break
		}
		meta := map[string]any{"err": nil, "preBalances": []int{0}, "postBalances": []int{0}}
		keys := []any{wallet}
		if req.Params[1].(map[string]any)["encoding"] == "jsonParsed" {
			keys = []any{map[string]any{"pubkey": wallet}}
			if !strings.HasPrefix(sig, "hop") {
				meta["postTokenBalances"] = []any{map[string]any{"accountIndex": 0, "mint": mint, "owner": wallet,
					"uiTokenAmount": map[string]any{"uiAmountString": "150"}}}
				meta["preTokenBalances"] = []any{map[string]any{"accountIndex": 0, "mint": mint, "owner": wallet,
					"uiTokenAmount": map[string]any{"uiAmountString": "50"}}}
			}
		}
		if strings.HasPrefix(sig, "buy") || strings.HasPrefix(sig, "hop") {
			ev := history.EncodeEvent(history.Event{Mint: mint, User: wallet, IsBuy: true, SolAmount: 1.5, TokenAmount: 100, VSol: 40, VTokens: 8e8, Timestamp: 1})
			meta["logMessages"] = []string{"Program " + curve.PumpProgram + " invoke [1]",
				"Program data: " + base64.StdEncoding.EncodeToString(ev), "Program " + curve.PumpProgram + " success"}
		}
		res = map[string]any{"blockTime": 1, "meta": meta, "transaction": map[string]any{"message": map[string]any{"accountKeys": keys}}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"result": res})
}

func sig(name string, age time.Duration) solana.SigInfo {
	return solana.SigInfo{Signature: name, BlockTime: now.Add(-age).Unix()}
}

func setup(t *testing.T, limit int, sigs ...solana.SigInfo) (*fakeRPC, *Budget, *Scanner, *[]model.Trade) {
	t.Helper()
	f := &fakeRPC{sigs: sigs, hits: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	b := &Budget{Base: http.DefaultTransport, Limit: limit}
	rpc := solana.NewRPC(srv.URL + "/?api-key=SECRET")
	rpc.Client.Transport = b
	var saved []model.Trade
	return f, b, &Scanner{Chain: rpc, MaxPages: 2, Save: func(_ string, ts []model.Trade) error {
		saved = append(saved, ts...)
		return nil
	}}, &saved
}

func scan(t *testing.T, s *Scanner, known map[string]bool) Coverage {
	t.Helper()
	cov, err := s.Scan(context.Background(), wallet, now.Add(-30*24*time.Hour), known)
	if err != nil {
		t.Fatal(err)
	}
	return cov
}

func TestScanWindow(t *testing.T) {
	failed := sig("buyFailed", 3*time.Hour)
	failed.Err = map[string]any{"InstructionError": 0}
	noTime := solana.SigInfo{Signature: "transferNoTime"} // must not read as older than the window
	f, _, s, saved := setup(t, 100, noTime, sig("buyKnown", time.Hour), sig("hop", 2*time.Hour), failed,
		sig("buy", 4*time.Hour), sig("buyOld", 31*24*time.Hour))
	cov := scan(t, s, map[string]bool{"buyKnown": true})
	if !cov.Complete || cov.StopReason != "" || cov.Signatures != 5 || cov.Trades != 1 || !cov.CoveredFrom.Equal(cov.RequestedFrom) {
		t.Fatalf("coverage %+v", cov)
	}
	if len(*saved) != 1 {
		t.Fatalf("saved %+v", *saved)
	}
	got := (*saved)[0]
	if got.Signature != "buy" || got.Trader != wallet || got.Side != model.SideBuy || got.SolAmount != 1.5 ||
		got.NewTokenBalance != 150 || !got.ReceivedAt.Equal(now.Add(-4*time.Hour)) {
		t.Fatalf("trade %+v", got)
	}
	if f.hits["buyKnown"]+f.hits["buyFailed"]+f.hits["buyOld"] != 0 {
		t.Fatalf("fetched txs it should skip: %v", f.hits)
	}
}

func TestScanCallCap(t *testing.T) {
	// 1 page + 2 calls for the first buy; the second buy's balance read is over the cap.
	f, b, s, saved := setup(t, 4, sig("buy1", time.Hour), sig("buy2", 2*time.Hour), sig("buy3", 3*time.Hour))
	cov := scan(t, s, nil)
	if cov.Complete || cov.StopReason != "call cap" || len(*saved) != 1 || !cov.CoveredFrom.Equal(now.Add(-time.Hour)) {
		t.Fatalf("coverage %+v, saved %d", cov, len(*saved))
	}
	if n := f.hits["getTransaction"] + f.hits["getSignaturesForAddress"]; n != 4 || b.Used != 4 {
		t.Fatalf("sent %d requests, counted %d", n, b.Used)
	}
}

// Txs without trades are remembered too, so a capped scan gets further each run.
func TestScanCallCapResumes(t *testing.T) {
	_, b, s, _ := setup(t, 0, sig("send1", time.Hour), sig("send2", 2*time.Hour), sig("gone", 3*time.Hour), sig("buy", 4*time.Hour))
	known, trades := map[string]bool{}, 0
	s.Save = func(sig string, ts []model.Trade) error {
		known[sig] = true
		trades += len(ts)
		return nil
	}
	for range 2 {
		b.Limit = b.Used + 4
		scan(t, s, known)
	}
	if trades != 1 || len(known) != 3 || known["gone"] {
		t.Fatalf("trades %d, known %v", trades, known)
	}
}

func TestScanPageCap(t *testing.T) {
	var sigs []solana.SigInfo
	for i := range 2*pageSize + 1 {
		si := sig(fmt.Sprintf("spam%d", i), time.Duration(i)*time.Second)
		si.Err = "failed"
		sigs = append(sigs, si)
	}
	f, _, s, _ := setup(t, 100, sigs...)
	cov := scan(t, s, nil)
	if cov.Complete || cov.StopReason != "page cap" || cov.Signatures != 2*pageSize || f.hits["getSignaturesForAddress"] != 2 {
		t.Fatalf("coverage %+v, hits %v", cov, f.hits)
	}
}

func TestScanErrors(t *testing.T) {
	_, _, s, saved := setup(t, 100, sig("gone", time.Hour), sig("buy", 2*time.Hour))
	if cov := scan(t, s, nil); cov.Complete || cov.StopReason != "" || cov.TxErrors != 1 || len(*saved) != 1 {
		t.Fatalf("one unreadable tx: %+v", cov)
	}

	var gone []solana.SigInfo
	for i := range 2 * maxErrorRun {
		gone = append(gone, sig(fmt.Sprintf("gone%d", i), time.Hour))
	}
	_, _, s, _ = setup(t, 100, gone...)
	if cov := scan(t, s, nil); cov.TxErrors != maxErrorRun || !strings.HasPrefix(cov.StopReason, "rpc error") {
		t.Fatalf("provider down: %+v", cov)
	}

	// Transport errors carry the URL, and with it the API key.
	_, b, s, _ := setup(t, 100)
	b.Base = broken{}
	if cov := scan(t, s, nil); cov.CoveredFrom != nil || cov.Complete || cov.StopReason != "rpc error: getSignaturesForAddress: no route" {
		t.Fatalf("no connection: %+v", cov)
	}
}

type broken struct{}

func (broken) RoundTrip(*http.Request) (*http.Response, error) { return nil, errors.New("no route") }
