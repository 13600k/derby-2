package dialect

// Size measures a request's text in bytes. Media counts as a fixed amount.
func Size(r *Request) int {
	n := 0
	var walk func([]Block)
	walk = func(bs []Block) {
		for _, b := range bs {
			n += len(b.Text)
			switch {
			case b.Media != nil:
				n += 6000
			case b.Call != nil:
				n += len(b.Call.Name) + len(b.Call.Args)
			case b.Result != nil:
				walk(b.Result.Blocks)
			case b.Thinking != nil:
				n += max(len(b.Thinking.Text), b.Thinking.Chars)
			}
		}
	}
	walk(r.System)
	for _, t := range r.Turns {
		walk(t.Blocks)
	}
	for _, t := range r.Tools {
		n += len(t.Name) + len(t.Description) + len(t.Schema)
	}
	return n
}
