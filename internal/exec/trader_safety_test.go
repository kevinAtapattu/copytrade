package exec

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-tron/base58"

	"copytrade/internal/curve"
	"copytrade/internal/jupiter"
	"copytrade/internal/solana"
	"copytrade/internal/store"
)

// chain is a fake builder + RPC node. answer returns a method's result, or an
// rpcFail; n counts calls of that method from 1.
type chain struct {
	mu     sync.Mutex
	calls  map[string]int
	builds int          // PumpPortal
	quotes []url.Values // Jupiter
	out    string       // outAmount of its quotes
	swaps  int
	sigs   map[string]bool
	tx     []byte
	answer func(method string, n int, params []any) any
}

type rpcFail struct {
	code int
	msg  string
}

func newChain(t *testing.T, answer func(string, int, []any) any) (*chain, *Live) {
	kp, _ := solana.ParseKeypair(base58.Encode(make([]byte, 32)))
	c := &chain{calls: map[string]int{}, sigs: map[string]bool{}, tx: unsignedTx(kp.Public), answer: answer}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if r.URL.Path == "/build" {
			c.builds++
			w.Write(c.tx)
			return
		}
		if r.URL.Path == "/quote" {
			c.quotes = append(c.quotes, r.URL.Query())
			w.Write([]byte(`{"outAmount":"` + c.out + `"}`))
			return
		}
		if r.URL.Path == "/swap" {
			c.swaps++
			json.NewEncoder(w).Encode(map[string][]byte{"swapTransaction": c.tx})
			return
		}
		var req struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		c.calls[req.Method]++
		if req.Method == "sendTransaction" {
			raw, _ := base64.StdEncoding.DecodeString(req.Params[0].(string))
			tx, _ := solana.ParseTx(raw)
			c.sigs[tx.Signature()] = true
		}
		res := map[string]any{"jsonrpc": "2.0", "id": 1}
		if v := c.answer(req.Method, c.calls[req.Method], req.Params); v == nil {
			res["result"] = nil
		} else if f, ok := v.(rpcFail); ok {
			res["error"] = map[string]any{"code": f.code, "message": f.msg}
		} else {
			res["result"] = v
		}
		json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(srv.Close)
	return c, &Live{Key: kp, RPC: solana.NewRPC(srv.URL), TradeURL: srv.URL + "/build", SlippagePct: 15, PriorityFee: 0.0005,
		MaxAttempts: 3, HTTP: http.DefaultClient, ConfirmWait: time.Millisecond}
}

func at(slot int, v any) any {
	return map[string]any{"context": map[string]any{"slot": slot}, "value": v}
}

func status(slot int, s string) any {
	return at(slot, []any{map[string]any{"err": nil, "confirmationStatus": s}})
}

func fillTx(l *Live) any {
	return map[string]any{"blockTime": 1, "meta": map[string]any{"fee": 5000, "preBalances": []uint64{1e9}, "postBalances": []uint64{9e8},
		"postTokenBalances": []any{map[string]any{"mint": txMint, "owner": l.Key.PublicBase58(), "uiTokenAmount": map[string]any{"uiAmountString": "1000"}}}},
		"transaction": map[string]any{"message": map[string]any{"accountKeys": []any{map[string]any{"pubkey": l.Key.PublicBase58()}}}}}
}

func buyOrder() Order { return Order{ID: "o1", Key: "W|M", Mint: txMint, Side: "buy", SolIn: 0.1} }

// A confirmed tx the node can't show yet is waited for, not failed.
func TestFillWaitsForNullTransaction(t *testing.T) {
	var l *Live
	c, l := newChain(t, func(m string, n int, _ []any) any {
		switch m {
		case "getSignatureStatuses":
			return status(100, "confirmed")
		case "getTransaction":
			if n < 3 {
				return nil
			}
			return fillTx(l)
		}
		return "sig"
	})
	res, err := l.Execute(context.Background(), buyOrder())
	if err != nil || res.Tokens != 1000 || c.calls["getTransaction"] != 3 || c.builds != 1 {
		t.Fatalf("res %+v err %v calls %v", res, err, c.calls)
	}
}

// "Already processed" can come from our own tx: it must be looked up, not rebuilt.
func TestAmbiguousRPCErrorIsNotRebuilt(t *testing.T) {
	var l *Live
	c, l := newChain(t, func(m string, n int, _ []any) any {
		switch m {
		case "sendTransaction":
			return rpcFail{-32002, "This transaction has already been processed"}
		case "getSignatureStatuses":
			return status(100, "confirmed")
		}
		return fillTx(l)
	})
	if res, err := l.Execute(context.Background(), buyOrder()); err != nil || res.Tokens != 1000 || c.builds != 1 {
		t.Fatalf("res %+v err %v builds %d", res, err, c.builds)
	}
}

