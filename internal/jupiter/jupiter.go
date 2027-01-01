// Package jupiter prices and finds swaps with Jupiter's free API.
package jupiter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrNoRoute: nobody will swap the pair now.
var ErrNoRoute = errors.New("no route")

// Quote is what a swap of the asked amount would give.
type Quote struct {
	OutAmount uint64
	raw       json.RawMessage // the whole answer, which Swap needs back
}

// Jupiter calls the free swap API, at most one request per Gap across all callers.
type Jupiter struct {
	Base        string // e.g. https://lite-api.jup.ag/swap/v1
	SlippageBps int
	Gap         time.Duration
	HTTP        *http.Client

	mu   sync.Mutex
	next time.Time
}

func NewJupiter(base string) *Jupiter {
	return &Jupiter{Base: strings.TrimRight(base, "/"), SlippageBps: 1000, Gap: 400 * time.Millisecond,
		HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// wait blocks until this caller's turn under the shared rate limit.
func (j *Jupiter) wait(ctx context.Context) error {
	j.mu.Lock()
	now := time.Now()
	at := j.next
	if at.Before(now) {
		at = now
	}
	j.next = at.Add(j.Gap)
	j.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(at)):
		return nil
	}
}

// Quote prices a swap. Amounts are raw units (lamports for SOL). It tries once more
// when Jupiter is busy or unreachable.
func (j *Jupiter) Quote(ctx context.Context, inMint, outMint string, amount uint64) (Quote, error) {
	q := url.Values{"inputMint": {inMint}, "outputMint": {outMint}, "amount": {strconv.FormatUint(amount, 10)},
		"slippageBps": {strconv.Itoa(j.SlippageBps)}}
	u := j.Base + "/quote?" + q.Encode()
	data, again, err := j.do(ctx, http.MethodGet, u, nil)
	if again {
		select {
		case <-ctx.Done():
			return Quote{}, ctx.Err()
		case <-time.After(time.Second):
		}
		data, _, err = j.do(ctx, http.MethodGet, u, nil)
	}
	if err != nil {
		return Quote{}, fmt.Errorf("jupiter quote: %w", err)
	}
	var r struct {
		OutAmount uint64 `json:"outAmount,string"`
	}
	if err := json.Unmarshal(data, &r); err != nil || r.OutAmount == 0 {
		return Quote{}, fmt.Errorf("jupiter quote: no output amount: %.200s", data)
	}
	return Quote{OutAmount: r.OutAmount, raw: data}, nil
}

// Swap builds the unsigned transaction for q, for owner to sign, paying at most
// maxPriority lamports of priority fee. It only builds: nothing is sent. It is not
// tried again here, since a later try should start from a new quote.
func (j *Jupiter) Swap(ctx context.Context, q Quote, owner string, maxPriority int64) ([]byte, error) {
	body, _ := json.Marshal(map[string]any{"quoteResponse": q.raw, "userPublicKey": owner, "wrapAndUnwrapSol": true,
		"dynamicComputeUnitLimit": true, "prioritizationFeeLamports": map[string]any{"priorityLevelWithMaxLamports": map[string]any{
			"maxLamports": maxPriority, "priorityLevel": "veryHigh"}}})
	data, _, err := j.do(ctx, http.MethodPost, j.Base+"/swap", body)
	if err != nil {
		return nil, fmt.Errorf("jupiter swap: %w", err)
	}
	var r struct {
		SwapTransaction []byte `json:"swapTransaction"` // base64
	}
	if err := json.Unmarshal(data, &r); err != nil || len(r.SwapTransaction) == 0 {
		return nil, fmt.Errorf("jupiter swap: no transaction: %.200s", data)
	}
	return r.SwapTransaction, nil
}

// do makes one request. again: it failed in a way that may pass.
func (j *Jupiter) do(ctx context.Context, method, u string, body []byte) (data []byte, again bool, err error) {
	if err := j.wait(ctx); err != nil {
		return nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := j.HTTP.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, true, err
	}
	if resp.StatusCode == http.StatusBadRequest && (bytes.Contains(data, []byte("NO_ROUTES_FOUND")) || bytes.Contains(data, []byte("TOKEN_NOT_TRADABLE"))) {
		return nil, false, fmt.Errorf("%w: %.200s", ErrNoRoute, data)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500, fmt.Errorf("%s: %.200s", resp.Status, data)
	}
	return data, false, nil
}

// Symbol is the short name of a token, like NVDAx. "" if Jupiter doesn't know it.
func (j *Jupiter) Symbol(ctx context.Context, mint string) (string, error) {
	u, err := url.Parse(j.Base)
	if err != nil {
		return "", err
	}
	u.Path, u.RawQuery = "/tokens/v2/search", url.Values{"query": {mint}}.Encode()
	data, _, err := j.do(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("jupiter tokens: %w", err)
	}
	var found []struct {
		ID     string `json:"id"`
		Symbol string `json:"symbol"`
	}
	if err := json.Unmarshal(data, &found); err != nil {
		return "", err
	}
	for _, t := range found {
		if t.ID == mint {
			return t.Symbol, nil
		}
	}
	return "", nil
}
