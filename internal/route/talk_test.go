package route

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/realtime"
)

func TestPinging(t *testing.T) {
	for name, x := range map[string]struct {
		answers int // pings answered before it falls silent
		dead    bool
	}{"falls silent": {3, true}, "never knew pings": {0, false}} {
		ctx, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
		n := 0
		dead := pinging(ctx, func(context.Context) error {
			if n++; n > x.answers {
				return errors.New("no pong")
			}
			return nil
		}, time.Millisecond, time.Millisecond)
		stop()
		if dead != x.dead || n <= x.answers {
			t.Errorf("%s: %v after %d pings", name, dead, n)
		}
	}
}

func TestInboxHoldsBackAnAgentThatSendsTooMuch(t *testing.T) {
	b, big := NewInbox(), make([]byte, maxInbox/2+1)
	for range 2 {
		if err := b.Put(t.Context(), big); err != nil {
			t.Fatal(err)
		}
	}
	ctx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if b.Put(ctx, big) == nil {
		t.Error("it took more than it may")
	}
	b.size.Add(-int64(len(<-b.c)))
	if err := b.Put(t.Context(), big); err != nil {
		t.Error(err)
	}
}

func TestPriceOfATalk(t *testing.T) {
	s := caps.Set{}
	s.Put("price_input", 4.0, caps.Override)
	s.Put("price_output", 20.0, caps.Override)
	// Without prices for sound, those for text count.
	if got := talked(s, realtime.Usage{Text: 10, Audio: 20, Cached: 5, CachedAudio: 5, OutText: 1, OutAudio: 2}); got*1e6 < 179.9 || got*1e6 > 180.1 {
		t.Errorf("got %v", got*1e6)
	}
}