// Jito losing its answer while the RPC refuses the tx is not a refusal.
func TestLostJitoAnswerIsNotARefusal(t *testing.T) {
	_, l := newChain(t, func(string, int, []any) any { return rpcFail{-32602, "invalid params"} })
	l.JitoURL = "http://127.0.0.1:1"
	tx, _ := solana.ParseTx(unsignedTx(l.Key.Public))
	if _, err := l.send(context.Background(), tx, true); err == nil || refused(err) {
		t.Fatalf("got %v", err)
	}
	if _, err := l.send(context.Background(), tx, false); !refused(err) {
		t.Fatalf("plain refusal: %v", err)
	}
}

// A tx counts as dead only when the finalized chain is past its blockhash and a
// node that far along, searching history, doesn't know it.
func TestExpiryNeedsProof(t *testing.T) {
	for name, tc := range map[string]struct {
		expiredSlot int
		final       any // the history search
		wantLanded  bool
	}{
		"blockhash not finalized yet": {105, at(200, []any{nil}), false},
		"history node behind":         {150, at(140, []any{nil}), false},
		"history lookup fails":        {150, rpcFail{-32005, "behind"}, false},
		"landed at the last moment":   {150, status(150, "finalized"), true},
	} {
		_, l := newChain(t, func(m string, n int, p []any) any {
			if m == "isBlockhashValid" {
				return at(tc.expiredSlot, false)
			}
			if p[1].(map[string]any)["searchTransactionHistory"] == true {
				return tc.final
			}
			return at(100, []any{nil})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
		landed, err := l.confirm(ctx, "sig", "hash", time.Millisecond, nil)
		cancel()
		if landed != tc.wantLanded || (!landed && !errors.Is(err, ErrUncertain)) {
			t.Errorf("%s: landed %v err %v", name, landed, err)
		}
	}
}

// The order is on disk before it is sent; an unknown outcome survives a restart,
// blocks its key, and resolves without sending again.
func TestJournalRecoversUncertainOrder(t *testing.T) {
	st := store.NewMemory()
	bg := context.Background()
	var l *Live
	landedNow := false
	c, l := newChain(t, func(m string, n int, _ []any) any {
		switch m {
		case "sendTransaction":
			if v, _, _ := st.GetSetting(bg, journalKey); !strings.Contains(v, `"pending"`) {
				t.Error("sent before it was journaled")
			}
			return "sig"
		case "getSignatureStatuses":
			if landedNow {
				return status(100, "confirmed")
			}
			return at(100, []any{nil})
		case "isBlockhashValid":
			return at(100, true)
		}
		return fillTx(l)
	})
	l.Journal, _ = OpenJournal(bg, st)
	o := buyOrder()
	o.Meta = json.RawMessage(`{"wallet":"W"}`)
	ctx, cancel := context.WithTimeout(bg, 300*time.Millisecond)
	defer cancel()
	if _, err := l.Execute(ctx, o); !errors.Is(err, ErrUncertain) || c.builds != 1 {
		t.Fatalf("err %v builds %d", err, c.builds)
	}

	l.Journal, _ = OpenJournal(bg, st) // restart
	u := l.Journal.Unfinished()
	if len(u) != 1 || u[0].State != EntryPending || string(u[0].Meta) != `{"wallet":"W"}` || !c.sigs[u[0].Signature] {
		t.Fatalf("unfinished %+v", u)
	}
	if _, err := l.Execute(bg, o); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("same order: %v", err)
	}
	other := o
	other.ID = "o2"
	if _, err := l.Execute(bg, other); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("same key: %v", err)
	}
	c.mu.Lock()
	landedNow = true
	c.mu.Unlock()
	if res, err := l.Resolve(bg, "o1"); err != nil || res.Tokens != 1000 {
		t.Fatalf("resolve %+v %v", res, err)
	}
	if c.calls["sendTransaction"] != 1 || c.builds != 1 {
		t.Fatalf("sent again: %v builds %d", c.calls, c.builds)
	}

	l.Journal, _ = OpenJournal(bg, st) // restart before the executor saved the fill
	if u := l.Journal.Unfinished(); len(u) != 1 || u[0].State != EntryLanded || u[0].Result.Tokens != 1000 {
		t.Fatalf("landed entry %+v", u)
	}
	if err := errors.Join(l.Journal.Done(bg, "o1"), l.Journal.Done(bg, "o1"), l.Journal.Done(bg, "unseen")); err != nil {
		t.Fatal(err)
	}
	l.Journal, _ = OpenJournal(bg, st)
	if _, err := l.Execute(bg, o); len(l.Journal.Unfinished()) != 0 || !errors.Is(err, ErrDuplicate) {
		t.Fatalf("done order sent again: %v", err)
	}
	if _, err := l.Resolve(bg, "unseen"); err == nil || errors.Is(err, ErrUncertain) {
		t.Fatalf("never sent: %v", err)
	}
}

