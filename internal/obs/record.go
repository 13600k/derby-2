// Package obs records what happened to each request, and counts it.
package obs

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/13600k/derby-2/internal/guard"
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/store"
)

// Record is one request from an agent. It never holds prompt text.
type Record struct {
	ID         string    `json:"id"`
	At         time.Time `json:"at"`
	KeyID      string    `json:"key_id"`
	Model      string    `json:"model"`
	API        string    `json:"api"`
	Session    string    `json:"session"`
	Agent      string    `json:"agent"`
	Parent     string    `json:"parent"`
	Client     string    `json:"client"`
	Member     string    `json:"member"` // the member that answered, or was tried last
	Status     int       `json:"status"`
	Class      string    `json:"class"` // the failure, empty when it worked
	Stop       string    `json:"stop"`
	DurationMS int64     `json:"duration_ms"`
	FirstMS    int64     `json:"first_token_ms"`
	Input      int       `json:"input"`
	CacheRead  int       `json:"cache_read"`
	CacheWrite int       `json:"cache_write"`
	Output     int       `json:"output"`
	Reasoning  int       `json:"reasoning"`
	Cost       float64   `json:"cost"`
	Tries      int       `json:"tries"`
	Flags      []string  `json:"flags"` // loop, refusal, prompt, estimated
	Detail     Detail    `json:"detail"`

	Prompt []byte `json:"-"` // only when the key has prompt logging on
	Trace  string `json:"-"` // the agent's traceparent header
}

type Detail struct {
	Attempts []route.Attempt `json:"attempts"`
	Dropped  []string        `json:"dropped"`
	Message  string          `json:"message"`
	WaitedMS int64           `json:"waited_ms"`
	Loop     *guard.Finding  `json:"loop"`
	Used     media.Used      `json:"used,omitzero"` // by models that are not language models
}

// Recorder writes records in the background. A slow or broken database costs
// records, never requests.
type Recorder struct {
	st      *store.Store
	queue   chan *Record
	dropped atomic.Int64
	Metrics *Metrics
	otlp    *exporter

	mu   sync.Mutex
	subs map[chan *Record]bool
	done chan struct{}
}

func NewRecorder(st *store.Store, version string) *Recorder {
	return &Recorder{st: st, queue: make(chan *Record, 4096), Metrics: newMetrics(), otlp: newExporter(version), subs: map[chan *Record]bool{}, done: make(chan struct{})}
}

// Record takes a finished request. It never blocks.
func (r *Recorder) Record(rec *Record) {
	r.Metrics.add(rec)
	select {
	case r.queue <- rec:
	default:
		r.dropped.Add(1)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for ch := range r.subs {
		select {
		case ch <- rec:
		default: // a slow viewer misses some
		}
	}
}

// Dropped counts records that were lost.
func (r *Recorder) Dropped() int64 { return r.dropped.Load() }

// Subscribe returns records as they come in.
func (r *Recorder) Subscribe() (<-chan *Record, func()) {
	ch := make(chan *Record, 64)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subs[ch] = true
	return ch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.subs, ch)
	}
}

// Run writes records until ctx ends, then writes what is left.
func (r *Recorder) Run(ctx context.Context) {
	defer close(r.done)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	var batch []*Record
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := r.save(batch); err != nil {
			r.dropped.Add(int64(len(batch)))
			slog.Error("request records were lost", "count", len(batch), "error", err)
		}
		r.otlp.send(r.st.Snapshot().Settings.OTLPEndpoint, batch)
		batch = nil
	}
	for {
		select {
		case rec := <-r.queue:
			if batch = append(batch, rec); len(batch) >= 200 {
				flush()
			}
		case <-tick.C:
			flush()
		case <-ctx.Done():
			for {
				select {
				case rec := <-r.queue:
					batch = append(batch, rec)
					continue
				default:
				}
				break
			}
			flush()
			return
		}
	}
}

// Wait returns once Run has written everything.
func (r *Recorder) Wait() { <-r.done }

