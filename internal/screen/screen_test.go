package screen

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mr-tron/base58"

	"copytrade/internal/compare"
	"copytrade/internal/curve"
	"copytrade/internal/history"
	"copytrade/internal/model"
	"copytrade/internal/wallethistory"
)

var (
	end   = time.Now().UTC().Truncate(time.Second)
	costP = compare.CopyOnlyParams{SizeUSD: 25, DelayS: 2, MinBuySol: 0.05, SolUSD: 100, Premium: 0.12, Fees: curve.Fees{PumpPct: 1.25, AMMPct: 1.25}}
)

func key(s string) string { b := make([]byte, 32); copy(b, s); return base58.Encode(b) }

// flip buys a coin for 1 SOL age before end and sells it hold later, at mult times the price.
func flip(coin string, age, hold time.Duration, mult float64) []model.Trade {
	tok, st, _ := curve.State{VSol: 40, VTokens: 8e8}.BuyOut(1)
	up := curve.State{VSol: st.VSol * math.Sqrt(mult), VTokens: st.VTokens / math.Sqrt(mult)}
	out, after, _ := up.SellOut(tok)
	at := end.Add(-age)
	return []model.Trade{
		{Signature: "b" + coin, Mint: key(coin), Side: model.SideBuy, SolAmount: 1, TokenAmount: tok, NewTokenBalance: tok, VSol: st.VSol, VTokens: st.VTokens, Pool: "pump", ReceivedAt: at},
		{Signature: "s" + coin, Mint: key(coin), Side: model.SideSell, SolAmount: out, TokenAmount: tok, VSol: after.VSol, VTokens: after.VTokens, Pool: "pump", ReceivedAt: at.Add(hold)},
	}
}

// flips is n coins bought evenly over the days before end, newest first.
func flips(n int, days float64, hold time.Duration, mult float64) (ts []model.Trade) {
	for i := range n {
		age := time.Duration((float64(i) + 0.5) * days / float64(n) * 24 * float64(time.Hour))
		ts = append(ts, flip(fmt.Sprint("c", i), age, hold, mult)...)
	}
	return ts
}

func rec(ts []model.Trade, days float64) *record {
	r := &record{Trades: ts, Known: map[string]bool{}, Cursor: wallethistory.Cursor{From: end.Add(-time.Duration(days * 24 * float64(time.Hour))), To: end}}
	for _, t := range ts {
		r.Known[t.Signature] = true
	}
	return r
}

func TestDropReason(t *testing.T) {
	launched := flips(12, 30, time.Hour, 2)
	for i := 0; i < len(launched); i += 2 {
		launched[i].VSol, launched[i].VTokens = 31, curve.InitialVirtualSol*curve.InitialVirtualTokens/31
		got := curve.InitialVirtualTokens - launched[i].VTokens
		launched[i].TokenAmount, launched[i].NewTokenBalance, launched[i+1].TokenAmount = got, got, got
	}
	nonsol := flips(20, 30, time.Hour, 2)
	for i := range nonsol {
		if i >= 6 {
			nonsol[i].Pool = "nonsol"
		}
	}
	spam := rec(flips(12, 30, time.Hour, 2), 30)
	for i := range 600 {
		spam.Known[fmt.Sprint(i)] = true
	}
	// One coin flipped fast 30 times is still one coin.
	scalped := flips(12, 30, time.Hour, 2)
	for i := range 30 {
		for _, x := range flip("one", time.Duration(i+1)*time.Hour, 10*time.Second, 1) {
			x.Signature += fmt.Sprint(i)
			scalped = append(scalped, x)
		}
	}
	mixed := flips(21, 20, time.Hour, 2)
	for i := range 12 {
		mixed[i*2+1].ReceivedAt = mixed[i*2].ReceivedAt.Add(20 * time.Second)
	}
	for name, c := range map[string]struct {
		r     *record
		whole bool
		want  string
	}{
		"fine":                   {rec(flips(12, 30, time.Hour, 2), 30), true, ""},
		"fine, losing":           {rec(flips(12, 30, time.Hour, 0.5), 30), true, ""},
		"one fast coin":          {rec(scalped, 30), true, ""},
		"12 of 21 fast":          {rec(mixed, 20), false, ""},
		"fast":                   {rec(flips(12, 30, 20*time.Second, 2), 30), true, "out within 60s"},
		"launch buyer":           {rec(launched, 30), true, "launch buyer"},
		"too busy":               {rec(flips(150, 1, time.Hour, 2), 1), false, "300 trades a day"},
		"short but not busy":     {rec(flips(50, 0.1, time.Minute*2, 2), 0.1), false, ""},
		"other coins":            {rec(nonsol, 30), true, "6 pump/PumpSwap trades"},
		"hardly trades":          {spam, true, "24 pump/PumpSwap trades for SOL in 624"},
		"nothing":                {rec(nil, 30), true, "0 pump"},
		"few coins in all":       {rec(flips(9, 30, time.Hour, 2), 30), true, "only 9 coins"},
		"few coins at first":     {rec(flips(4, 3, time.Hour, 2), 3), false, "only 4 coins"},
		"enough coins for first": {rec(flips(9, 3, time.Hour, 2), 3), false, ""},
	} {
		got := c.r.dropReason(costP, c.whole)
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: want %q, got %q", name, c.want, got)
		}
	}
}

