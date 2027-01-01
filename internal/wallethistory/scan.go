// Package wallethistory reads tracked wallets' past trades from the chain into
// tables of their own. Nothing here touches target_trades, the bus or the
// simulator, so a backfill can't create copies, scores or orders.
package wallethistory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"copytrade/internal/model"
	"copytrade/internal/quote"
	"copytrade/internal/solana"
	"copytrade/internal/source"
)

// ErrCallCap is returned instead of sending a request once the cap is used up.
var ErrCallCap = errors.New("rpc call cap reached")

// Budget is an http.RoundTripper that caps requests. It sits under the RPC client
// so its 429 retries count too. Not safe for concurrent use; the scan is serial.
type Budget struct {
	Base        http.RoundTripper
	Used, Limit int
	// Extra is what requests cost beyond one credit each. Only Bulk adds to it, which
	// makes Limit a cap on credits.
	Extra int
}

// Spent is what counts against Limit.
func (b *Budget) Spent() int { return b.Used + b.Extra }

func (b *Budget) RoundTrip(req *http.Request) (*http.Response, error) {
	if b.Spent() >= b.Limit {
		return nil, ErrCallCap
	}
	b.Used++
	return b.Base.RoundTrip(req)
}

// Coverage says how much of the requested window one run really read.
type Coverage struct {
	Wallet        string
	RunAt         time.Time // scan start, or where Bulk got to: the run covers CoveredFrom..RunAt
	RequestedFrom time.Time
	CoveredFrom   *time.Time // nil = nothing scanned
	Complete      bool       // reached RequestedFrom with no tx errors
	StopReason    string     // why the scan ended early; "" = it didn't
	Signatures    int
	Trades        int
	TxErrors      int // txs that could not be read: gaps inside the covered range
	RPCCalls      int // set by the caller, from Budget.Used
	// TransfersOnly: only txs that moved a token of the wallet were asked for, so the
	// rest of the range was never looked at.
	TransfersOnly bool
}

const (
	pageSize = 1000
	// maxErrorRun stops a wallet when the provider is down rather than burn the cap.
	maxErrorRun = 5
)

// Scanner walks a wallet's signatures newest first, decoding as it goes, so a
// scan that hits a cap still leaves an unbroken range up to now.
type Scanner struct {
	Chain    source.ChainReader
	Quotes   quote.Source // prices coins that trade in another token than SOL
	MaxPages int          // getSignaturesForAddress pages of 1000 per wallet
	// Save stores one fully read tx and its trades, often none. An error ends the scan.
	Save func(sig string, ts []model.Trade) error

	pools map[string][]byte // pool accounts, kept for the whole run
}

// Scan reads wallet's trades since the given time. known holds signatures
// of txs already read, which are not fetched again. The error is a Save failure; RPC
// trouble is reported in the Coverage.
func (s *Scanner) Scan(ctx context.Context, wallet string, since time.Time, known map[string]bool) (Coverage, error) {
	cov := Coverage{Wallet: wallet, RunAt: time.Now().UTC(), RequestedFrom: since}
	stop := func(err error) (Coverage, error) {
		cov.StopReason = stopReason(ctx, err)
		return cov, nil
	}
	before, errorRun := "", 0
	for page := 0; ; page++ {
		if page >= s.MaxPages {
			cov.StopReason = "page cap"
			return cov, nil
		}
		sigs, err := s.Chain.GetSignaturesForAddress(ctx, wallet, before, pageSize)
		if err != nil {
			return stop(err)
		}
		for _, si := range sigs {
			at := time.Unix(si.BlockTime, 0).UTC()
			if si.BlockTime > 0 && at.Before(since) {
				return finish(cov), nil
			}
			if si.Err == nil && !known[si.Signature] {
				trades, err := s.trades(ctx, s.Chain, wallet, si)
				switch {
				case err == nil:
					errorRun = 0
					if err := s.Save(si.Signature, trades); err != nil {
						return cov, err
					}
					cov.Trades += len(trades)
				case errors.Is(err, ErrCallCap) || ctx.Err() != nil:
					return stop(err)
				default:
					cov.TxErrors++
					if errorRun++; errorRun == maxErrorRun {
						return stop(err)
					}
				}
			}
			cov.Signatures++
			if si.BlockTime > 0 {
				cov.CoveredFrom = &at
			}
		}
		if len(sigs) < pageSize {
			return finish(cov), nil // the wallet has no older txs
		}
		before = sigs[len(sigs)-1].Signature
	}
}

func stopReason(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, ErrCallCap):
		return "call cap"
	case ctx.Err() != nil:
		return "interrupted"
	}
	return "rpc error: " + Redact(err)
}

func finish(cov Coverage) Coverage {
	cov.CoveredFrom = &cov.RequestedFrom
	cov.Complete = cov.TxErrors == 0
	return cov
}

// trades decodes one tx exactly as the live stream does. It is all or nothing: a
// trade that can't be resolved fails the tx, so a later run reads it again.
func (s *Scanner) trades(ctx context.Context, chain source.ChainReader, wallet string, si solana.SigInfo) ([]model.Trade, error) {
	tx, err := chain.GetTxEvents(ctx, si.Signature)
	if err != nil || tx.Failed {
		return nil, err
	}
	at := tx.BlockTime
	if si.BlockTime > 0 {
		at = time.Unix(si.BlockTime, 0)
	}
	if at.Unix() <= 0 {
		return nil, errors.New("transaction has no block time")
	}
	if s.pools == nil {
		s.pools = map[string][]byte{}
	}
	// A fresh Helius per tx: it drops a trade whose pool it can't read and only
	// says so in Stats.
	pr := &poolReader{ChainReader: chain, cache: s.pools}
	h := source.NewHelius("", pr, 0)
	h.Quotes = s.Quotes
	all := h.TradesFromTx(ctx, si.Signature, wallet, tx, at)
	if msg := h.Stats().LastError; msg != "" {
		if pr.err != nil {
			return nil, pr.err
		}
		return nil, errors.New(msg)
	}
	var out []model.Trade
	for _, t := range all {
		bc, err := chain.GetBalanceChange(ctx, si.Signature, wallet, t.Mint)
		if err != nil {
			return nil, err
		}
		if math.Abs(bc.TokenDelta) < t.TokenAmount*0.01 {
			continue // a routing hop, same rule as source.Helius
		}
		// Accounts the tx didn't touch are not counted: their balance back then is
		// unknown, and the stream's fix (reading them now) is wrong for old trades.
		t.NewTokenBalance = bc.TokenAfter
		out = append(out, t)
	}
	return out, nil
}

// poolReader caches pool accounts across txs and keeps the last read error.
type poolReader struct {
	source.ChainReader
	cache map[string][]byte
	err   error
}

func (p *poolReader) GetMultipleAccounts(ctx context.Context, addrs []string) ([][]byte, error) {
	key := strings.Join(addrs, ",")
	if d, ok := p.cache[key]; ok { // nil: the account doesn't exist, asking again won't help
		return [][]byte{d}, nil
	}
	datas, err := p.ChainReader.GetMultipleAccounts(ctx, addrs)
	if err != nil {
		p.err = err
		return nil, err
	}
	if len(addrs) == 1 && len(datas) == 1 {
		p.cache[key] = datas[0]
	}
	return datas, nil
}

// Redact formats an RPC error without the request URL, which holds the API key.
func Redact(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Sprintf("request failed: %v", ue.Err)
	}
	return err.Error()
}
