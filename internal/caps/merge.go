package caps

import (
	"cmp"
	"slices"
)

type Named struct {
	Name string
	Set  Set
}

// Spread is a range of values.
type Spread struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

// Merged is what holds for every member of a group.
type Merged struct {
	Values map[string]any `json:"values"`
	// LimitedBy names the members that hold a value back.
	LimitedBy map[string][]string `json:"limited_by"`
	// Unknown names the members whose value is not known. Such a value is not
	// advertised, unless another member already settles it.
	Unknown map[string][]string `json:"unknown"`
}

// Merge combines the members of a language model. With largest, the context
// window is that of the largest member instead of the smallest.
func Merge(members []Named, largest bool) Merged { return MergeAs(Language, members, largest) }

// MergeAs combines the members of a model of any type.
func MergeAs(t Type, members []Named, largest bool) Merged {
	m := Merged{Values: map[string]any{}, LimitedBy: map[string][]string{}, Unknown: map[string][]string{}}
	if len(members) == 0 {
		return m
	}
	info := InfoOf(t)
	if info == nil {
		return m
	}
	for _, k := range info.Fields {
		f := *Lookup(k)
		if largest && f.Key == "context_window" {
			f.Rule = Largest
		}
		m.field(&f, members)
	}
	return m
}

func (m *Merged) field(f *Field, members []Named) {
	var known []Named
	for _, x := range members {
		if _, ok := x.Set[f.Key]; ok {
			known = append(known, x)
		} else {
			m.Unknown[f.Key] = append(m.Unknown[f.Key], x.Name)
		}
	}
	if len(known) == 0 {
		return
	}
	complete := len(known) == len(members)
	switch f.Rule {
	case All, Any:
		// One member can settle it: a "no" for All, a "yes" for Any.
		settles := f.Rule == Any
		for _, x := range known {
			if v, _ := x.Set.Bool(f.Key); v == settles {
				m.Values[f.Key] = settles
				m.LimitedBy[f.Key] = append(m.LimitedBy[f.Key], x.Name)
			}
		}
		if len(m.LimitedBy[f.Key]) > 0 {
			delete(m.Unknown, f.Key)
			if len(m.LimitedBy[f.Key]) == len(members) {
				delete(m.LimitedBy, f.Key)
			}
		} else if complete {
			m.Values[f.Key] = !settles
		}
	case Smallest, Largest:
		if !complete {
			return
		}
		best := known[0].Set[f.Key].V
		for _, x := range known[1:] {
			if c := compare(x.Set[f.Key].V, best); f.Rule == Smallest && c < 0 || f.Rule == Largest && c > 0 {
				best = x.Set[f.Key].V
			}
		}
		m.Values[f.Key] = best
		var at []string
		for _, x := range known {
			if compare(x.Set[f.Key].V, best) == 0 {
				at = append(at, x.Name)
			}
		}
		if len(at) < len(known) {
			m.LimitedBy[f.Key] = at
		}
	case Common:
		if !complete {
			return
		}
		out, options := []string{}, f.Options
		if options == nil {
			for _, x := range known {
				l, _ := x.Set.List(f.Key)
				options = append(options, l...)
			}
			slices.Sort(options)
			options = slices.Compact(options)
		}
		for _, o := range options {
			missing := 0
			for _, x := range known {
				if x.Set.Lacks(f.Key, o) {
					missing++
				}
			}
			switch {
			case missing == 0:
				out = append(out, o)
			case missing < len(known):
				for _, x := range known {
					if x.Set.Lacks(f.Key, o) && !slices.Contains(m.LimitedBy[f.Key], x.Name) {
						m.LimitedBy[f.Key] = append(m.LimitedBy[f.Key], x.Name)
					}
				}
			}
		}
		m.Values[f.Key] = out
	case Range:
		s := Spread{}
		for i, x := range known {
			v, _ := x.Set.Num(f.Key)
			if i == 0 {
				s = Spread{v, v}
			}
			s.Min, s.Max = min(s.Min, v), max(s.Max, v)
		}
		m.Values[f.Key] = s
	case Each:
		var out []string
		for _, x := range known {
			if v := x.Set[f.Key].V.(string); !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
		m.Values[f.Key] = out
	}
}

func compare(a, b any) int {
	switch x := a.(type) {
	case int:
		return cmp.Compare(x, b.(int))
	case float64:
		return cmp.Compare(x, b.(float64))
	case string:
		return cmp.Compare(x, b.(string))
	}
	return 0
}

func (m Merged) Int(key string) int       { v, _ := m.Values[key].(int); return v }
func (m Merged) Bool(key string) bool     { v, _ := m.Values[key].(bool); return v }
func (m Merged) List(key string) []string { v, _ := m.Values[key].([]string); return v }
