package admin

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

const directoryURL = "https://models.dev/api.json"

// Catalog keeps model facts fresh: the public models.dev list, and what each
// endpoint says about its own models.
type Catalog struct {
	Store  *store.Store
	Client *upstream.Client
	URL    string
	dir    atomic.Pointer[caps.Directory]
}

type savedDirectory struct {
	At  time.Time       `json:"at"`
	Dir *caps.Directory `json:"dir"`
}

func (c *Catalog) load() (at time.Time) {
	var s savedDirectory
	if err := c.Store.LoadState("directory", &s); err != nil {
		slog.Warn("the saved list of public models could not be read", "error", err)
	}
	if s.Dir != nil {
		c.dir.Store(s.Dir)
	}
	return s.At
}

// Fetch downloads the public list. It sends nothing about this router.
func (c *Catalog) Fetch(ctx context.Context) error {
	addr := c.URL
	if addr == "" {
		addr = directoryURL
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", addr, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("models.dev answered with status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	all, err := caps.ParseDirectory(body)
	if err != nil {
		return err
	}
	d := &caps.Directory{Providers: map[string]map[string]caps.Set{}}
	for _, k := range upstream.Kinds { // keep only what can be used
		if p := all.Providers[k.Directory]; k.Directory != "" && len(p) > 0 {
			d.Providers[k.Directory] = p
		}
	}
	if len(d.Providers) == 0 {
		return errors.New("the models.dev list holds none of the known providers")
	}
	c.dir.Store(d)
	return c.Store.SaveState("directory", savedDirectory{time.Now().UTC(), d})
}

// Facts is what is known in advance about a model.
func (c *Catalog) Facts(kind, model string, typ caps.Type) caps.Set {
	return upstream.Facts(c.dir.Load(), kind, model, typ)
}

// Known lists the models of a provider that can't be asked for them.
func (c *Catalog) Known(kind string) []upstream.Found {
	out := []upstream.Found{}
	d := c.dir.Load()
	if d == nil {
		return out
	}
	for _, id := range slices.Sorted(maps.Keys(d.Providers[upstream.KindOf(kind).Directory])) {
		out = append(out, upstream.Found{ID: id, Reported: c.Facts(kind, id, caps.Language)})
	}
	return out
}

// offer is a model of an endpoint, with everything that is known about it.
type offer struct {
	upstream.Found
	Facts caps.Set `json:"facts"`
}

// Offers adds what is known to what an endpoint said about its models. What the
// members that use a model have learned counts too, but not what someone corrected
// on one of them, because that is only meant for its logical model. A member also
// tells a model's type better than its name does, unless the name comes twice.
func (c *Catalog) Offers(cfg *store.Config, e *store.Endpoint, found []upstream.Found) []offer {
	out, times := make([]offer, len(found)), map[string]int{}
	for _, f := range found {
		times[f.ID]++
	}
	for i, f := range found {
		m, used, tested := store.Member{Model: f.ID}, false, caps.Set{}
		for _, l := range cfg.Models {
			for _, x := range l.Members {
				if x.EndpointID != e.ID || x.Model != f.ID || times[f.ID] > 1 && l.Type != f.Type {
					continue
				}
				if !used {
					m, f.Type, used = x, l.Type, true
				}
				maps.Copy(tested, x.Tested) // one added later has none of its own yet
			}
		}
		c.fill(e, &m, f.Type, offered{f.ID: f}, true)
		out[i] = offer{f, caps.Overlay(m.Catalog, m.Reported, tested)}
	}
	return out
}

// Refresh updates every member's facts and saves them if anything changed.
func (c *Catalog) Refresh(ctx context.Context) error {
	cfg := c.Store.Snapshot()
	lists := map[string]offered{}
	offers := map[string][]caps.Service{} // of endpoints from before these were looked up
	for i := range cfg.Endpoints {
		e := &cfg.Endpoints[i]
		if !e.Enabled {
			continue
		}
		found, err := c.list(ctx, e)
		if err != nil {
			continue // it is resting or gone, and what was known before still stands
		}
		if lists[e.ID] = found; e.Services == nil {
			short, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, offers[e.ID] = c.Client.Offers(short, e, c.Store.Secret(e.ID))
			cancel()
		}
	}
	apply := func(cfg *store.Config) (changed bool) {
		for i := range cfg.Endpoints {
			if e := &cfg.Endpoints[i]; e.Services == nil && offers[e.ID] != nil {
				e.Services, changed = offers[e.ID], true
			}
		}
		for i := range cfg.Models {
			for j := range cfg.Models[i].Members {
				m := &cfg.Models[i].Members[j]
				if e := cfg.Endpoint(m.EndpointID); e != nil {
					changed = c.fill(e, m, cfg.Models[i].Type, lists[e.ID], true) || changed
				}
			}
		}
		return changed
	}
	return c.save(cfg, apply)
}

// Look asks one endpoint again. Without keep, the windows it told before count no
// longer, because someone changed something there.
func (c *Catalog) Look(ctx context.Context, e *store.Endpoint, keep bool) error {
	found, err := c.list(ctx, e)
	if err != nil {
		return err
	}
	return c.save(c.Store.Snapshot(), func(cfg *store.Config) (changed bool) {
		for i := range cfg.Models {
			for j := range cfg.Models[i].Members {
				if m := &cfg.Models[i].Members[j]; m.EndpointID == e.ID {
					changed = c.fill(e, m, cfg.Models[i].Type, found, keep) || changed
				}
			}
		}
		return changed
	})
}

// offered is what an endpoint offers, by name.
type offered map[string]upstream.Found

func (c *Catalog) list(ctx context.Context, e *store.Endpoint) (offered, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	found, err := c.Client.Models(ctx, e, c.Store.Secret(e.ID))
	if err != nil {
		return nil, err
	}
	out := offered{}
	for _, f := range found {
		out[f.ID] = f
	}
	return out, nil
}

// save applies new facts, but only if they change something.
func (c *Catalog) save(cfg *store.Config, apply func(*store.Config) bool) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	var trial store.Config
	if err := json.Unmarshal(raw, &trial); err != nil {
		return err
	}
	if !apply(&trial) {
		return nil
	}
	return c.Store.Update("router", "model facts refreshed", "", func(e *store.Edit) error { apply(e.Config); return nil })
}

