package solana

import (
	"context"
	"encoding/json"
	"time"

	"github.com/mr-tron/base58"
)

// FullTx is one transaction as getTransaction and getTransactionsForAddress return
// it, in json or jsonParsed encoding.
type FullTx struct {
	BlockTime int64 `json:"blockTime"`
	Meta      *struct {
		Err               any      `json:"err"`
		Fee               uint64   `json:"fee"`
		PreBalances       []uint64 `json:"preBalances"`
		PostBalances      []uint64 `json:"postBalances"`
		PreToken          []tokBal `json:"preTokenBalances"`
		PostToken         []tokBal `json:"postTokenBalances"`
		LogMessages       []string `json:"logMessages"`
		InnerInstructions []struct {
			Instructions []struct {
				ProgramIDIndex int    `json:"programIdIndex"`
				Data           string `json:"data"`
			} `json:"instructions"`
		} `json:"innerInstructions"`
		// Accounts from lookup tables. Only json encoding has them here; jsonParsed
		// lists them in accountKeys.
		Loaded struct {
			Writable []string `json:"writable"`
			Readonly []string `json:"readonly"`
		} `json:"loadedAddresses"`
	} `json:"meta"`
	Transaction struct {
		Signatures []string `json:"signatures"`
		Message    struct {
			AccountKeys []accountKey `json:"accountKeys"`
		} `json:"message"`
	} `json:"transaction"`
}

// accountKey is a plain string in json encoding, an object in jsonParsed.
type accountKey string

func (k *accountKey) UnmarshalJSON(b []byte) error {
	if b[0] != '{' {
		return json.Unmarshal(b, (*string)(k))
	}
	var o struct {
		Pubkey string `json:"pubkey"`
	}
	err := json.Unmarshal(b, &o)
	*k = accountKey(o.Pubkey)
	return err
}

// keys lists every account in the order balances and instructions index them.
func (tx *FullTx) keys() []string {
	var out []string
	for _, k := range tx.Transaction.Message.AccountKeys {
		out = append(out, string(k))
	}
	return append(append(out, tx.Meta.Loaded.Writable...), tx.Meta.Loaded.Readonly...)
}

// Signature is the tx id, "" if the node left it out.
func (tx *FullTx) Signature() string {
	if len(tx.Transaction.Signatures) == 0 {
		return ""
	}
	return tx.Transaction.Signatures[0]
}

// Events needs a tx fetched with json encoding: jsonParsed has no program indexes.
func (tx *FullTx) Events() (TxEvents, error) {
	if tx.Meta == nil {
		return TxEvents{}, ErrTxNotFound
	}
	ev := TxEvents{Signature: tx.Signature(), BlockTime: time.Unix(tx.BlockTime, 0).UTC(), Logs: tx.Meta.LogMessages, Failed: tx.Meta.Err != nil}
	keys := tx.keys()
	if len(keys) > 0 {
		ev.Signer = keys[0]
	}
	for _, ii := range tx.Meta.InnerInstructions {
		for _, in := range ii.Instructions {
			if b, err := base58.Decode(in.Data); err == nil {
				prog := ""
				if in.ProgramIDIndex >= 0 && in.ProgramIDIndex < len(keys) {
					prog = keys[in.ProgramIDIndex]
				}
				ev.InnerData = append(ev.InnerData, b)
				ev.InnerPrograms = append(ev.InnerPrograms, prog)
			}
		}
	}
	return ev, nil
}

// AddressQuery selects a page of an address's successful transactions.
type AddressQuery struct {
	From, To      time.Time // block time, both ends included, whole seconds
	OldestFirst   bool
	TransfersOnly bool   // only txs that moved a token in or out of the address
	Limit         int    // at most 1000
	Page          string // token from the previous page; the rest must not change
}

// GetTransactionsForAddress is Helius's own method: full transactions in one call,
// 10 credits per 100 returned (10 minimum). An empty next page means there are no more.
func (r *RPC) GetTransactionsForAddress(ctx context.Context, addr string, q AddressQuery) (txs []FullTx, next string, err error) {
	filters := map[string]any{"status": "succeeded", "blockTime": map[string]any{"gte": q.From.Unix(), "lte": q.To.Unix()}}
	if q.TransfersOnly {
		// Helius takes this filter at finalized commitment only.
		filters["tokenTransfer"] = map[string]any{"direction": "any"}
	}
	opts := map[string]any{"transactionDetails": "full", "encoding": "json", "maxSupportedTransactionVersion": 1,
		"commitment": "finalized", "sortOrder": "desc", "limit": q.Limit, "filters": filters}
	if q.OldestFirst {
		opts["sortOrder"] = "asc"
	}
	if q.Page != "" {
		opts["paginationToken"] = q.Page
	}
	// A pointer, so a null result is not taken for an empty history.
	var res *struct {
		Data []FullTx `json:"data"`
		Next string   `json:"paginationToken"`
	}
	if err := r.call(ctx, "getTransactionsForAddress", []any{addr, opts}, &res); err != nil {
		return nil, "", err
	}
	if res == nil || res.Data == nil {
		return nil, "", &RPCError{Method: "getTransactionsForAddress", Message: "no data in the answer"}
	}
	return res.Data, res.Next, nil
}