func TestWindowsSplitByOpenDate(t *testing.T) {
	day := 24 * time.Hour
	ts := flip("over", 10*day+time.Hour, 2*day, 5) // opened early, sold late
	ts = append(ts, flip("late", 9*day, time.Hour, 3)...)
	ts = append(ts, flip("old", 20*day, time.Hour, 0.5)...)
	r := rec(ts, 30)
	r.Done = true
	got := summarize(candidate{}, r, costP)
	if got.early.Copies != 2 || got.late.Copies != 1 || got.late.PnlUSD <= 0 || got.late.PnlExBestUSD != 0 || got.early.PnlExBestUSD >= 0 {
		t.Fatalf("early %+v\nlate %+v", got.early, got.late)
	}
	if math.Abs(got.early.PnlUSD+got.late.PnlUSD-got.PnlUSD) > 1e-9 || got.greenDays != 2 || got.activeDays != 3 || got.stage != "full" {
		t.Fatalf("%+v", got)
	}
	if got.exBest3 >= 0 || got.exBest3 >= got.PnlExBestUSD || got.at5 <= got.PnlUSD || got.at20 >= got.PnlUSD {
		t.Fatalf("ex best 3 %v, at 5%% %v, at 20%% %v of %+v", got.exBest3, got.at5, got.at20, got.CopyOnly)
	}
	if late := summarize(candidate{}, rec(ts, 9.5), costP); late.early != nil || late.late.Copies != 1 || late.late.Days != 9.5 {
		t.Fatalf("read for 9.5 days only: %+v", late)
	}
}

