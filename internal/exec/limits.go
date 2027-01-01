package exec

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/model"
	"copytrade/internal/rotation"
	"copytrade/internal/store"
)

// liveWindow is how far back a wallet's own copies are judged.
const liveWindow = 14 * 24 * time.Hour

func (e *Executor) peakKey() string { return "exec_peak_pnl:" + e.Trader.Mode() }

// openPnlLocked is the result of open copies marked at the latest price (what they
// have returned so far, partial sells included). A copy with no price counts as even.
func (e *Executor) openPnlLocked() float64 {
	v := 0.0
	for _, p := range e.positions {
		if st, ok := e.curves[p.Mint]; ok && st.VTokens > 0 {
			v += (p.ProceedsSol + st.Price()*p.TokensHeld - p.CostSol) * p.SolUSD
		}
	}
	return v
}

// mintUSDLocked is what we have in a token across every wallet but k's copy: the
// larger of money still in and current value, plus buys on their way.
func (e *Executor) mintUSDLocked(k, mint string) float64 {
	v := 0.0
	for o, p := range e.positions {
		if o != k && p.Mint == mint {
			v += math.Max(p.CostSol-p.ProceedsSol, e.curves[mint].Price()*p.TokensHeld) * p.SolUSD
		}
	}
	for _, o := range e.orders {
		if o.buy() && o.Fill == nil && o.Trade.Mint == mint && o.key() != k {
			v += e.Risk.SizeUSD
		}
	}
	return v
}

func (e *Executor) checkLimitsLocked(ctx context.Context, now time.Time) {
	e.checkDayLocked(ctx, now)
	e.checkDrawdownLocked(ctx, now)
}

// raisePeakLocked moves the high-water mark. Called when a copy closes, so a one-tick
// price spike on an open copy doesn't set it.
func (e *Executor) raisePeakLocked(ctx context.Context) {
	if pnl := e.realized + e.openPnlLocked(); e.Risk.MaxDrawdown > 0 && pnl > e.peak {
		e.peak = pnl
		_ = e.saveLocked(ctx, e.peakKey(), strconv.FormatFloat(pnl, 'f', -1, 64))
	}
}

// loadPeakLocked restores the high-water mark; the first run starts it at today's P&L.
func (e *Executor) loadPeakLocked(ctx context.Context) error {
	if e.Risk.MaxDrawdown <= 0 {
		return nil
	}
	v, ok, err := e.Store.GetSetting(ctx, e.peakKey())
	if err != nil {
		return err
	}
	if !ok {
		e.peak = math.Inf(-1)
		e.raisePeakLocked(ctx)
		return nil
	}
	e.peak, err = strconv.ParseFloat(v, 64)
	return err
}

// checkDrawdownLocked turns the kill switch on when total P&L has fallen MaxDrawdown
// of the account below its peak. It stays on until you turn it off in the dashboard;
// the peak restarts from here so that doesn't trip it again at once.
func (e *Executor) checkDrawdownLocked(ctx context.Context, now time.Time) {
	if e.killed || e.Risk.MaxDrawdown <= 0 {
		return
	}
	pnl := e.realized + e.openPnlLocked()
	limit := e.Risk.MaxDrawdown * (e.Risk.BankrollUSD + math.Max(e.peak, 0))
	if e.peak-pnl < limit {
		return
	}
	msg := fmt.Sprintf("[%s] kill switch on: P&L is $%.2f below its peak (limit $%.2f). No new buys until you turn it off; open copies still follow their sells and the stop loss.",
		strings.ToUpper(e.Trader.Mode()), e.peak-pnl, limit)
	slog.Warn("drawdown limit hit", "pnl_usd", pnl, "peak_usd", e.peak)
	e.killed = true
	_ = e.saveLocked(ctx, store.SettingKillSwitch, "on")
	e.peak = pnl
	_ = e.saveLocked(ctx, e.peakKey(), strconv.FormatFloat(pnl, 'f', -1, 64))
	_ = bus.PublishJSON(ctx, e.Bus, bus.StreamEvents, model.Event{Kind: "info", At: now, Service: "executor", Message: msg})
}

// checkWalletsLocked benches a live wallet whose actual copies lose money, whatever
// its simulated score says. Judged on copies opened since it was set live, so making it
// live again starts over.
func (e *Executor) checkWalletsLocked(ctx context.Context, now time.Time) error {
	for addr := range e.recheck {
		w, live := e.live[addr]
		if !live || e.Risk.LiveMinCopies <= 0 {
			delete(e.recheck, addr)
			continue
		}
		since := now.Add(-liveWindow)
		if w.StatusAt.After(since) {
			since = w.StatusAt
		}
		ps, err := e.Store.ListLivePositions(ctx, store.LiveFilter{Mode: e.Trader.Mode(), Wallet: addr, Since: since})
		if err != nil {
			e.stateErr = err
			return err
		}
		n, pnl := 0, 0.0
		for _, p := range ps {
			if p.Status != model.PosOpen {
				n++
				pnl += (p.ProceedsSol - p.CostSol) * p.SolUSD
			}
		}
		if n >= e.Risk.LiveMinCopies && pnl < 0 {
			c := rotation.Change{Wallet: addr, From: model.StatusLive, To: model.StatusBench,
				Reason: fmt.Sprintf("demoted: our %s copies %s over %d trades", e.Trader.Mode(), usdStr(pnl), n)}
			delete(e.live, addr)
			done, err := rotation.Apply(ctx, e.Store, []rotation.Change{c}, now)
			if err != nil {
				e.stateErr = err
				return err
			}
			if len(done) > 0 {
				slog.Warn("wallet benched on its actual copies", "wallet", addr, "reason", c.Reason)
				_ = bus.PublishJSON(ctx, e.Bus, bus.StreamEvents, model.Event{Kind: "rotation", At: now, Service: "executor",
					Message: short(addr) + " live -> bench: " + c.Reason, Data: c})
			}
		}
		delete(e.recheck, addr)
	}
	return nil
}
