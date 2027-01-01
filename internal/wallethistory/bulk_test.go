package wallethistory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mr-tron/base58"

	"copytrade/internal/curve"
	"copytrade/internal/history"
	"copytrade/internal/model"
	"copytrade/internal/pumpswap"
	"copytrade/internal/solana"
)

const ammMint = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWN"

// fakeHelius serves getTransactionsForAddress, perPage txs at most, and pool accounts.
// "buy" txs hold a curve buy, "amm" txs a PumpSwap buy on pool, "bad" ones a buy that
// can't be resolved; the rest move nothing and are hidden by the transfer filter.
type fakeHelius struct {
	sigs    []solana.SigInfo
	perPage int
	pool    string
	hits    map[string]int
	served  map[string]int
	limits  []int
}

func (f *fakeHelius) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string
		Params []json.RawMessage
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.hits[req.Method]++
	var res any
	switch req.Method {
	case "getMultipleAccounts":
		d := make([]byte, 253)
		for off, k := range map[int]string{43: ammMint, 75: pumpswap.WSOL} {
			b, _ := base58.Decode(k)
			copy(d[off:], b)
		}
		var addrs []string
		_ = json.Unmarshal(req.Params[0], &addrs)
		vals := make([]any, len(addrs))
		for i, a := range addrs {
			if a == f.pool {
				vals[i] = map[string]any{"data": []string{base64.StdEncoding.EncodeToString(d), "base64"}}
			}
		}
		res = map[string]any{"value": vals}
	case "getTransactionsForAddress":
		var o struct {
			Limit                      int
			SortOrder, PaginationToken string
			Filters                    struct {
				BlockTime     struct{ Gte, Lte int64 }
				TokenTransfer *struct{}
			}
		}
		_ = json.Unmarshal(req.Params[1], &o)
		f.limits = append(f.limits, o.Limit)
		var match []solana.SigInfo
		for _, s := range f.sigs {
			if s.BlockTime >= o.Filters.BlockTime.Gte && s.BlockTime <= o.Filters.BlockTime.Lte &&
				(o.Filters.TokenTransfer == nil || !strings.HasPrefix(s.Signature, "spam")) {
				match = append(match, s)
			}
		}
		slices.SortStableFunc(match, func(a, b solana.SigInfo) int { return cmp.Compare(a.BlockTime, b.BlockTime) })
		if o.SortOrder == "desc" {
			slices.Reverse(match)
		}
		start, _ := strconv.Atoi(o.PaginationToken)
		end := min(start+min(o.Limit, f.perPage), len(match))
		data := []any{}
		for _, s := range match[start:end] {
			f.served[s.Signature]++
			data = append(data, f.tx(s))
		}
		page := map[string]any{"data": data, "paginationToken": nil}
		if end < len(match) {
			page["paginationToken"] = strconv.Itoa(end)
		}
		res = page
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"result": res})
}

func (f *fakeHelius) tx(s solana.SigInfo) any {
	prog, traded := curve.PumpProgram, mint
	var ev []byte
	switch {
	case strings.HasPrefix(s.Signature, "buy"):
		ev = history.EncodeEvent(history.Event{Mint: mint, User: wallet, IsBuy: true, SolAmount: 1.5, TokenAmount: 100, VSol: 40, VTokens: 8e8, Timestamp: 1})
	case strings.HasPrefix(s.Signature, "amm"):
		prog, traded, ev = pumpswap.Program, ammMint, ammBuy(f.pool)
	case strings.HasPrefix(s.Signature, "bad"):
		prog, ev = pumpswap.Program, ammBuy(mint) // no such pool account
	}
	meta := map[string]any{"err": nil, "preBalances": []int{0}, "postBalances": []int{0}}
	if ev != nil {
		meta["logMessages"] = []string{"Program " + prog + " invoke [1]",
			"Program data: " + base64.StdEncoding.EncodeToString(ev), "Program " + prog + " success"}
		meta["postTokenBalances"] = []any{map[string]any{"accountIndex": 0, "mint": traded, "owner": wallet,
			"uiTokenAmount": map[string]any{"uiAmountString": "100"}}}
	}
	return map[string]any{"blockTime": s.BlockTime, "meta": meta, "transaction": map[string]any{
		"signatures": []string{s.Signature}, "message": map[string]any{"accountKeys": []string{wallet}}}}
}

