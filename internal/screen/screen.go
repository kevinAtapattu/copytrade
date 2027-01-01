// Package screen reads candidate wallets' last 30 days from the chain and replays them as
// if we had copied only them, dropping plainly useless ones early.
package screen

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"copytrade/internal/compare"
	"copytrade/internal/model"
	"copytrade/internal/quote"
	"copytrade/internal/solana"
	"copytrade/internal/wallethistory"
)

const (
	window     = 30 * 24 * time.Hour
	lateWindow = 10 * 24 * time.Hour

	// First look: what drops a wallet after stageTxs transactions. Judgement calls.
	stageTxs     = 300
	maxPerDay    = 250.0 // trades
	minRateDays  = 0.5   // a shorter record says nothing about a day
	minSolShare  = 0.2   // of trades, on pools we can price
	minTradeTxs  = 0.05  // such trades per transaction read
	minCoins     = 10    // in all 30 days
	minCoinsPart = 5     // in the first look of a longer record
	minJudged    = 5     // replayed coins needed before the next two count
	fastHold     = 60.0  // seconds

	pageCredits = 11 // per 100 transactions, as Bulk reckons: 10, and 1 for their pools
	retryMargin = 2  // what rate-limit retries on a last page can go over its budget
	minGrant    = pageCredits + retryMargin
)

// record is all we know of one wallet, kept in one file.
type record struct {
	Cursor  wallethistory.Cursor `json:"cursor"`
	Known   map[string]bool      `json:"known"`
	Trades  []model.Trade        `json:"trades"`
	Credits int                  `json:"credits"`
	Judged  bool                 `json:"judged"`            // the first look is over
	Dropped string               `json:"dropped,omitempty"` // why it ended there
	Done    bool                 `json:"done"`              // the whole window was read
	Stop    string               `json:"stop,omitempty"`    // why it was not
}

func loadRecord(path string) (*record, error) {
	r := &record{}
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, r)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if r.Known == nil {
		r.Known = map[string]bool{}
	}
	return r, err
}

// save replaces the file whole, so a crash leaves the old one.
func (r *record) save(path string) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (r *record) stage() string {
	switch {
	case r.Dropped != "":
		return "dropped: " + r.Dropped
	case r.Done && len(r.Cursor.Failed) > 0:
		return fmt.Sprintf("full, %d unreadable txs", len(r.Cursor.Failed))
	case r.Done:
		return "full"
	case r.Cursor.From.Before(r.Cursor.To):
		return "partial: " + r.Stop
	}
	return "not scanned: " + r.Stop
}

// span is the part of the window that was read.
func (r *record) span() (from, to time.Time) {
	to = r.Cursor.To
	from = to.Add(-window)
	if r.Cursor.From.After(from) {
		from = r.Cursor.From
	}
	return from, to
}

// dropReason is the first look: why the wallet can't be worth reading on, "" if it can.
func (r *record) dropReason(p compare.CopyOnlyParams, whole bool) string {
	from, to := r.span()
	priced, coins := 0, map[string]bool{}
	for _, t := range r.Trades {
		if model.Priced(t.Pool) {
			priced++
			coins[t.Mint] = true
		}
	}
	if perDay := float64(len(r.Trades)) / max(to.Sub(from).Hours()/24, minRateDays); perDay > maxPerDay {
		return fmt.Sprintf("%.0f trades a day", perDay)
	}
	if float64(priced) < minSolShare*float64(len(r.Trades)) || float64(priced) < minTradeTxs*float64(len(r.Known)) || priced == 0 {
		return fmt.Sprintf("%d pump/PumpSwap trades for SOL in %d txs, %d other trades", priced, len(r.Known), len(r.Trades)-priced)
	}
	need := minCoinsPart
	if whole {
		need = minCoins
	}
	if len(coins) < need {
		return fmt.Sprintf("only %d coins", len(coins))
	}
	holds, launched := map[string][]float64{}, map[string]bool{}
	copies, _ := compare.Replay(r.Trades, from, to, p)
	for _, c := range copies {
		launched[c.Mint] = launched[c.Mint] || c.Launch
		if c.Sold {
			holds[c.Mint] = append(holds[c.Mint], c.Last.Sub(c.At).Seconds())
		}
	}
	// Most coins, by more than chance (1.28 standard errors): neo. was out fast on 12 of 21
	// at first, and on fewer than half in all 30 days.
	most := func(k, n int) bool { return n >= minJudged && float64(k) > float64(n)/2+0.64*math.Sqrt(float64(n)) }
	launch, fast := 0, 0
	for _, l := range launched {
		if l {
			launch++
		}
	}
	for _, h := range holds {
		if compare.Median(h) < fastHold {
			fast++
		}
	}
	if n := len(launched); most(launch, n) {
		return fmt.Sprintf("launch buyer on %d of %d coins", launch, n)
	}
	if n := len(holds); most(fast, n) {
		return fmt.Sprintf("out within 60s on %d of %d coins", fast, n)
	}
	return ""
}

