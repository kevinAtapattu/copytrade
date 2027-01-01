package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"sort"
	"time"

	"copytrade/internal/compare"
	"copytrade/internal/model"
	"copytrade/internal/store"
)

// The history calendar: what a trader really made per day, at their own size, and
// what our real-money copies made, whatever mode the executor is in now. A trader's
// PnL counts on the day of each sell, before fees. Ours counts on the day a position
// closed, after fees.

const (
	historyTZ = "America/Toronto"
	// rateMaxAge is how far from a sale a recorded SOL price may be and still value it.
	rateMaxAge = 24 * time.Hour
	// storeMaxRows is the most rows a store list returns.
	storeMaxRows = 100000
)

// historyLister is implemented by stores that hold trades backfilled from the chain.
type historyLister interface {
	ListHistoryTrades(ctx context.Context, wallet string) ([]model.Trade, error)
}

type historyDay struct {
	Date   string   `json:"date"`
	PnlUSD *float64 `json:"pnl_usd"` // null: no SOL price recorded near one of the sales
	PnlSol float64  `json:"pnl_sol"`
	// Tokens sold that day (traders) or positions closed (ours), by result.
	Wins   int `json:"wins"`
	Losses int `json:"losses"`
	Flat   int `json:"flat"`
}

type historyItem struct {
	key    string // results with the same key on one day count as one win or loss
	at     time.Time
	pnlSol float64
	solUSD float64 // 0 = unknown
	gap    string  // set: no PnL, only counted as unmatched
}

type historyResult struct {
	Coverage   *store.HistoryCoverage `json:"coverage,omitempty"`
	Month      string                 `json:"month"`
	Timezone   string                 `json:"timezone"`
	Days       []historyDay           `json:"days"`
	FirstDate  *string                `json:"first_date"` // over all months, unmatched included
	LastDate   *string                `json:"last_date"`
	Unmatched  int                    `json:"unmatched"`   // results left out this month
	Gaps       map[string]int         `json:"gaps"`        // unmatched by reason
	GapDays    map[string]int         `json:"gap_days"`    // unmatched by date, days with no matched result included
	USDMissing int                    `json:"usd_missing"` // matched results with no SOL price this month
	FeesIn     bool                   `json:"fees_included"`
	Truncated  bool                   `json:"truncated"` // more trades stored than we could read
}

// round6 keeps sub-cent amounts, so a month summed from its days is right to the cent.
func round6(f float64) float64 { return math.Round(f*1e6) / 1e6 }

func buildHistory(items []historyItem, month string, loc *time.Location) historyResult {
	res := historyResult{Month: month, Timezone: loc.String(), Days: []historyDay{}, Gaps: map[string]int{}, GapDays: map[string]int{}}
	type acc struct {
		usd   float64
		noUSD bool
		byKey map[string]float64
	}
	days := map[string]*acc{}
	for _, it := range items {
		k := dayOf(it.at, loc)
		if res.FirstDate == nil || k < *res.FirstDate {
			res.FirstDate = &k
		}
		if res.LastDate == nil || k > *res.LastDate {
			res.LastDate = &k
		}
		if k[:len("2006-01")] != month {
			continue
		}
		if it.gap != "" {
			res.Unmatched++
			res.Gaps[it.gap]++
			res.GapDays[k]++
			continue
		}
		d := days[k]
		if d == nil {
			d = &acc{byKey: map[string]float64{}}
			days[k] = d
		}
		d.byKey[it.key] += it.pnlSol
		d.usd += it.pnlSol * it.solUSD
		if it.solUSD <= 0 {
			d.noUSD = true
			res.USDMissing++
		}
	}
	for k, d := range days {
		day := historyDay{Date: k}
		for _, v := range d.byKey {
			day.PnlSol += v
			switch {
			case v >= 1e-9: // one lamport
				day.Wins++
			case v <= -1e-9:
				day.Losses++
			default:
				day.Flat++
			}
		}
		day.PnlSol = round6(day.PnlSol)
		if !d.noUSD {
			usd := round6(d.usd)
			day.PnlUSD = &usd
		}
		res.Days = append(res.Days, day)
	}
	sort.Slice(res.Days, func(i, j int) bool { return res.Days[i].Date < res.Days[j].Date })
	return res
}