// ammBuy encodes a PumpSwap buy of 100 tokens for 2 SOL.
func ammBuy(pool string) []byte {
	disc := sha256.Sum256([]byte("event:BuyEvent"))
	b := make([]byte, 8+14*8+2*32)
	copy(b, disc[:8])
	for i, v := range map[int]uint64{1: 100e6, 5: 1e12, 6: 50e9, 7: 2e9, 13: 2e9} {
		binary.LittleEndian.PutUint64(b[8+i*8:], v)
	}
	p, _ := base58.Decode(pool)
	u, _ := base58.Decode(wallet)
	copy(b[8+112:], p)
	copy(b[8+144:], u)
	return b
}

type bulkRun struct {
	*Bulk
	f     *fakeHelius
	cur   Cursor
	known map[string]bool
	saved []model.Trade
}

func bulkSetup(t *testing.T, credits, perPage int, sigs ...solana.SigInfo) *bulkRun {
	t.Helper()
	pool, err := pumpswap.DerivePool(ammMint, "")
	if err != nil {
		t.Fatal(err)
	}
	r := &bulkRun{f: &fakeHelius{sigs: sigs, perPage: perPage, pool: pool, hits: map[string]int{}, served: map[string]int{}}, known: map[string]bool{}}
	srv := httptest.NewServer(r.f)
	t.Cleanup(srv.Close)
	budget := &Budget{Base: http.DefaultTransport, Limit: credits}
	rpc := solana.NewRPC(srv.URL + "/?api-key=SECRET")
	rpc.Client.Transport = budget
	r.Bulk = &Bulk{Scanner: &Scanner{Chain: rpc, MaxPages: 10}, RPC: rpc, Budget: budget,
		SaveCursor: func(c Cursor) error { r.cur = c; return nil }}
	r.Save = func(_ string, ts []model.Trade) error { r.saved = append(r.saved, ts...); return nil }
	return r
}

func (r *bulkRun) run(t *testing.T) Coverage {
	t.Helper()
	cov, err := r.Scan(context.Background(), wallet, now.Add(-30*24*time.Hour), r.known, r.cur)
	if err != nil {
		t.Fatal(err)
	}
	return cov
}

func TestBulkReadsEachTxOnce(t *testing.T) {
	r := bulkSetup(t, 1000, 2, sig("buy", time.Hour), sig("spam", 2*time.Hour), sig("amm1", 3*time.Hour), sig("amm2", 4*time.Hour), sig("buyOld", 31*24*time.Hour))
	cov := r.run(t)
	if !cov.Complete || cov.TransfersOnly || cov.Signatures != 4 || cov.Trades != 3 || cov.CoveredFrom == nil || !cov.CoveredFrom.Equal(cov.RequestedFrom) {
		t.Fatalf("coverage %+v", cov)
	}
	if len(r.saved) != 3 || r.saved[0].Signature != "buy" || r.saved[1].Mint != ammMint || r.saved[1].SolAmount != 2 ||
		r.saved[1].NewTokenBalance != 100 || !r.saved[1].ReceivedAt.Equal(now.Add(-3*time.Hour)) {
		t.Fatalf("saved %+v", r.saved)
	}
	// 2 pages at 10 credits, and the one pool both AMM buys used.
	if r.f.hits["getTransaction"] != 0 || r.f.hits["getTransactionsForAddress"] != 2 || r.f.hits["getMultipleAccounts"] != 1 || r.Budget.Spent() != 21 {
		t.Fatalf("hits %v, credits %d", r.f.hits, r.Budget.Spent())
	}
	if cov = r.run(t); !cov.Complete || cov.Trades != 0 || r.f.served["amm1"] != 1 {
		t.Fatalf("rerun read old txs again: %+v, %v", cov, r.f.served)
	}
}

