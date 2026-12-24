package dialect

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sort"
)

var errNotObject = errors.New("body must be a JSON object")

// lenientText accepts half surrogate pairs, which agents written in JavaScript
// produce when they cut a string in the middle of an emoji.
var lenientText = jsontext.AllowInvalidUTF8(true)

// CheckDepth rejects JSON nested deeper than max, before any real parsing.
func CheckDepth(body []byte, max int) error {
	depth, inString, escaped := 0, false, false
	for _, c := range body {
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			if depth++; depth > max {
				return fmt.Errorf("JSON is nested deeper than %d levels", max)
			}
		case '}', ']':
			depth--
		}
	}
	return nil
}

type member struct {
	name                 string
	start, valueAt, stop int // key start, value start, value end
}

// members lists the top-level keys of an object with their byte positions.
func members(body []byte) ([]member, int, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(body), lenientText)
	tok, err := dec.ReadToken()
	if err != nil {
		return nil, 0, err
	}
	if tok.Kind() != '{' {
		return nil, 0, errNotObject
	}
	var out []member
	for dec.PeekKind() == '"' {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, 0, err
		}
		m := member{name: name.String(), start: int(dec.InputOffset())}
		// InputOffset is just past the key; walk back to its opening quote.
		m.start = keyStart(body, m.start)
		v, err := dec.ReadValue()
		if err != nil {
			return nil, 0, err
		}
		m.stop = int(dec.InputOffset())
		m.valueAt = m.stop - len(v)
		out = append(out, m)
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, 0, err
	}
	end := int(dec.InputOffset())
	if len(bytes.TrimSpace(body[end:])) > 0 {
		return nil, 0, errors.New("unexpected data after the JSON object")
	}
	return out, end - 1, nil
}

// keyStart finds the opening quote of the key string that ends at end.
func keyStart(body []byte, end int) int {
	for i := end - 2; i >= 0; i-- {
		if body[i] != '"' {
			continue
		}
		slashes := 0
		for j := i - 1; j >= 0 && body[j] == '\\'; j-- {
			slashes++
		}
		if slashes%2 == 0 {
			return i
		}
	}
	return 0
}

// EditTop sets and drops top-level keys and leaves every other byte as it was.
func EditTop(body []byte, set map[string]any, drop []string) ([]byte, error) {
	ms, closing, err := members(body)
	if err != nil {
		return nil, err
	}
	dropped := map[string]bool{}
	for _, d := range drop {
		dropped[d] = true
	}
	encoded := map[string][]byte{}
	for k, v := range set {
		raw, err := json.Marshal(v, json.Deterministic(true))
		if err != nil {
			return nil, err
		}
		encoded[k] = raw
	}
	out := make([]byte, 0, len(body)+64)
	kept, at := 0, 0
	for i, m := range ms {
		if dropped[m.name] {
			// Remove the key, its value and one neighbouring comma.
			if kept > 0 {
				out = append(out, body[at:ms[i-1].stop]...)
				at = m.stop
			} else {
				out = append(out, body[at:m.start]...)
				at = m.stop
				if i+1 < len(ms) {
					at = ms[i+1].start
				}
			}
			continue
		}
		kept++
		if raw, ok := encoded[m.name]; ok {
			out = append(out, body[at:m.valueAt]...)
			out = append(out, raw...)
			at = m.stop
			delete(encoded, m.name)
		}
	}
	out = append(out, body[min(at, closing):closing]...)
	extra := make([]string, 0, len(encoded))
	for k := range encoded {
		if !dropped[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		if kept > 0 {
			out = append(out, ',')
		}
		kept++
		name, _ := json.Marshal(k)
		out = append(append(append(out, name...), ':'), encoded[k]...)
	}
	return append(out, body[closing:]...), nil
}

// ReplaceModel changes only the top-level model name.
func ReplaceModel(body []byte, model string) ([]byte, error) {
	return EditTop(body, map[string]any{"model": model}, nil)
}

// unmarshal is the one place that decodes wire JSON.
func unmarshal(data []byte, v any) error { return json.Unmarshal(data, v, lenientText) }

// marshal is deterministic: the same value always gives the same bytes.
func marshal(v any) []byte {
	b, err := json.Marshal(v, json.Deterministic(true), lenientText)
	if err != nil {
		panic("dialect: encoding own types: " + err.Error())
	}
	return b
}

// ModelOf reads only the model name of a request.
func ModelOf(body []byte) (string, error) {
	var v struct {
		Model string `json:"model"`
	}
	err := unmarshal(body, &v)
	return v.Model, err
}
