package handoff

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

// pool is the set of files that servers of one kind keep in their shared folder.
// The router can't reach that folder, and servers have no way to delete a file.
// So it uses a fixed series of names and overwrites the oldest.
//
// After a restart it starts over with the first name. Until those are
// overwritten, older files can take up to the limit once more.
type pool struct {
	name  string
	files []*copied
}

type copied struct {
	pool, name string
	owner      string // the conversation in it, or empty
	tokens     int
	size       int64
	busy       int
	used       time.Time
}

func (f *copied) of(conversation string) bool { return f != nil && f.owner == conversation }

// poolName differs for servers that can't read each other's files.
func poolName(e *store.Endpoint, p upstream.Print) string {
	id := sha256.Sum256(fmt.Appendf(nil, "%q %+v", e.CacheGroup, p))
	return hex.EncodeToString(id[:8])
}

func (c *Cache) pool(e *store.Endpoint, p upstream.Print) *pool {
	name := poolName(e, p)
	if c.pools[name] == nil {
		c.pools[name] = &pool{name: name}
	}
	return c.pools[name]
}

// take returns the file to save a conversation in, or nil if there is no room.
func (p *pool) take(conversation string, own *copied, tokens int, most int64) *copied {
	var total int64
	each := 0.0 // bytes per token, from the files so far
	for _, f := range p.files {
		total += f.size
		if f.tokens > 0 {
			each = max(each, float64(f.size)/float64(f.tokens))
		}
	}
	size := int64(each * float64(tokens))
	if own.of(conversation) && own.pool == p.name && own.busy == 0 && total-own.size+size <= most {
		return own
	}
	if total+size <= most && (len(p.files) == 0 || each > 0) { // the first file shows how large they are
		f := &copied{pool: p.name, name: "d2-" + p.name + "-" + strconv.Itoa(len(p.files)) + ".kv", owner: conversation}
		p.files = append(p.files, f)
		return f
	}
	byAge := slices.Clone(p.files)
	slices.SortFunc(byAge, func(a, b *copied) int {
		if (a.owner == "") != (b.owner == "") {
			if a.owner == "" {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.used.UnixNano(), b.used.UnixNano())
	})
	for _, f := range byAge {
		if f.busy == 0 && total-f.size+size <= most {
			f.owner = conversation
			return f
		}
	}
	return nil
}

// Use is how much a group's copies take, as far as the router knows.
type Use struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
	// Kinds is how many different kinds of server were met in the group. Only
	// servers of the same kind can read each other's files.
	Kinds int `json:"kinds"`
}

// Uses returns the use of every cache group.
func (c *Cache) Uses(cfg *store.Config) map[string]Use {
	c.mu.Lock()
	defer c.mu.Unlock()
	out, seen := map[string]Use{}, map[string]bool{}
	for i := range cfg.Endpoints {
		e := &cfg.Endpoints[i]
		s := c.servers[e.ID]
		if e.CacheGroup == "" || s == nil || s.silent || seen[poolName(e, s.print)] {
			continue
		}
		seen[poolName(e, s.print)] = true
		u := out[e.CacheGroup]
		u.Kinds++
		if p := c.pools[poolName(e, s.print)]; p != nil {
			for _, f := range p.files {
				u.Files++
				u.Bytes += f.size
			}
		}
		out[e.CacheGroup] = u
	}
	return out
}
