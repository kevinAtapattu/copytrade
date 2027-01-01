package solana

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGetTransactionsForAddress(t *testing.T) {
	var got, answer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		fmt.Fprint(w, answer)
	}))
	defer srv.Close()
	rpc := NewRPC(srv.URL)
	q := AddressQuery{From: time.Unix(10, 0), To: time.Unix(20, 0), Limit: 100}

	// OWNER and the invoked program both come from a lookup table.
	answer = `{"result":{"data":[{"slot":5,"blockTime":15,"transaction":{"signatures":["SIG"],"message":{"accountKeys":["PAYER"]}},
		"meta":{"err":null,"fee":5000,"preBalances":[9,1000000000,0],"postBalances":[9,3000000000,0],"logMessages":["hi"],
		"loadedAddresses":{"writable":["OWNER"],"readonly":["PROG"]},
		"innerInstructions":[{"index":0,"instructions":[{"programIdIndex":2,"data":"2g"}]}],
		"preTokenBalances":[],"postTokenBalances":[{"accountIndex":1,"mint":"M","owner":"OWNER","uiTokenAmount":{"uiAmountString":"7"}}]}}],
		"paginationToken":"5:0"}}`
	txs, next, err := rpc.GetTransactionsForAddress(context.Background(), "ADDR", q)
	if err != nil || len(txs) != 1 || next != "5:0" || txs[0].Signature() != "SIG" || txs[0].BlockTime != 15 {
		t.Fatalf("%+v %q %v", txs, next, err)
	}
	if ev, err := txs[0].Events(); err != nil || len(ev.InnerPrograms) != 1 || ev.InnerPrograms[0] != "PROG" {
		t.Fatalf("events %+v, %v", ev, err)
	}
	if bc, err := txs[0].BalanceChange("OWNER", "M"); err != nil || bc.SolDelta != 2 || bc.TokenAfter != 7 {
		t.Fatalf("balance %+v, %v", bc, err)
	}
	want := `{"id":1,"jsonrpc":"2.0","method":"getTransactionsForAddress","params":["ADDR",{"commitment":"finalized","encoding":"json",` +
		`"filters":{"blockTime":{"gte":10,"lte":20},"status":"succeeded"},"limit":100,"maxSupportedTransactionVersion":1,"sortOrder":"desc","transactionDetails":"full"}]}`
	if got != want {
		t.Fatalf("request\n%s\nwant\n%s", got, want)
	}

	answer = `{"result":{"data":[],"paginationToken":null}}`
	q.OldestFirst, q.TransfersOnly, q.Page = true, true, "5:0"
	if txs, next, err = rpc.GetTransactionsForAddress(context.Background(), "ADDR", q); err != nil || len(txs) != 0 || next != "" {
		t.Fatalf("last page: %v %q %v", txs, next, err)
	}
	var req struct {
		Params []json.RawMessage `json:"params"`
	}
	var opts struct {
		SortOrder, PaginationToken string
		Filters                    struct{ TokenTransfer struct{ Direction string } }
	}
	_ = json.Unmarshal([]byte(got), &req)
	if err := json.Unmarshal(req.Params[1], &opts); err != nil || opts.SortOrder != "asc" || opts.PaginationToken != "5:0" || opts.Filters.TokenTransfer.Direction != "any" {
		t.Fatalf("options %+v, %v", opts, err)
	}

	answer = `{"result":null}`
	if _, _, err = rpc.GetTransactionsForAddress(context.Background(), "ADDR", q); err == nil {
		t.Fatal("a null result read as an empty history")
	}
}