// purse is the run's credits, shared by the workers.
type purse struct {
	sync.Mutex
	back       *sync.Cond
	left, busy int
}

func newPurse(n int) *purse {
	p := &purse{left: n}
	p.back = sync.NewCond(p)
	return p
}

// take sets aside up to want credits, 0 if too few are left for a request. It waits for
// wallets being scanned to return what they don't use before it gives less than want.
func (p *purse) take(want int) int {
	p.Lock()
	defer p.Unlock()
	for p.left < want && p.busy > 0 {
		p.back.Wait()
	}
	n := min(want, p.left)
	if n < minGrant {
		return 0
	}
	p.left -= n
	p.busy++
	return n
}

func (p *purse) give(unused int) {
	p.Lock()
	p.left += unused
	p.busy--
	p.Unlock()
	p.back.Broadcast()
}

// pacer spaces out the requests of all workers.
type pacer struct {
	base http.RoundTripper
	tick *time.Ticker
}

func (p *pacer) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case <-p.tick.C:
		return p.base.RoundTrip(req)
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
}

type screener struct {
	dir, url  string
	perWallet int
	params    func(wallet string) compare.CopyOnlyParams
	base      http.RoundTripper
	quotes    quote.Source
	purse     *purse
}

// wallet reads what is still missing of c, within both caps, and sums it up.
func (s *screener) wallet(ctx context.Context, c candidate) (row, error) {
	path := filepath.Join(s.dir, c.Address+".json")
	r, err := loadRecord(path)
	if err != nil {
		return row{}, fmt.Errorf("%s: %w", path, err)
	}
	if want := s.perWallet - r.Credits; !r.Done && r.Dropped == "" && want >= minGrant {
		if ctx.Err() != nil {
			r.Stop = "interrupted"
		} else if n := s.purse.take(want); n == 0 {
			r.Stop = "credits for the run"
		} else {
			before := r.Credits
			err := s.scan(ctx, c.Address, r, n, path)
			s.purse.give(n - (r.Credits - before))
			if err != nil {
				return row{}, err
			}
		}
	}
	return summarize(c, r, s.params(c.Address)), nil
}

// scan reads on for at most n credits. The first look ends inside Bulk's own walk, by
// raising its budget or not: a second Scan would pay for the newest end again.
func (s *screener) scan(ctx context.Context, wallet string, r *record, n int, path string) error {
	p, before := s.params(wallet), r.Credits
	budget := &wallethistory.Budget{Base: s.base}
	setLimit := func() {
		budget.Limit = n - retryMargin
		if missing := stageTxs - len(r.Known) - len(r.Cursor.Failed); !r.Judged {
			budget.Limit = min(budget.Limit, budget.Spent()+max(1, (missing+99)/100)*pageCredits)
		}
		if r.Dropped != "" {
			budget.Limit = budget.Spent()
		}
	}
	setLimit()
	rpc := solana.NewRPC(s.url)
	rpc.Client.Transport = budget
	rpc.Client.Timeout = 2 * time.Minute // as cmd/wallethistory: pages are many MB
	b := wallethistory.Bulk{RPC: rpc, Budget: budget, TransfersOnly: true,
		// Credits are the limit, not pages.
		Scanner: &wallethistory.Scanner{Chain: rpc, Quotes: s.quotes, MaxPages: 1 << 30, Save: func(_ string, ts []model.Trade) error {
			r.Trades = append(r.Trades, ts...)
			return nil
		}},
		SaveCursor: func(c wallethistory.Cursor) error {
			r.Cursor, r.Credits = c, before+budget.Spent()
			if !r.Judged && len(r.Known)+len(c.Failed) >= stageTxs {
				r.Judged, r.Dropped = true, r.dropReason(p, false)
			}
			setLimit()
			return r.save(path)
		}}
	cov, err := b.Scan(ctx, wallet, time.Now().Add(-window), r.Known, r.Cursor)
	if err != nil {
		return err
	}
	r.Credits, r.Stop = before+budget.Spent(), cov.StopReason
	switch {
	case cov.StopReason == "":
		r.Done = true
		if !r.Judged {
			r.Judged, r.Dropped = true, r.dropReason(p, true)
		}
	case cov.StopReason == "call cap" && s.perWallet-r.Credits < minGrant:
		r.Stop = "credits per wallet"
	case cov.StopReason == "call cap":
		r.Stop = "credits for the run"
	}
	return r.save(path)
}

// row is one line of the ranking. early and late split the copies by when they opened.
type row struct {
	candidate
	model.CopyOnly
	stage                 string
	early                 *model.CopyOnly // nil: that part of the window was not read
	late                  model.CopyOnly
	exBest3, at5, at20    float64
	greenDays, activeDays int
	perDay                float64
	last                  time.Time
	credits               int
}

