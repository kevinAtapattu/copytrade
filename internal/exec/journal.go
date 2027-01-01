package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

const journalKey = "exec_journal"

// journalKeep is how long a finished order is remembered, so the same trade
// redelivered by the stream isn't sent again.
const journalKeep = 48 * time.Hour

var (
	// ErrUncertain means a tx was sent and may have traded. Never send the order
	// again; ask Live.Resolve until it knows.
	ErrUncertain = errors.New("outcome unknown")
	// ErrDuplicate means this order ID was already sent. Nothing was sent now.
	ErrDuplicate = errors.New("order already sent")
	// ErrUnresolved means another order with the same Key is running or uncertain.
	// Nothing was sent; it can be tried again later.
	ErrUnresolved = errors.New("an earlier order is not resolved")
)

// Entry states.
const (
	EntryPending = "pending" // about to be sent or sent, outcome unknown
	EntryLanded  = "landed"  // filled, Result known, not saved by the executor yet
	EntryDone    = "done"    // saved by the executor
)

// Entry is one order as saved before its tx is sent.
type Entry struct {
	ID        string          `json:"id"`
	Key       string          `json:"key"`
	Mint      string          `json:"mint"`
	Side      string          `json:"side"`
	Meta      json.RawMessage `json:"meta,omitempty"` // Order.Meta
	Signature string          `json:"signature"`
	Blockhash string          `json:"blockhash"`
	SentAt    time.Time       `json:"sent_at"`
	State     string          `json:"state"`
	Result    Result          `json:"result"`
}

// Settings is the part of store.Store the journal needs.
type Settings interface {
	GetSetting(ctx context.Context, key string) (string, bool, error)
	SetSetting(ctx context.Context, key, value string) error
}

// Journal saves every live order before it is sent, so a crash or a lost answer
// never leaves a trade nobody knows about, and no order is sent twice.
// shortcut: one settings row written by one process; give it a table when several
// executors trade at once.
type Journal struct {
	st      Settings
	mu      sync.Mutex
	entries map[string]Entry  // by ID
	active  map[string]string // ID -> Key of orders being executed or resolved now
}

// OpenJournal loads the journal. On error don't trade: earlier orders are unknown.
func OpenJournal(ctx context.Context, st Settings) (*Journal, error) {
	j := &Journal{st: st, entries: map[string]Entry{}, active: map[string]string{}}
	v, ok, err := st.GetSetting(ctx, journalKey)
	if err != nil {
		return nil, fmt.Errorf("load order journal: %w", err)
	}
	if ok {
		if err := json.Unmarshal([]byte(v), &j.entries); err != nil {
			return nil, fmt.Errorf("read order journal: %w", err)
		}
		if j.entries == nil {
			return nil, errors.New("read order journal: null")
		}
	}
	return j, nil
}

// Unfinished lists pending and landed orders, oldest first, except those running now.
func (j *Journal) Unfinished() []Entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []Entry
	for id, e := range j.entries {
		if _, busy := j.active[id]; !busy && e.State != EntryDone {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b Entry) int { return a.SentAt.Compare(b.SentAt) })
	return out
}

// Done marks a landed order as saved. Call it after the fill and position are
// stored. An order that isn't landed is left alone.
func (j *Journal) Done(ctx context.Context, id string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	e, ok := j.entries[id]
	if !ok || e.State != EntryLanded {
		return nil
	}
	e.State = EntryDone
	j.entries[id] = e
	return j.saveLocked(ctx)
}

// claim reserves an order while it runs. Resolving an order is the one case
// where it may already be in the journal.
func (j *Journal) claim(id, key string, resolving bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if id == "" || key == "" {
		return errors.New("live order needs an ID and a Key")
	}
	if _, busy := j.active[id]; busy {
		return fmt.Errorf("%w: %s is running", ErrUnresolved, id)
	}
	if !resolving {
		if e, ok := j.entries[id]; ok {
			return fmt.Errorf("%w: %s is %s (tx %s)", ErrDuplicate, id, e.State, e.Signature)
		}
		for _, k := range j.active {
			if k == key {
				return fmt.Errorf("%w: one is running", ErrUnresolved)
			}
		}
		for _, e := range j.entries {
			if e.Key == key && e.State == EntryPending {
				return fmt.Errorf("%w: tx %s", ErrUnresolved, e.Signature)
			}
		}
	}
	j.active[id] = key
	return nil
}

func (j *Journal) release(id string) {
	j.mu.Lock()
	delete(j.active, id)
	j.mu.Unlock()
}

// begin saves e as pending. On error the tx must not be sent.
func (j *Journal) begin(ctx context.Context, e Entry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	for id, old := range j.entries {
		if old.State == EntryDone && time.Since(old.SentAt) > journalKeep {
			delete(j.entries, id)
		}
	}
	e.State = EntryPending
	j.entries[e.ID] = e
	if err := j.saveLocked(ctx); err != nil {
		delete(j.entries, e.ID) // an earlier try of this order was already proven dead
		return fmt.Errorf("order not sent, journal not saved: %w", err)
	}
	return nil
}

// settle saves how an order ended: landed with r, still pending when uncertain,
// or dropped because it never traded. If the save fails, a restart finds the
// order still pending and resolves it again.
func (j *Journal) settle(ctx context.Context, id string, r Result, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	e, ok := j.entries[id]
	if !ok || errors.Is(err, ErrUncertain) {
		return
	}
	if err == nil {
		e.State, e.Result = EntryLanded, r
		j.entries[id] = e
	} else {
		delete(j.entries, id)
	}
	if err := j.saveLocked(context.WithoutCancel(ctx)); err != nil {
		slog.Error("save order journal", "order", id, "err", err)
	}
}

func (j *Journal) get(id string) (Entry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	e, ok := j.entries[id]
	return e, ok
}

func (j *Journal) saveLocked(ctx context.Context) error {
	b, err := json.Marshal(j.entries)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return j.st.SetSetting(ctx, journalKey, string(b))
}
