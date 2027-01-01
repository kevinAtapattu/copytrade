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
// once. Tracked wins: the backfill may number a transaction's trades differently,
// so a transaction we tracked for a mint is never taken from the backfill too.
func MergeTrades(tracked, backfill []model.Trade) []model.Trade {
	have := map[string]bool{}
	for _, t := range tracked {
		have[baseSig(t.Signature)+"|"+t.Mint] = true
	}
	all := append([]model.Trade(nil), tracked...)
	for _, t := range backfill {
		if !have[baseSig(t.Signature)+"|"+t.Mint] {
			all = append(all, t)
		}
	}
	// A transaction read twice can be stored both plain and numbered.
	numbered := map[string][]float64{}
	for _, t := range all {
		if b := baseSig(t.Signature); b != t.Signature {
			k := b + "|" + t.Mint + "|" + t.Side
			numbered[k] = append(numbered[k], t.TokenAmount)
		}
	}
	seen := map[string]bool{}
	out := all[:0]
next:
	for _, t := range all {
		if seen[t.Signature] {
			continue
		}
		seen[t.Signature] = true
		if baseSig(t.Signature) == t.Signature {
			for _, n := range numbered[t.Signature+"|"+t.Mint+"|"+t.Side] {
				if math.Abs(n-t.TokenAmount) <= 1e-6*n {
					continue next
				}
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

func realizedMint(ts []model.Trade) []Sale {
	var out []Sale
	txs, buyTx := map[string]int{}, map[string]bool{}
	otherCoin := false
	for _, t := range ts {
		b := baseSig(t.Signature)
		txs[b]++
		buyTx[b] = buyTx[b] || t.Side == model.SideBuy
		otherCoin = otherCoin || !model.Priced(t.Pool)
	}
	if otherCoin {
		for _, t := range ts {
			if t.Side == model.SideSell {
				out = append(out, Sale{Mint: t.Mint, At: t.ReceivedAt, Gap: GapOtherCoin})
			}
		}
		return out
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

	var hold, cost, peak float64
	var round []Sale // sells since the wallet last held nothing
	taint := ""      // why this round can't be trusted
	flush := func() {
		if taint != "" {
			for i := range round {
				round[i].PnlSol = 0
				if round[i].Gap == "" {
					round[i].Gap = taint
				}
			}
			hold, cost = 0, 0
		}
		out = append(out, round...)
		round, taint, peak = nil, "", hold
	}
	for _, t := range ts {
		sol, tok, bal := t.SolAmount, t.TokenAmount, t.NewTokenBalance
		// The stored balance is after the whole transaction, so it only checks a lone trade.
		lone := txs[baseSig(t.Signature)] == 1
		if t.Side == model.SideBuy {
			if lone && bal > 0 && amountOK(tok) { // 0 = not recorded
				before := math.Max(bal-tok, 0)
				if before > hold+bal*slack {
					taint, hold = GapMissingBuy, before
				} else if before < hold-bal*slack {
					round = append(round, Sale{Mint: t.Mint, At: t.ReceivedAt, Gap: GapUnseenExit})
					cost *= before / hold
					hold = before
					if hold <= peak*slack {
						flush()
					}
				}
			}
			if !amountOK(sol) || !amountOK(tok) {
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
		if !amountOK(tok) {
			s.Gap = GapNoPrice
			round = append(round, s)
			continue
		}
		if tok > hold*(1+slack) || (lone && bal > hold-tok+hold*slack) {
			taint = GapMissingBuy
		}
		part := 1.0
		if tok < hold {
			part = tok / hold
		}
		if amountOK(sol) {
			s.PnlSol = sol - cost*part
		} else {
			s.Gap = GapNoPrice
		}
		cost -= cost * part
		hold = math.Max(hold-tok, 0)
		round = append(round, s)
		if hold <= peak*slack || (taint != "" && lone && bal == 0) {
			flush()
		}
	}
	flush()
	return out
}

func amountOK(v float64) bool { return v > 0 && !math.IsInf(v, 0) }