type brokenSettings struct{}

func (brokenSettings) GetSetting(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (brokenSettings) SetSetting(context.Context, string, string) error { return errors.New("db down") }

// Nothing is sent when the journal can't be saved or Abort says stop.
func TestNotSentWithoutJournalOrWhenAborted(t *testing.T) {
	c, l := newChain(t, func(string, int, []any) any { return "sig" })
	l.Journal, _ = OpenJournal(context.Background(), brokenSettings{})
	if _, err := l.Execute(context.Background(), buyOrder()); err == nil || errors.Is(err, ErrUncertain) {
		t.Fatalf("journal down: %v", err)
	}
	l.Journal, _ = OpenJournal(context.Background(), store.NewMemory())
	o := buyOrder()
	stop := errors.New("kill switch on")
	o.Abort = func() error { return stop }
	if _, err := l.Execute(context.Background(), o); !errors.Is(err, stop) || len(l.Journal.Unfinished()) != 0 {
		t.Fatalf("abort: %v", err)
	}
	if c.calls["sendTransaction"] != 0 || c.builds != 2 {
		t.Fatalf("calls %v builds %d", c.calls, c.builds)
	}
}

// ixTx is an unsigned legacy tx from payer with one instruction of program.
func ixTx(payer []byte, program string, accounts, data []byte) *solana.Tx {
	p, _ := base58.Decode(program)
	mint, _ := base58.Decode("So11111111111111111111111111111111111111112")
	raw := append(append([]byte{1}, make([]byte, 64)...), 1, 0, 1, 3)
	raw = append(append(append(raw, payer...), p...), mint...)
	raw = append(raw, make([]byte, 32)...)
	raw = append(raw, 1, 1, byte(len(accounts)))
	raw = append(append(append(raw, accounts...), byte(len(data))), data...)
	tx, err := solana.ParseTx(raw)
	if err != nil {
		panic(err)
	}
	return tx
}

func TestCheckTx(t *testing.T) {
	_, l := newChain(t, nil)
	owner, me := l.Key.PublicBase58(), []byte(l.Key.Public)
	transfer := func(lamports uint64) []byte { return binary.LittleEndian.AppendUint64([]byte{2, 0, 0, 0}, lamports) }
	price := func(p uint64) []byte { return binary.LittleEndian.AppendUint64([]byte{3}, p) }
	buy := Order{Mint: "So11111111111111111111111111111111111111112", Side: "buy", SolIn: 0.1}
	wrong := buy
	wrong.Mint = curve.PumpProgram
	sell := Order{Mint: buy.Mint, Side: "sell", Tokens: 1000, State: curve.State{VSol: 30, VTokens: 1e9}}
	for name, tc := range map[string]struct {
		tx   *solana.Tx
		o    Order
		want string // "" = accepted
	}{
		"buy wraps its max spend": {ixTx(me, systemProgram, []byte{0, 2}, transfer(115e6)), buy, ""},
		"buy drains":              {ixTx(me, systemProgram, []byte{0, 2}, transfer(5e8)), buy, "moves"},
		"sell pays rent":          {ixTx(me, systemProgram, []byte{0, 2}, transfer(3e6)), sell, ""},
		"sell drains":             {ixTx(me, systemProgram, []byte{0, 2}, transfer(5e8)), sell, "moves"},
		"assign":                  {ixTx(me, systemProgram, []byte{0}, append([]byte{1, 0, 0, 0}, make([]byte, 32)...)), buy, "another program"},
		"durable nonce":           {ixTx(me, systemProgram, []byte{2, 2, 0}, []byte{4, 0, 0, 0}), buy, "nonce"},
		"approve":                 {ixTx(me, tokenProgram, []byte{2, 2, 0}, append([]byte{4}, make([]byte, 8)...)), sell, "control"},
		"close to us":             {ixTx(me, token22Program, []byte{2, 0, 0}, []byte{9}), sell, ""},
		"close to them":           {ixTx(me, tokenProgram, []byte{2, 2, 0}, []byte{9}), sell, "another wallet"},
		"huge priority fee":       {ixTx(me, budgetProgram, nil, price(1e12)), buy, "priority fee"},
		"other payer":             {ixTx(make([]byte, 32), systemProgram, nil, transfer(1)), buy, "fee payer"},
		"wrong token":             {ixTx(me, systemProgram, nil, transfer(1)), wrong, "token we asked for"},
	} {
		err := l.checkTx(tc.tx, tc.o, owner)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// A coin priced in another token is bought and sold through Jupiter only, graduated or
// not, with the same price check and real fills as any other order.
func TestRoutedOrdersUseJupiter(t *testing.T) {
	var l *Live
	bal := "1000.5"
	c, l := newChain(t, func(m string, _ int, _ []any) any {
		switch m {
		case "getTokenAccountsByOwner":
			return at(1, []any{map[string]any{"pubkey": "A", "account": map[string]any{"data": map[string]any{"parsed": map[string]any{
				"info": map[string]any{"tokenAmount": map[string]any{"uiAmountString": bal}}}}}}})
		case "getSignatureStatuses":
			return status(100, "confirmed")
		case "getTransaction":
			return fillTx(l)
		}
		return "sig"
	})
	bg := context.Background()
	o := buyOrder()
	o.State = curve.State{VSol: 30, VTokens: 1e9, Routed: true}
	if _, err := l.Execute(bg, o); err == nil || !strings.Contains(err.Error(), "JUPITER_URL") || c.builds != 0 {
		t.Fatalf("no Jupiter: %v, builds %d", err, c.builds)
	}

	l.Jupiter = jupiter.NewJupiter(l.RPC.URL)
	l.Jupiter.Gap, l.JitoTipSol, l.MaxPremiumPct, o.RefPrice = 0, 0.001, 20, 1e-4
	c.out = "800000000" // 0.1 SOL for 800 tokens: 25% over theirs
	if _, err := l.Execute(bg, o); err == nil || !strings.Contains(err.Error(), "over theirs") || c.swaps != 0 {
		t.Fatalf("premium: %v, swaps %d", err, c.swaps)
	}
	c.out = "900000000"
	if res, err := l.Execute(bg, o); err != nil || res.Tokens != 1000 || c.swaps != 1 {
		t.Fatalf("buy %+v %v, swaps %d", res, err, c.swaps)
	}

	sell := Order{Mint: txMint, Side: "sell", Tokens: 1000, SellPct: 100, State: curve.State{VSol: 30, VTokens: 1e9, Routed: true}}
	for _, tc := range []struct {
		amm         bool
		pct, tokens float64
		want        string
	}{
		{false, 100, 1000, "1000500000"}, // all of the wallet's tokens, dust included
		{true, 50, 500, "500000000"},
		{true, 0, 400.1234569, "400123456"}, // shared token: this copy's count only
		{false, 0, 2000, "1000500000"},      // never more than we hold
	} {
		sell.State.AMM, sell.SellPct, sell.Tokens = tc.amm, tc.pct, tc.tokens
		if _, err := l.Execute(bg, sell); err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		q := c.quotes[len(c.quotes)-1]
		if q.Get("amount") != tc.want || q.Get("inputMint") != txMint || q.Get("outputMint") != solana.WSOL {
			t.Errorf("%+v: quote %v", tc, q)
		}
	}
	swaps := c.swaps
	bal = "0"
	if _, err := l.Execute(bg, sell); err == nil || c.swaps != swaps {
		t.Fatalf("sold nothing: %v", err)
	}

	bal = "1000"
	c.tx = ixTx(l.Key.Public, systemProgram, []byte{0, 2}, binary.LittleEndian.AppendUint64([]byte{2, 0, 0, 0}, 5e8)).Raw
	sent := c.calls["sendTransaction"]
	sell.Mint = solana.WSOL // the token in ixTx
	if _, err := l.Execute(bg, sell); err == nil || !strings.Contains(err.Error(), "moves") || c.calls["sendTransaction"] != sent {
		t.Fatalf("a sell that drains SOL: %v", err)
	}
	if c.builds != 0 {
		t.Fatalf("%d PumpPortal builds", c.builds)
	}
}

// A buy is not sent when the curve has run more than the limit past their price.
func TestPremiumGuard(t *testing.T) {
	var l *Live
	c, l := newChain(t, func(m string, _ int, _ []any) any {
		switch m {
		case "getMultipleAccounts":
			d := make([]byte, 49)
			binary.LittleEndian.PutUint64(d[8:], 800e6*1e6) // tokens
			binary.LittleEndian.PutUint64(d[16:], 40e9)     // 40 SOL: 5e-8 per token
			return at(1, []any{map[string]any{"data": []string{base64.StdEncoding.EncodeToString(d), "base64"}}})
		case "getSignatureStatuses":
			return status(100, "confirmed")
		case "getTransaction":
			return fillTx(l)
		}
		return "sig"
	})
	l.MaxPremiumPct = 20
	o := buyOrder()
	o.RefPrice = 4e-8 // now 25% higher
	if _, err := l.Execute(context.Background(), o); err == nil || !strings.Contains(err.Error(), "over theirs") || c.calls["sendTransaction"] != 0 {
		t.Fatalf("err %v calls %v", err, c.calls)
	}
	o.RefPrice = 4.5e-8 // 11%
	if _, err := l.Execute(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := l.checkPremium(o, 0); err == nil {
		t.Fatal("no quote must not pass")
	}
}
