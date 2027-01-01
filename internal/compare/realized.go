package compare

import (
	"math"
	"sort"
	"strings"
	"time"

	"copytrade/internal/model"
)

// Why a sale has no PnL.
const (
	GapOtherCoin  = "other_coin"  // coin priced in another token: no SOL value is stored
	GapMissingBuy = "missing_buy" // sold tokens whose buy we never saw
	GapNoPrice    = "no_price"    // a trade with no usable amount
	GapUnseenExit = "unseen_exit" // tokens left the wallet without a recorded sell
)

// slack is the share of a holding that amounts may be off by (rounding, leftovers).
const slack = 0.01

// dust is a token amount that is only float rounding: balances have 6 decimals.
const dust = 1e-3

// Sale is one sell by a wallet at its own size. PnlSol is before fees and only
// means something when Gap is empty.
type Sale struct {
	Mint   string
	At     time.Time
	PnlSol float64
	Gap    string
}

// baseSig drops the "#i" added when one transaction holds several trades.
func baseSig(sig string) string {
	b, _, _ := strings.Cut(sig, "#")
	return b
}

// MergeTrades adds one wallet's backfilled trades to its tracked ones, each trade
// once. The two may number a transaction's trades differently, so a transaction's
// trades in a mint all come from one side: tracked, unless the backfill (which
// stores a transaction whole) has more of them.
func MergeTrades(tracked, backfill []model.Trade) []model.Trade {
	tracked, backfill = dedupe(tracked), dedupe(backfill)
	key := func(t model.Trade) string { return baseSig(t.Signature) + "|" + t.Mint }
	have, old := map[string]int{}, map[string]int{}
	for _, t := range tracked {
		have[key(t)]++
	}
	for _, t := range backfill {
		old[key(t)]++
	}
	var out []model.Trade
	for _, t := range tracked {
		if have[key(t)] >= old[key(t)] {
			out = append(out, t)
		}
	}
	for _, t := range backfill {
		if old[key(t)] > have[key(t)] {
			out = append(out, t)
		}
	}
	return out
}

// dedupe drops repeats, including a transaction stored both plain and numbered.
func dedupe(ts []model.Trade) []model.Trade {
	numbered := map[string][]float64{}
	for _, t := range ts {
		if b := baseSig(t.Signature); b != t.Signature {
			k := b + "|" + t.Mint + "|" + t.Side
			numbered[k] = append(numbered[k], t.TokenAmount)
		}
	}
	seen := map[string]bool{}
	var out []model.Trade
next:
	for _, t := range ts {
		k := t.Signature + "|" + t.Mint + "|" + t.Side
		if seen[k] {
			continue
		}
		seen[k] = true
		for _, n := range numbered[k] { // only a plain signature has an entry
			if math.Abs(n-t.TokenAmount) <= 1e-6*n {
				continue next
			}
		}
		out = append(out, t)
	}
	return out
}

// Realized matches one wallet's sells to its buys per token at average cost, oldest
// sale first. If a holding turns out to include tokens we never saw bought, none of
// its sells get a PnL, back to when the wallet last held nothing.
func Realized(trades []model.Trade) []Sale {
	by := map[string][]model.Trade{}
	for _, t := range trades {
		by[t.Mint] = append(by[t.Mint], t)
	}
	var out []Sale
	for _, ts := range by {
		out = append(out, realizedMint(ts)...)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].Mint < out[j].Mint
	})
	return out
}

// clockSlack is how far apart two trades' stored times may be and still be in the
// wrong order: backfilled ones carry whole-second block times, tracked ones the
// time we received them.
const clockSlack = 5 * time.Second

// walletTx is one transaction's trades in one mint.
type walletTx struct {
	trades []model.Trade
	// before and after are the wallet's balance around the transaction, when known.
	before, after float64
	known         bool
}

func (x walletTx) at() time.Time { return x.trades[0].ReceivedAt }

// balances reads the stored balance, which is after the whole transaction. On a buy
// 0 means it was not recorded, and trades that disagree hold our fallback guesses.
func (x *walletTx) balances() {
	x.after = x.trades[0].NewTokenBalance
	x.before = x.after
	for _, t := range x.trades {
		if t.NewTokenBalance != x.after || !amountOK(t.TokenAmount) || !model.Priced(t.Pool) ||
			t.Side == model.SideBuy && x.after <= 0 {
			return
		}
		if t.Side == model.SideBuy {
			x.before -= t.TokenAmount
		} else {
			x.before += t.TokenAmount
		}
	}
	x.before = math.Max(x.before, 0)
	x.known = true
}

// walletTxs groups one mint's trades by transaction, oldest first.
func walletTxs(ts []model.Trade) []walletTx {
	buyTx := map[string]bool{}
	for _, t := range ts {
		b := baseSig(t.Signature)
		buyTx[b] = buyTx[b] || t.Side == model.SideBuy
	}
	sort.Slice(ts, func(i, j int) bool {
		a, b := ts[i], ts[j]
		if !a.ReceivedAt.Equal(b.ReceivedAt) {
			return a.ReceivedAt.Before(b.ReceivedAt)
		}
		x, y := baseSig(a.Signature), baseSig(b.Signature)
		if buyTx[x] != buyTx[y] {
			return buyTx[x] // block times are whole seconds: a same-second flip bought first
		}
		if x != y {
			return x < y
		}
		if len(a.Signature) != len(b.Signature) {
			return len(a.Signature) < len(b.Signature) // #2 before #10
		}
		return a.Signature < b.Signature
	})
	var out []walletTx
	at := map[string]int{}
	for _, t := range ts {
		b := baseSig(t.Signature)
		i, ok := at[b]
		if !ok {
			i = len(out)
			at[b] = i
			out = append(out, walletTx{})
		}
		out[i].trades = append(out[i].trades, t)
	}
	for i := range out {
		out[i].balances()
	}
	return out
}