func (r *Recorder) save(batch []*Record) error {
	tx, err := r.st.DB().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, x := range batch {
		detail, err := json.Marshal(x.Detail)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO requests VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			x.ID, x.At.UnixMilli(), x.KeyID, x.Model, x.API, x.Session, x.Agent, x.Parent, x.Client, x.Member, x.Status, x.Class, x.Stop,
			x.DurationMS, x.FirstMS, x.Input, x.CacheRead, x.CacheWrite, x.Output, x.Reasoning, x.Cost, x.Tries, strings.Join(x.Flags, " "), detail); err != nil {
			return err
		}
		if x.Prompt != nil {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO prompts VALUES (?,?,?)`, x.ID, x.At.UnixMilli(), r.st.Box.Seal("prompt "+x.ID, x.Prompt)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Filter narrows a list of requests. Empty fields match everything.
type Filter struct {
	Model, Member, KeyID, Session string
	Problems                      bool // only failures, failovers and flags
	Before                        time.Time
	Limit                         int
}

const columns = `id, at, key_id, model, api, session, agent, parent, client, member, status, class, stop, duration_ms, first_token_ms, input, cache_read, cache_write, output, reasoning, cost, tries, flags, detail`

func scan(rows *sql.Rows) ([]*Record, error) {
	defer rows.Close()
	out := []*Record{}
	for rows.Next() {
		var x Record
		var at int64
		var flags string
		var detail []byte
		if err := rows.Scan(&x.ID, &at, &x.KeyID, &x.Model, &x.API, &x.Session, &x.Agent, &x.Parent, &x.Client, &x.Member, &x.Status, &x.Class, &x.Stop,
			&x.DurationMS, &x.FirstMS, &x.Input, &x.CacheRead, &x.CacheWrite, &x.Output, &x.Reasoning, &x.Cost, &x.Tries, &flags, &detail); err != nil {
			return nil, err
		}
		x.At, x.Flags = time.UnixMilli(at).UTC(), strings.Fields(flags)
		if err := json.Unmarshal(detail, &x.Detail); err != nil {
			return nil, err
		}
		out = append(out, &x)
	}
	return out, rows.Err()
}

// List returns requests, newest first.
func (r *Recorder) List(f Filter) ([]*Record, error) {
	where, args := []string{"1=1"}, []any{}
	for col, v := range map[string]string{"model": f.Model, "member": f.Member, "key_id": f.KeyID, "session": f.Session} {
		if v != "" {
			where, args = append(where, col+"=?"), append(args, v)
		}
	}
	if f.Problems {
		where = append(where, "(class NOT IN ('','agent_left') OR tries>1 OR flags LIKE '%loop%' OR flags LIKE '%refusal%')")
	}
	if !f.Before.IsZero() {
		where, args = append(where, "at<?"), append(args, f.Before.UnixMilli())
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	rows, err := r.st.DB().Query(`SELECT `+columns+` FROM requests WHERE `+strings.Join(where, " AND ")+` ORDER BY at DESC LIMIT ?`, append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	return scan(rows)
}

// Get returns one request, or nil.
func (r *Recorder) Get(id string) (*Record, error) {
	rows, err := r.st.DB().Query(`SELECT `+columns+` FROM requests WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	l, err := scan(rows)
	if err != nil || len(l) == 0 {
		return nil, err
	}
	return l[0], nil
}

// Prompt returns a logged prompt, or nil when none was kept.
func (r *Recorder) Prompt(id string) ([]byte, error) {
	var sealed []byte
	err := r.st.DB().QueryRow(`SELECT body FROM prompts WHERE request_id=?`, id).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.st.Box.Open("prompt "+id, sealed)
}

// Session sums up one piece of work, subagents included.
type Session struct {
	ID       string    `json:"id"`
	KeyID    string    `json:"key_id"`
	Client   string    `json:"client"`
	Model    string    `json:"model"`
	First    time.Time `json:"first"`
	Last     time.Time `json:"last"`
	Requests int       `json:"requests"`
	Agents   int       `json:"agents"`
	Failed   int       `json:"failed"`
	Moved    int       `json:"moved"`
	Flags    int       `json:"flagged"`
	Members  []string  `json:"members"`
	Input    int       `json:"input"`
	Cached   int       `json:"cache_read"`
	Output   int       `json:"output"`
	Cost     float64   `json:"cost"`
}

func (r *Recorder) Sessions(limit int) ([]Session, error) {
	rows, err := r.st.DB().Query(`SELECT session, MAX(key_id), MAX(client), MAX(model), MIN(at), MAX(at), COUNT(*), COUNT(DISTINCT agent),
		SUM(class NOT IN ('','agent_left')), SUM(tries>1), SUM(flags LIKE '%loop%' OR flags LIKE '%refusal%'), GROUP_CONCAT(DISTINCT member), SUM(input+cache_read+cache_write), SUM(cache_read), SUM(output), SUM(cost)
		FROM requests WHERE session<>'' GROUP BY session ORDER BY MAX(at) DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		var s Session
		var a, b int64
		var members string
		if err := rows.Scan(&s.ID, &s.KeyID, &s.Client, &s.Model, &a, &b, &s.Requests, &s.Agents, &s.Failed, &s.Moved, &s.Flags, &members, &s.Input, &s.Cached, &s.Output, &s.Cost); err != nil {
			return nil, err
		}
		s.First, s.Last, s.Members = time.UnixMilli(a).UTC(), time.UnixMilli(b).UTC(), strings.Split(members, ",")
		out = append(out, s)
	}
	return out, rows.Err()
}

// Bucket is one step of a time line.
type Bucket struct {
	At       time.Time `json:"at"`
	Requests int       `json:"requests"`
	Failed   int       `json:"failed"`
	Moved    int       `json:"moved"` // answered, but not by the first member tried
	Input    int       `json:"input"`
	Cached   int       `json:"cache_read"`
	Output   int       `json:"output"`
	Cost     float64   `json:"cost"`
}

// Summary returns totals in steps, for a period ending now.
func (r *Recorder) Summary(period, step time.Duration) ([]Bucket, error) {
	now := time.Now()
	from := now.Add(-period).Truncate(step)
	rows, err := r.st.DB().Query(`SELECT at/?*?, COUNT(*), SUM(class NOT IN ('','agent_left')), SUM(tries>1 AND class=''), SUM(input+cache_read+cache_write), SUM(cache_read), SUM(output), SUM(cost)
		FROM requests WHERE at>=? GROUP BY 1`, step.Milliseconds(), step.Milliseconds(), from.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	got := map[int64]Bucket{}
	for rows.Next() {
		var b Bucket
		var at int64
		if err := rows.Scan(&at, &b.Requests, &b.Failed, &b.Moved, &b.Input, &b.Cached, &b.Output, &b.Cost); err != nil {
			return nil, err
		}
		got[at] = b
	}
	out := []Bucket{}
	for t := from; !t.After(now); t = t.Add(step) {
		b := got[t.UnixMilli()/step.Milliseconds()*step.Milliseconds()]
		b.At = t.UTC()
		out = append(out, b)
	}
	return out, rows.Err()
}

// Use is what each key spent today, for restoring limits after a restart.
func (r *Recorder) Use() (map[string]struct {
	Cost   float64
	Tokens int
}, error) {
	rows, err := r.st.DB().Query(`SELECT key_id, SUM(cost), SUM(input+cache_read+cache_write+output) FROM requests WHERE at>=? GROUP BY key_id`, time.Now().UTC().Truncate(24*time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct {
		Cost   float64
		Tokens int
	}{}
	for rows.Next() {
		var id string
		var v struct {
			Cost   float64
			Tokens int
		}
		if err := rows.Scan(&id, &v.Cost, &v.Tokens); err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}
