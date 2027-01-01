package score

import (
	"math"
	"time"

	"copytrade/internal/model"
)

// Thresholds are explained in docs/qualification.md.
const (
	historyMaxGain  = 3.0 // most points a trader's own profit can add: it may not be copyable
	historyMaxLoss  = 5.0 // most points a trader's own loss can take away
	historyMinDays  = 5   // days with a matched sale
	historyMinCoins = 10  // wins plus losses
	historyHalfDays = 7   // days at which the record counts half
	historyFresh    = 7 * 24 * time.Hour
	historyFade     = 20 // closed copies at which history counts half
	copyOnlyWindow  = 30 // the window whose row carries History.Copy
)

// HistoryEntry is one SOL amount in a trader's own record.
type HistoryEntry struct {
	Mint string
	At   time.Time
	Sol  float64
	Gap  bool // a sale whose result is unknown
}

// History is a trader's own record at their own size.
type History struct {
	Sales []HistoryEntry // result of each sale, before fees
	Costs []HistoryEntry // what the sales leave out: fees, and coins bought but not sold
	From  time.Time      // start of the range a scan read without errors; zero = none
	// Copy is what copying this wallet alone would have made. Nil when not estimated.
	Copy *model.CopyOnly
}

// ApplyHistory fills a score's history fields for its window and moves Score by the
// result. CopyScore stays the paper-copy score alone.
func ApplyHistory(s *model.Score, h History) {
	start := s.ComputedAt.AddDate(0, 0, -s.WindowDays)
	in := func(es []HistoryEntry) (out []HistoryEntry) {
		for _, e := range es {
			if !e.At.Before(start) && !e.At.After(s.ComputedAt) {
				out = append(out, e)
			}
		}
		return out
	}
	s.HistoryPartial = h.From.IsZero() || h.From.After(start)
	var sales []HistoryEntry
	var last time.Time
	coins, days := map[string]float64{}, map[string]bool{}
	for _, e := range in(h.Sales) {
		if e.Gap {
			s.HistoryGaps++
			continue
		}
		sales = append(sales, e)
		s.HistoryPnLSol += e.Sol
		coins[e.Mint+"|"+e.day()] += e.Sol
		days[e.day()] = true
		if e.At.After(last) {
			last = e.At
		}
	}
	s.HistoryDays = len(days)
	for _, v := range coins {
		switch {
		case v >= 1e-9: // one lamport
			s.HistoryWins++
		case v <= -1e-9:
			s.HistoryLosses++
		}
	}

	if s.HistoryDays >= historyMinDays && s.HistoryWins+s.HistoryLosses >= historyMinCoins &&
		len(sales) >= s.HistoryGaps && s.ComputedAt.Sub(last) <= historyFresh {
		trust := float64(s.HistoryDays) / float64(s.HistoryDays+historyHalfDays)
		trust *= float64(len(sales)) / float64(len(sales)+s.HistoryGaps)
		if s.HistoryPartial {
			trust /= 2
		}
		points := 0.0
		if s.HistoryPnLSol < 0 {
			points = -historyMaxLoss * steadiness(sales, -1)
		} else {
			for _, c := range in(h.Costs) {
				c.Sol = -c.Sol
				sales = append(sales, c)
			}
			points = historyMaxGain * steadiness(sales, 1)
		}
		// A profit we could not have shared says nothing for copying it. A loss still counts.
		if c := h.Copy; c != nil && (c.PnlExBestUSD <= 0 || c.Verdict == model.VerdictCantCopy) {
			points = min(points, 0)
		}
		s.HistoryScore = math.Round(points*trust*100) / 100
	}
	if h.Copy != nil && s.DelayS == h.Copy.DelayS && s.WindowDays == copyOnlyWindow {
		s.CopyOnly = h.Copy
	}
	s.Score = math.Round((s.CopyScore+HistoryLift(*s))*100) / 100
}

// HistoryLift is the part of Score that comes from the trader's own record. It fades
// as our copies close, and is the whole Score of a wallet we have no copies of.
func HistoryLift(s model.Score) float64 {
	return s.HistoryScore * historyFade / float64(historyFade+s.ClosedCount)
}

func (e HistoryEntry) day() string { return e.At.UTC().Format(time.DateOnly) }

// steadiness is 0 to 1: how sure we are that the entries add up to a gain (sign 1) or
// a loss (sign -1). 1 means the total is Z standard errors from zero, with days as the
// samples. The biggest coin is left out, and the total must survive without the
// biggest day too.
func steadiness(es []HistoryEntry, sign float64) float64 {
	coins := map[string]float64{}
	for _, e := range es {
		coins[e.Mint] += sign * e.Sol
	}
	top, best := "", 0.0
	for m, v := range coins {
		if v > best || v == best && v > 0 && m < top {
			top, best = m, v
		}
	}
	days, total := map[string]float64{}, 0.0
	for _, e := range es {
		v := sign * e.Sol
		if e.Mint == top {
			v = 0
		}
		days[e.day()] += v
		total += v
	}
	n, bestDay, ss := float64(len(days)), 0.0, 0.0
	for _, v := range days {
		bestDay = max(bestDay, v)
		ss += (v - total/n) * (v - total/n)
	}
	if n < 2 || total-bestDay <= 1e-9 {
		return 0
	}
	return min(total/(Z*math.Sqrt(ss*n/(n-1))), 1)
}