// pullNext moves the transaction that starts closest to the balance we hold to the
// front, if one close in time does. If none does, tokens moved without a trade, and it
// takes the same-second transaction that none of the others leads to. Without that
// proof the order stays as it is.
func pullNext(txs []walletTx, hold float64) {
	first, best := -1, 0.0
	for j, x := range txs {
		if x.at().Sub(txs[0].at()) > clockSlack {
			break
		}
		off := math.Abs(x.before - hold)
		if x.known && off <= math.Max(x.before, hold)*slack && (first < 0 || off < best-dust) {
			first, best = j, off
		}
	}
	for j := 0; first < 0 && j < len(txs) && txs[j].at().Equal(txs[0].at()); j++ {
		if !txs[j].known {
			return
		}
		led := false
		for _, y := range txs {
			if !y.at().Equal(txs[0].at()) {
				break
			}
			led = led || !y.known || math.Abs(y.after-txs[j].before) <= dust
		}
		if !led {
			first = j
		}
	}
	if first > 0 {
		x := txs[first]
		copy(txs[1:first+1], txs[:first])
		txs[0] = x
	}
}

func realizedMint(ts []model.Trade) []Sale {
	var out []Sale
	var hold, cost, peak float64
	var round []Sale // sells since the wallet last held nothing
	taint := ""      // why this round can't be trusted
	// Tokens that left without a sell, and what they cost: some terminals park part of
	// a holding elsewhere and bring it back for the sale.
	var away, awayCost float64
	var left []Sale // the gaps they leave if they never return
	flush := func() {
		if taint != "" {
			for i := range round {
				round[i].PnlSol = 0
				if round[i].Gap == "" {
					round[i].Gap = taint
				}
			}
			hold, cost = 0, 0
			away, awayCost = 0, 0 // its cost can't be trusted either
		}
		out = append(out, round...)
		round, taint, peak = nil, "", hold
	}
	txs := walletTxs(ts)
	for i := range txs {
		pullNext(txs[i:], hold)
		x := txs[i]
		tol := math.Max(hold, math.Max(x.before, x.after)) * slack
		if back := x.before - hold; x.known && back > tol && back <= away+tol {
			part := math.Min(back/away, 1)
			cost += awayCost * part
			awayCost -= awayCost * part
			away -= away * part
			if away <= tol {
				away, awayCost, left = 0, 0, nil
			}
			hold = x.before
			peak = math.Max(peak, hold)
		} else if x.known && back > tol {
			taint, hold = GapMissingBuy, x.before
			peak = math.Max(peak, hold)
		} else if x.known && x.after > 0 && x.before < hold-tol { // a sell's 0 can also mean not recorded
			left = append(left, Sale{Mint: x.trades[0].Mint, At: x.at(), Gap: GapUnseenExit})
			gone := cost * (1 - x.before/hold)
			away, awayCost = away+hold-x.before, awayCost+gone
			cost -= gone
			hold = x.before
			if hold <= peak*slack {
				flush()
			}
		}
		for _, t := range x.trades {
			sol, tok := t.SolAmount, t.TokenAmount
			if t.Side == model.SideBuy {
				if !model.Priced(t.Pool) {
					taint = GapOtherCoin
				} else if !amountOK(sol) || !amountOK(tok) {
					taint = GapNoPrice
				}
				if !amountOK(tok) {
					continue
				}
				hold += tok
				cost += sol // never used when tainted
				peak = math.Max(peak, hold)
				continue
			}
			if sol == 0 && tok == 0 { // ingest.Reconciler: the tokens are gone, price unknown
				if hold > peak*slack {
					round = append(round, Sale{Mint: t.Mint, At: t.ReceivedAt, Gap: GapUnseenExit})
				}
				hold, cost = 0, 0
				flush()
				continue
			}
			s := Sale{Mint: t.Mint, At: t.ReceivedAt}
			if !model.Priced(t.Pool) {
				s.Gap = GapOtherCoin
			} else if !amountOK(sol) || !amountOK(tok) {
				s.Gap = GapNoPrice
			}
			if !amountOK(tok) {
				round = append(round, s)
				continue
			}
			if tok > hold*(1+slack) {
				taint = GapMissingBuy
			}
			part := 1.0
			if tok < hold {
				part = tok / hold
			}
			if s.Gap == "" {
				s.PnlSol = sol - cost*part
			}
			cost -= cost * part
			hold = math.Max(hold-tok, 0)
			round = append(round, s)
			if hold <= peak*slack {
				flush()
			}
		}
		if taint != "" && x.known && x.after == 0 {
			flush()
		}
	}
	flush()
	return append(left, out...)
}

func amountOK(v float64) bool { return v > 0 && !math.IsInf(v, 0) }