func summarize(c candidate, r *record, p compare.CopyOnlyParams) row {
	out := row{candidate: c, stage: r.stage(), credits: r.Credits}
	from, to := r.span()
	if !from.Before(to) || r.Cursor.From.Equal(r.Cursor.To) { // nothing read
		return out
	}
	// One replay, split after: a copy keeps its result wherever its sale falls.
	copies, leftOut := compare.Replay(r.Trades, from, to, p)
	out.CopyOnly = compare.Summarize(copies, leftOut, from, to, p)
	split := to.Add(-lateWindow)
	var early, late []compare.Copy
	days, coins := map[string]float64{}, map[string]float64{}
	for _, x := range copies {
		if x.At.Before(split) {
			early = append(early, x)
		} else {
			late = append(late, x)
		}
		days[x.At.UTC().Format(time.DateOnly)] += x.Got - x.Cost
		coins[x.Mint] += (x.Got - x.Cost) * p.SolUSD
	}
	if from.Before(split) {
		e := compare.Summarize(early, 0, from, split, p)
		out.early = &e
	} else {
		split = from
	}
	out.late = compare.Summarize(late, 0, split, to, p)
	for _, v := range days {
		if v > 0 {
			out.greenDays++
		}
	}
	out.activeDays = len(days)
	out.exBest3 = out.PnlUSD
	var best []float64
	for _, v := range coins {
		best = append(best, max(v, 0))
	}
	slices.SortFunc(best, func(a, b float64) int { return cmp.Compare(b, a) })
	for _, v := range best[:min(3, len(best))] {
		out.exBest3 -= v
	}
	n := 0
	for _, t := range r.Trades {
		if !t.ReceivedAt.Before(from) {
			n++
		}
		if t.ReceivedAt.After(out.last) {
			out.last = t.ReceivedAt
		}
	}
	out.perDay = float64(n) / out.Days
	p.Premium = 0.05
	out.at5 = compare.CopyOnly(r.Trades, from, to, p).PnlUSD
	p.Premium = 0.20
	out.at20 = compare.CopyOnly(r.Trades, from, to, p).PnlUSD
	return out
}

// rank orders by early profit without the best coin, fully read wallets first. The late
// columns stay out of it, or they could not confirm anything.
func rank(rows []row) {
	group := func(r row) int {
		return slices.IndexFunc([]string{"full", "partial", "dropped", ""}, func(s string) bool { return strings.HasPrefix(r.stage, s) })
	}
	slices.SortStableFunc(rows, func(a, b row) int {
		if c := cmp.Compare(group(a), group(b)); c != 0 {
			return c
		}
		if a.early == nil || b.early == nil {
			switch {
			case a.early != nil:
				return -1
			case b.early != nil:
				return 1
			}
			return 0
		}
		return cmp.Compare(b.early.PnlExBestUSD, a.early.PnlExBestUSD)
	})
}

const workers = 6 // wallets scanned at once: big pages take seconds to arrive

// Run screens cands and writes the ranking to out. It returns the credits spent.
func Run(ctx context.Context, url string, cands []candidate, dir, out string, maxCredits, perWallet int, rps float64, quotes quote.Source, params func(string) compare.CopyOnlyParams) (int, error) {
	s := &screener{dir: dir, url: url, perWallet: perWallet, quotes: quotes, params: params,
		base: &pacer{http.DefaultTransport, time.NewTicker(time.Duration(float64(time.Second) / rps))}, purse: newPurse(maxCredits)}
	rows, errs := make([]row, len(cands)), make([]error, len(cands))
	next := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range next {
				r, err := s.wallet(ctx, cands[i])
				if err != nil {
					errs[i] = fmt.Errorf("cache: %w", err)
					continue
				}
				rows[i] = r
				fmt.Printf("%d/%d %s %s, %.1f days, %d copies, %d credits\n", i+1, len(cands), r.Address, r.stage, r.Days, r.Copies, r.credits)
			}
		})
	}
	for i := range cands {
		next <- i
	}
	close(next)
	wg.Wait()
	spent := maxCredits - s.purse.left
	if err := errors.Join(errs...); err != nil {
		return spent, err
	}
	return spent, writeRows(out, rows)
}

// Wallet screens one address for at most credits. dropped says why it was not read to the
// end, "" if it was or its credits ran out. An error means the chain could not be read.
func Wallet(ctx context.Context, url, address string, credits int, base http.RoundTripper, quotes quote.Source, p compare.CopyOnlyParams) (est model.CopyOnly, dropped string, spent int, err error) {
	dir, err := os.MkdirTemp("", "screen")
	if err != nil {
		return est, "", 0, err
	}
	defer os.RemoveAll(dir)
	s := &screener{dir: dir, url: url, perWallet: credits, base: base, quotes: quotes, purse: newPurse(credits),
		params: func(string) compare.CopyOnlyParams { return p }}
	r, err := s.wallet(ctx, candidate{Address: address})
	spent = credits - s.purse.left
	if err != nil {
		return est, "", spent, err
	}
	if _, why, ok := strings.Cut(r.stage, "dropped: "); ok {
		return r.CopyOnly, why, spent, nil
	}
	if r.stage != "full" && !strings.HasSuffix(r.stage, ": credits per wallet") {
		return est, "", spent, errors.New(r.stage)
	}
	return r.CopyOnly, "", spent, nil
}
