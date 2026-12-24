package handoff

import (
	"fmt"
	"testing"
	"time"
)

func fill(p *pool, f *copied, size int64, at int) {
	f.size, f.tokens, f.used = size, 100, time.Unix(int64(at), 0)
}

func TestPoolStaysWithinItsLimit(t *testing.T) {
	p, at := &pool{name: "x"}, 0
	talks := map[string]*copied{}
	for round := range 5 {
		for i := range 20 {
			who := fmt.Sprint("talk ", i)
			f := p.take(who, talks[who], 100, 1000)
			if f == nil || f.owner != who {
				t.Fatalf("round %d: %s got no file", round, who)
			}
			at++
			fill(p, f, 100, at)
			talks[who] = f
			var total int64
			for _, f := range p.files {
				total += f.size
			}
			if total > 1000 || len(p.files) > 10 {
				t.Fatalf("%d bytes in %d files", total, len(p.files))
			}
		}
	}
	if p.files[9].name != "d2-x-9.kv" {
		t.Error(p.files[9].name)
	}
}

func TestPoolChoice(t *testing.T) {
	p := &pool{name: "x"}
	var files []*copied
	for i := range 3 {
		f := p.take(fmt.Sprint(i), nil, 100, 300)
		fill(p, f, 100, i)
		files = append(files, f)
	}
	if got := p.take("1", files[1], 100, 300); got != files[1] {
		t.Error("a conversation keeps its own file")
	}
	files[0].busy = 1
	if got := p.take("new", nil, 100, 300); got != files[1] {
		t.Error("the oldest file goes first, unless a server is reading it")
	}
	if files[1].of("1") || !files[1].of("new") {
		t.Error("the earlier owner must not find its copy there")
	}
	if got := p.take("huge", nil, 400, 300); got != nil {
		t.Error("a conversation larger than the limit is not saved")
	}
	if len((&pool{name: "y"}).files) != 0 || (&pool{name: "y"}).take("first", nil, 1<<30, 1) == nil {
		t.Error("the size of the first file can't be known beforehand")
	}
}