// fill sets what the catalog and the endpoint say about a member. With keep, what
// the endpoint said when the model was loaded still stands.
func (c *Catalog) fill(e *store.Endpoint, m *store.Member, typ caps.Type, list offered, keep bool) (changed bool) {
	if facts := c.Facts(e.Kind, m.Model, typ); !reflect.DeepEqual(facts, m.Catalog) && (len(facts) > 0 || len(m.Catalog) > 0) {
		m.Catalog, changed = facts, true
	}
	if f, ok := list[m.Model]; ok {
		if keep && f.Cold {
			now := f.Reported
			f.Reported, f.Slots = maps.Clone(m.Reported), cmp.Or(f.Slots, m.Slots)
			if f.Reported == nil {
				f.Reported = caps.Set{}
			}
			if maps.Copy(f.Reported, now); len(f.Rejects) == 0 {
				f.Rejects = m.Rejects
			}
		}
		if !reflect.DeepEqual(f.Reported, m.Reported) && (len(f.Reported) > 0 || len(m.Reported) > 0) {
			m.Reported, changed = f.Reported, true
		}
		if !reflect.DeepEqual(f.Rejects, m.Rejects) && (len(f.Rejects) > 0 || len(m.Rejects) > 0) {
			m.Rejects, changed = f.Rejects, true
		}
		if f.Slots != m.Slots {
			m.Slots, changed = f.Slots, true
		}
	}
	return changed
}

// Run keeps everything fresh until ctx ends.
func (c *Catalog) Run(ctx context.Context) {
	at := c.load()
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for n := 0; ; n++ {
		if c.Store.Snapshot().Settings.FetchDirectory && time.Since(at) > 24*time.Hour {
			if err := c.Fetch(ctx); ctx.Err() != nil {
				return
			} else if err != nil {
				slog.Warn("the public list of models could not be downloaded; it will be tried again in an hour", "error", err)
			} else {
				at = time.Now()
			}
		}
		if n%6 == 0 {
			if err := c.Refresh(ctx); err != nil {
				slog.Warn("model facts could not be refreshed", "error", err)
			}
		}
		if err := c.Store.Prune(); err != nil {
			slog.Error("old records could not be removed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