// solRates looks up the SOL price recorded closest to a time by our own copies'
// entries, 0 if none is near enough. It covers from..the following month.
func (s *Server) solRates(ctx context.Context, from time.Time) (func(time.Time) float64, error) {
	since := from.Add(-rateMaxAge)
	sims, err := s.Store.ListSimPositions(ctx, store.SimFilter{DelayS: model.Delays[0], Since: since})
	if err != nil {
		return nil, err
	}
	lives, err := s.Store.ListLivePositions(ctx, store.LiveFilter{Since: since})
	if err != nil {
		return nil, err
	}
	for _, p := range lives {
		sims = append(sims, liveAsSim(p))
	}
	ps := sims[:0]
	for _, p := range sims {
		if p.SolUSD > 0 {
			ps = append(ps, p)
		}
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].OpenedAt.Before(ps[j].OpenedAt) })
	return func(at time.Time) float64 {
		i := sort.Search(len(ps), func(i int) bool { return !ps[i].OpenedAt.Before(at) })
		best, rate := rateMaxAge, 0.0
		for _, j := range []int{i - 1, i} {
			if j >= 0 && j < len(ps) {
				if d := ps[j].OpenedAt.Sub(at).Abs(); d <= best {
					best, rate = d, ps[j].SolUSD
				}
			}
		}
		return rate
	}, nil
}

// history: GET /api/history?month=YYYY-MM&wallet=ADDR (no wallet = our real trades,
// no month = this month).
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	loc, err := time.LoadLocation(historyTZ)
	if err != nil {
		fail(w, 500, err)
		return
	}
	month := r.URL.Query().Get("month")
	if month == "" {
		month = s.Now().In(loc).Format("2006-01")
	}
	start, err := time.ParseInLocation("2006-01", month, loc)
	if err != nil {
		fail(w, 400, errors.New("month must be YYYY-MM"))
		return
	}
	wallet := r.URL.Query().Get("wallet")
	var items []historyItem
	if wallet == "" {
		ps, err := s.Store.ListLivePositions(ctx, store.LiveFilter{Mode: "live"})
		if err != nil {
			fail(w, 500, err)
			return
		}
		for _, p := range ps {
			if p.Status != model.PosClosed || p.ClosedAt == nil {
				continue
			}
			it := historyItem{key: p.ID, at: *p.ClosedAt, pnlSol: p.ProceedsSol - p.CostSol, solUSD: p.SolUSD}
			if p.CostSol <= 0 {
				it.gap = compare.GapMissingBuy
			}
			items = append(items, it)
		}
		res := buildHistory(items, month, loc)
		res.FeesIn, res.Truncated = true, len(ps) >= storeMaxRows
		writeJSON(w, 200, res)
		return
	}

	trades, err := s.Store.ListTargetTrades(ctx, store.TradeFilter{Wallet: wallet})
	if err != nil {
		fail(w, 500, err)
		return
	}
	truncated := len(trades) >= storeMaxRows
	var old []model.Trade
	if h, ok := s.Store.(historyLister); ok {
		if old, err = h.ListHistoryTrades(ctx, wallet); err != nil {
			fail(w, 500, err)
			return
		}
	}
	trades = compare.MergeTrades(trades, old)
	if len(trades) == 0 {
		if _, ok, err := s.Store.GetWallet(ctx, wallet); err != nil {
			fail(w, 500, err)
			return
		} else if !ok {
			fail(w, 404, errors.New("wallet not found"))
			return
		}
	}
	rate, err := s.solRates(ctx, start)
	if err != nil {
		fail(w, 500, err)
		return
	}
	for _, x := range compare.Realized(trades) {
		items = append(items, historyItem{key: x.Mint, at: x.At, pnlSol: x.PnlSol, solUSD: rate(x.At), gap: x.Gap})
	}
	res := buildHistory(items, month, loc)
	res.Truncated = truncated
	if h, ok := s.Store.(interface {
		LatestCoverage(context.Context, string) (*store.HistoryCoverage, error)
	}); ok {
		res.Coverage, err = h.LatestCoverage(ctx, wallet)
		if err != nil {
			fail(w, 500, err)
			return
		}
	}
	writeJSON(w, 200, res)
}