// helius serves wallet's n curve trades, one tx each, newest first, and counts credits.
func helius(t *testing.T, wallet string, trades []model.Trade) (url string, credits *int) {
	credits = new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Params []json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		var o struct {
			Limit                      int
			SortOrder, PaginationToken string
			Filters                    struct{ BlockTime struct{ Gte, Lte int64 } }
		}
		_ = json.Unmarshal(req.Params[1], &o)
		var match []model.Trade
		for _, x := range trades {
			if at := x.ReceivedAt.Unix(); at >= o.Filters.BlockTime.Gte && at <= o.Filters.BlockTime.Lte {
				match = append(match, x)
			}
		}
		start, _ := strconv.Atoi(o.PaginationToken)
		stop := min(start+o.Limit, len(match))
		data := []any{}
		for _, x := range match[start:stop] {
			ev := history.EncodeEvent(history.Event{Mint: x.Mint, User: wallet, IsBuy: x.Side == model.SideBuy, SolAmount: x.SolAmount,
				TokenAmount: x.TokenAmount, VSol: x.VSol, VTokens: x.VTokens, Timestamp: x.ReceivedAt.Unix()})
			bal := func(v float64) any {
				return []any{map[string]any{"accountIndex": 0, "mint": x.Mint, "owner": wallet, "uiTokenAmount": map[string]any{"uiAmountString": fmt.Sprintf("%.6f", v)}}}
			}
			pre := x.TokenAmount
			if x.Side == model.SideBuy {
				pre = 0
			}
			data = append(data, map[string]any{"blockTime": x.ReceivedAt.Unix(), "meta": map[string]any{"preBalances": []int{0}, "postBalances": []int{0},
				"preTokenBalances": bal(pre), "postTokenBalances": bal(x.NewTokenBalance),
				"logMessages": []string{"Program " + curve.PumpProgram + " invoke [1]", "Program data: " + base64.StdEncoding.EncodeToString(ev), "Program " + curve.PumpProgram + " success"}},
				"transaction": map[string]any{"signatures": []string{x.Signature}, "message": map[string]any{"accountKeys": []string{wallet}}}})
		}
		*credits += max(1, (len(data)+99)/100) * 10
		page := map[string]any{"data": data}
		if stop < len(match) {
			page["paginationToken"] = strconv.Itoa(stop)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": page})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, credits
}

func newest(ts []model.Trade) []model.Trade {
	var out []model.Trade
	for i := 0; i < len(ts); i += 2 {
		out = append(out, ts[i+1], ts[i])
	}
	return out
}

func TestScanStagesCapsAndResume(t *testing.T) {
	w := candidate{Address: key("wallet")}
	run := func(s *screener, run, perWallet int) row {
		t.Helper()
		s.purse, s.perWallet = newPurse(run), perWallet
		got, err := s.wallet(context.Background(), w)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	setup := func(ts []model.Trade) (*screener, *int) {
		url, credits := helius(t, w.Address, newest(ts))
		return &screener{dir: t.TempDir(), url: url, base: http.DefaultTransport, params: func(string) compare.CopyOnlyParams { return costP }}, credits
	}

	// 1000 txs over 29 days: 30 credits for the first look, 70 for the rest, none for a rerun.
	s, credits := setup(flips(500, 29, 2*time.Minute, 2))
	got := run(s, 1000, 200)
	if got.stage != "full" || got.Copies != 500 || *credits != 100 || got.credits != 100 || s.purse.left != 900 {
		t.Fatalf("%s, %d copies, %d credits (says %d), %d left", got.stage, got.Copies, *credits, got.credits, s.purse.left)
	}
	if again := run(s, 1000, 200); again.stage != "full" || again.Copies != 500 || *credits != 100 || s.purse.left != 1000 {
		t.Fatalf("rerun: %s, %d copies, %d credits", again.stage, again.Copies, *credits)
	}

	// Each cap holds and is named, and a later run reads on without reading twice.
	s, credits = setup(flips(500, 29, 2*time.Minute, 2))
	if got = run(s, 1000, 60); got.stage != "partial: credits per wallet" || *credits > 60 || got.Days < 10 || got.Days > 20 {
		t.Fatalf("%s, %d credits, %v days", got.stage, *credits, got.Days)
	}
	spent := *credits
	if run(s, 1000, 60); *credits != spent {
		t.Fatal("paid again for a wallet at its cap")
	}
	if got = run(s, 30, 200); got.stage != "partial: credits for the run" || *credits-spent > 30 {
		t.Fatalf("%s, %d credits", got.stage, *credits-spent)
	}
	if got = run(s, 5, 200); got.stage != "partial: credits for the run" || s.purse.left != 5 {
		t.Fatalf("%s, %d left", got.stage, s.purse.left)
	}
	if got = run(s, 1000, 200); got.stage != "full" || got.Copies != 500 || got.LeftOut != 0 {
		t.Fatalf("resumed: %s, %d copies, %d left out", got.stage, got.Copies, got.LeftOut)
	}

	// A fast trader costs the first look only, for good.
	s, credits = setup(flips(500, 29, 20*time.Second, 2))
	for range 2 {
		if got = run(s, 1000, 200); !strings.HasPrefix(got.stage, "dropped: out within 60s") || *credits != 30 || got.early != nil {
			t.Fatalf("%s, %d credits", got.stage, *credits)
		}
	}
}

func TestPurseWaitsForReturns(t *testing.T) {
	p := newPurse(100)
	p.take(90)
	done := make(chan int)
	go func() { done <- p.take(50) }()
	p.give(80)
	if n := <-done; n != 50 || p.left != 40 {
		t.Fatalf("got %d, %d left", n, p.left)
	}
}

func TestReadCandidates(t *testing.T) {
	a, b, c := key("a"), key("b"), key("c")
	dir := t.TempDir()
	one, two := filepath.Join(dir, "1.csv"), filepath.Join(dir, "2.csv")
	_ = os.WriteFile(one, []byte("address,source,priority,note\n"+a+",x,3,hi\nnope,x,1,\n"+b+",x,2,\n"+c+",x,,\n"), 0o644)
	_ = os.WriteFile(two, []byte("address,source,priority,note\n"+a+",y,1,\n"), 0o644)
	got, err := ReadCandidates([]string{one, two})
	if err != nil || len(got) != 3 || got[0].Address != a || got[0].Source != "x+y" || got[1].Address != b || got[2].Address != c {
		t.Fatalf("%+v, %v", got, err)
	}
}

// The ranking must not move with what happened in the late window.
func TestRankIgnoresLate(t *testing.T) {
	r := func(name, stage string, early, late float64) row {
		out := row{candidate: candidate{Address: name}, stage: stage}
		out.early, out.late.PnlExBestUSD = &model.CopyOnly{PnlExBestUSD: early}, late
		return out
	}
	rows := []row{{stage: "not scanned: x"}, r("drop", "dropped: x", 99, 99), r("part", "partial: x", 50, 0), r("low", "full", 1, 99), r("high", "full", 2, -99)}
	rank(rows)
	if rows[0].Address != "high" || rows[1].Address != "low" || rows[2].Address != "part" || rows[3].Address != "drop" {
		t.Fatalf("%+v", rows)
	}
}
