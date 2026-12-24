package guard

import (
	"fmt"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// Limiter enforces the optional limits of API keys.
type Limiter struct {
	mu    sync.Mutex
	keys  map[string]*keyUse
	talks map[string]*talk
	now   func() time.Time
}

type keyUse struct {
	recent []time.Time // requests in the last minute
	day    string
	spend  float64
	tokens int
}

type talk struct {
	key      string
	requests int
	spend    float64
	running  int
	last     time.Time
}

// A conversation counts as running for this long after its last request, since
// agents pause between turns to run tools.
const lull = 5 * time.Minute

func NewLimiter() *Limiter {
	return &Limiter{keys: map[string]*keyUse{}, talks: map[string]*talk{}, now: time.Now}
}

func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }

func (l *Limiter) key(id string) *keyUse {
	u := l.keys[id]
	if u == nil {
		u = &keyUse{}
		l.keys[id] = u
	}
	if d := day(l.now()); u.day != d {
		u.day, u.spend, u.tokens = d, 0, 0
	}
	return u
}

func limited(wait time.Duration, retry bool, format string, a ...any) *dialect.APIError {
	return &dialect.APIError{Class: dialect.Limited, Status: 429, Type: "rate_limit_error", Code: "key_limit_reached", Message: fmt.Sprintf(format, a...), RetryAfter: wait, ShouldRetry: &retry}
}

// Admit checks a request against its key's limits. When it is let in, release
// must be called once it is done.
//
// Requests without a session, such as those of an indexing job, belong to no
// conversation. Only the limits of the key itself hold for them.
func (l *Limiter) Admit(k *store.APIKey, session string) (release func(), err *dialect.APIError) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now, u := l.now(), l.key(k.ID)
	id := k.ID + " " + session
	t := l.talks[id]
	if t == nil {
		t = &talk{key: k.ID, last: now}
	}
	midnight := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(now)
	lim := k.Limits
	if lim.SpendPerDay > 0 && u.spend >= lim.SpendPerDay {
		return nil, limited(midnight, false, "This API key has used its $%.2f for today. It resets at midnight UTC.", lim.SpendPerDay)
	}
	if lim.TokensPerDay > 0 && u.tokens >= lim.TokensPerDay {
		return nil, limited(midnight, false, "This API key has used its %d tokens for today. It resets at midnight UTC.", lim.TokensPerDay)
	}
	if lim.RequestsPerTalk > 0 && t.requests >= lim.RequestsPerTalk {
		return nil, limited(0, false, "This session has reached its limit of %d requests.", lim.RequestsPerTalk)
	}
	if lim.SpendPerTalk > 0 && t.spend >= lim.SpendPerTalk {
		return nil, limited(0, false, "This session has reached its limit of $%.2f.", lim.SpendPerTalk)
	}
	if session != "" && lim.Conversations > 0 && l.talks[id] == nil || session != "" && lim.Conversations > 0 && t.running == 0 && now.Sub(t.last) > lull {
		n, soonest := 0, lull
		for _, o := range l.talks {
			if o.key == k.ID && (o.running > 0 || now.Sub(o.last) <= lull) {
				n++
				if o.running == 0 {
					soonest = min(soonest, lull-now.Sub(o.last))
				}
			}
		}
		if n >= lim.Conversations {
			return nil, limited(max(soonest, time.Second), true, "This API key may run %d conversations at the same time, and all are in use.", lim.Conversations)
		}
	}
	if lim.RequestsPerMin > 0 {
		for len(u.recent) > 0 && now.Sub(u.recent[0]) >= time.Minute {
			u.recent = u.recent[1:]
		}
		if len(u.recent) >= lim.RequestsPerMin {
			return nil, limited(max(time.Minute-now.Sub(u.recent[0]), time.Second), true, "This API key may send %d requests a minute.", lim.RequestsPerMin)
		}
		u.recent = append(u.recent, now)
	}
	t.requests++
	t.running++
	t.last = now
	if session != "" {
		l.talks[id] = t
	}
	if len(l.talks) > 50_000 {
		for k, o := range l.talks {
			if o.running == 0 && now.Sub(o.last) > time.Hour {
				delete(l.talks, k)
			}
		}
	}
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		t.running--
		t.last = l.now()
	}), nil
}

// Spend adds what a request used.
func (l *Limiter) Spend(keyID, session string, cost float64, tokens int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.key(keyID)
	u.spend += cost
	u.tokens += tokens
	if t := l.talks[keyID+" "+session]; t != nil {
		t.spend += cost
	}
}

// Today returns what a key has used since midnight UTC.
func (l *Limiter) Today(keyID string) (spend float64, tokens int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.key(keyID)
	return u.spend, u.tokens
}