// A wallet with new txs since a capped scan, and too little budget to reach the old
// range's end: the gap must stay outside the coverage until it has been read.
func TestBulkResumeLeavesNoGap(t *testing.T) {
	var sigs []solana.SigInfo
	for i := range 12 {
		sigs = append(sigs, sig(fmt.Sprintf("buy%d", i), time.Duration(i+1)*time.Hour))
	}
	r := bulkSetup(t, 11, 2, sigs...)
	// An earlier scan read buy6 and buy7.
	r.cur = Cursor{From: now.Add(-8 * time.Hour), To: now.Add(-6*time.Hour - 30*time.Minute)}
	r.known["buy6"], r.known["buy7"] = true, true
	check := func(cov Coverage) {
		t.Helper()
		for _, s := range sigs {
			at := time.Unix(s.BlockTime, 0)
			if cov.CoveredFrom != nil && at.After(*cov.CoveredFrom) && at.Before(cov.RunAt) && !r.known[s.Signature] {
				t.Fatalf("%s is inside %v..%v but was not read", s.Signature, cov.CoveredFrom, cov.RunAt)
			}
		}
	}
	cov := r.run(t)
	check(cov)
	if cov.Complete || cov.StopReason != "call cap" || !cov.RunAt.Equal(now.Add(-5*time.Hour)) || !r.known["buy5"] || r.known["buy0"] {
		t.Fatalf("first run %+v, known %v", cov, r.known)
	}
	for range 20 {
		r.Budget.Limit = r.Budget.Spent() + 11
		if cov = r.run(t); cov.Complete {
			break
		}
		check(cov)
	}
	if !cov.Complete || len(r.known) != 12 || len(r.saved) != 10 {
		t.Fatalf("never finished: %+v, %d known, %d saved", cov, len(r.known), len(r.saved))
	}
}

func TestBulkTransfersOnly(t *testing.T) {
	r := bulkSetup(t, 1000, 1000, sig("buy", time.Hour), sig("spam1", 2*time.Hour), sig("spam2", 3*time.Hour))
	r.TransfersOnly = true
	if cov := r.run(t); !cov.Complete || !cov.TransfersOnly || cov.Signatures != 1 || cov.Trades != 1 {
		t.Fatalf("coverage %+v", cov)
	}
}

// A tx that can't be decoded stays a known gap on later runs that don't read it again.
func TestBulkRemembersUnreadable(t *testing.T) {
	r := bulkSetup(t, 1000, 1000, sig("bad", time.Hour), sig("buy", 2*time.Hour))
	for i := range 2 {
		if cov := r.run(t); cov.Complete || cov.StopReason != "" || cov.TxErrors != 1 || r.f.served["bad"] != 1 || r.known["bad"] {
			t.Fatalf("run %d: %+v, served %v", i, cov, r.f.served)
		}
	}
}

func TestBulkCaps(t *testing.T) {
	sigs := []solana.SigInfo{sig("buy1", time.Hour), sig("buy2", 2*time.Hour), sig("buy3", 3*time.Hour)}
	r := bulkSetup(t, 35, 1, sigs...)
	cov := r.run(t)
	if !cov.Complete || r.Budget.Spent() != 30 || fmt.Sprint(r.f.limits) != "[300 200 100]" {
		t.Fatalf("%+v, credits %d, limits %v", cov, r.Budget.Spent(), r.f.limits)
	}
	r = bulkSetup(t, 1000, 1, sigs...)
	r.MaxPages = 2
	if cov = r.run(t); cov.StopReason != "page cap" || !cov.CoveredFrom.Equal(now.Add(-2*time.Hour)) {
		t.Fatalf("page cap: %+v", cov)
	}
	r = bulkSetup(t, 1000, 1, sigs...)
	r.Budget.Base = broken{}
	if cov = r.run(t); cov.CoveredFrom != nil || cov.StopReason != "rpc error: getTransactionsForAddress: no route" {
		t.Fatalf("no connection: %+v", cov)
	}
}
