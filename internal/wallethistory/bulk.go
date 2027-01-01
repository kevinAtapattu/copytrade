package wallethistory

import (
	"context"
	"errors"
	"time"

	"copytrade/internal/pumpswap"
	"copytrade/internal/solana"
)

const (
	poolBatch = 100 // getMultipleAccounts takes at most 100 addresses
	// tipOverlap is read again when a scan resumes: the newest txs can be listed late.
	tipOverlap = 5 * time.Minute
)

// Cursor is the unbroken range a wallet's bulk scans have read so far.
type Cursor struct {
	From   time.Time        `json:"from"`
	To     time.Time        `json:"to"`
	Failed map[string]int64 `json:"failed,omitempty"` // block times of txs in it that could not be decoded
}

// Bulk reads a wallet's history with Helius's getTransactionsForAddress, which returns
// whole transactions, so one request does the work of up to 2000.
type Bulk struct {
	*Scanner
	RPC    *solana.RPC
	Budget *Budget // the one under RPC; its Limit is in credits here
	// TransfersOnly skips txs that moved no token of the wallet. Every trade we keep
	// moves one, so this drops only spam, as far as Helius's index is right.
	TransfersOnly bool
	SaveCursor    func(Cursor) error // called after each page, once its txs are saved
}

// Scan extends cur to cover since..now: first its newer end, oldest first, then its
// older end, newest first. Either way the range stays unbroken wherever it stops. It
// adds the txs it saves to known. The error is a Save failure, as in Scanner.Scan.
func (b *Bulk) Scan(ctx context.Context, wallet string, since time.Time, known map[string]bool, cur Cursor) (Coverage, error) {
	now := time.Now().UTC().Truncate(time.Second) // block times are whole seconds
	since = since.Truncate(time.Second)
	if cur.To.Before(since) {
		cur = Cursor{From: now, To: now}
	}
	if cur.Failed == nil {
		cur.Failed = map[string]int64{}
	}
	cov := Coverage{Wallet: wallet, RequestedFrom: since, TransfersOnly: b.TransfersOnly}
	pages := 0
	var err error
	if cur.To.Before(now) {
		err = b.walk(ctx, wallet, solana.AddressQuery{From: cur.To.Add(-tipOverlap), To: now, OldestFirst: true}, known, &cur, &cov, &pages)
	}
	if err == nil && cov.StopReason == "" && cur.From.After(since) {
		err = b.walk(ctx, wallet, solana.AddressQuery{From: since, To: cur.From}, known, &cur, &cov, &pages)
	}
	cov.RunAt = cur.To
	if cur.From.Before(cur.To) {
		from := cur.From
		if from.Before(since) {
			from = since
		}
		cov.CoveredFrom = &from
	}
	for _, at := range cur.Failed {
		if at >= since.Unix() {
			cov.TxErrors++
		}
	}
	cov.Complete = cov.StopReason == "" && cov.TxErrors == 0
	return cov, err
}

// walk reads q page by page, moving cur's end along. Why it stopped early is in cov.
func (b *Bulk) walk(ctx context.Context, wallet string, q solana.AddressQuery, known map[string]bool, cur *Cursor, cov *Coverage, pages *int) error {
	q.TransfersOnly = b.TransfersOnly
	for {
		if *pages >= b.MaxPages {
			cov.StopReason = "page cap"
			return nil
		}
		// 10 credits per 100 txs, and 1 to look up their pools.
		q.Limit = min(pageSize, (b.Budget.Limit-b.Budget.Spent())/11*100)
		if q.Limit <= 0 {
			cov.StopReason = stopReason(ctx, ErrCallCap)
			return nil
		}
		*pages++
		txs, next, err := b.RPC.GetTransactionsForAddress(ctx, wallet, q)
		var refused *solana.RPCError
		switch {
		case err == nil:
			b.Budget.Extra += credits(len(txs)) - 1
		case !errors.As(err, &refused) && !errors.Is(err, solana.ErrRateLimited):
			b.Budget.Extra += credits(q.Limit) - 1 // the answer was lost, maybe after it was billed
		}
		if err == nil {
			err = b.loadPools(ctx, wallet, txs, known)
		}
		if err != nil {
			cov.StopReason = stopReason(ctx, err)
			return nil
		}
		for i := range txs {
			tx := &txs[i]
			sig := tx.Signature()
			cov.Signatures++
			if !known[sig] {
				ts, err := b.trades(ctx, txReader{b.RPC, tx}, wallet, solana.SigInfo{Signature: sig, BlockTime: tx.BlockTime})
				if err != nil {
					cur.Failed[sig] = tx.BlockTime
					continue
				}
				if err := b.Save(sig, ts); err != nil {
					return err
				}
				known[sig] = true
				cov.Trades += len(ts)
			}
			delete(cur.Failed, sig)
		}
		// Resuming includes the end's own second: the next page can hold more of it.
		end := q.From
		if q.OldestFirst {
			end = q.To
		}
		if next != "" {
			end = time.Time{}
			if len(txs) > 0 {
				end = time.Unix(txs[len(txs)-1].BlockTime, 0).UTC()
			}
		}
		switch {
		case end.IsZero():
		case q.OldestFirst && end.After(cur.To):
			cur.To = end
		case !q.OldestFirst && end.Before(cur.From):
			cur.From = end
		}
		if err := b.SaveCursor(*cur); err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		q.Page = next
	}
}

// credits is Helius's price for a page of n full transactions.
func credits(n int) int { return max(1, (n+99)/100) * 10 }

// loadPools caches the PumpSwap pools the wallet traded on in txs, so that decoding
// them needs no requests. It also rejects a page with an unusable tx.
func (b *Bulk) loadPools(ctx context.Context, wallet string, txs []solana.FullTx, known map[string]bool) error {
	if b.pools == nil {
		b.pools = map[string][]byte{}
	}
	var need []string
	seen := map[string]bool{}
	for i := range txs {
		sig := txs[i].Signature()
		if sig == "" || txs[i].BlockTime <= 0 {
			return errors.New("transaction without a signature or block time")
		}
		if known[sig] {
			continue
		}
		ev, err := txs[i].Events()
		if err != nil {
			continue // counted as unreadable when it is decoded
		}
		for _, e := range pumpswap.EventsFromTx(ev) {
			if _, ok := b.pools[e.Pool]; e.User == wallet && !ok && !seen[e.Pool] {
				seen[e.Pool] = true
				need = append(need, e.Pool)
			}
		}
	}
	for len(need) > 0 {
		n := min(poolBatch, len(need))
		datas, err := b.RPC.GetMultipleAccounts(ctx, need[:n])
		if err != nil {
			return err
		}
		for i, d := range datas {
			b.pools[need[i]] = d
		}
		need = need[n:]
	}
	return nil
}

// txReader answers questions about one tx that is already here.
type txReader struct {
	*solana.RPC
	tx *solana.FullTx
}

func (t txReader) GetTxEvents(context.Context, string) (solana.TxEvents, error) { return t.tx.Events() }

func (t txReader) GetBalanceChange(_ context.Context, _, owner, mint string) (solana.BalanceChange, error) {
	return t.tx.BalanceChange(owner, mint)
}
