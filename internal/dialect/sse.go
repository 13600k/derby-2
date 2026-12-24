package dialect

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// ErrLineTooLong means a stream line passed the reader's limit.
var ErrLineTooLong = errors.New("stream line is too long")

// SSE is one server-sent event. Raw holds its exact bytes, blank line included.
type SSE struct {
	Event string
	Data  []byte
	Raw   []byte
}

// Comment reports an event with no data, such as a keep-alive.
func (s SSE) Comment() bool { return len(s.Data) == 0 && s.Event == "" }

type SSEReader struct {
	r   *bufio.Reader
	max int
}

func NewSSEReader(r io.Reader, maxEvent int) *SSEReader {
	return &SSEReader{r: bufio.NewReaderSize(r, 32<<10), max: maxEvent}
}

// Next returns the next event. A final event without a trailing blank line is
// still returned; io.EOF follows it.
func (s *SSEReader) Next() (SSE, error) {
	var ev SSE
	hasData := false
	for {
		line, err := s.line(s.max - len(ev.Raw))
		ev.Raw = append(ev.Raw, line...)
		if err != nil && err != io.EOF {
			return SSE{}, err
		}
		body := bytes.TrimRight(line, "\r\n")
		if len(line) > 0 && len(body) == 0 { // blank line ends the event
			if len(ev.Raw) > len(line) {
				return ev, nil
			}
			ev.Raw = ev.Raw[:0]
		}
		if len(body) > 0 && body[0] != ':' {
			name, value, _ := bytes.Cut(body, []byte(":"))
			value = bytes.TrimPrefix(value, []byte(" "))
			switch string(name) {
			case "event":
				ev.Event = string(value)
			case "data":
				if hasData {
					ev.Data = append(ev.Data, '\n')
				}
				ev.Data = append(ev.Data, value...)
				hasData = true
			}
		}
		if err == io.EOF {
			if len(ev.Raw) > 0 {
				return ev, nil
			}
			return SSE{}, io.EOF
		}
	}
}

func (s *SSEReader) line(max int) ([]byte, error) {
	var out []byte
	for {
		part, err := s.r.ReadSlice('\n')
		if len(out)+len(part) > max {
			return nil, ErrLineTooLong
		}
		out = append(out, part...)
		if err != bufio.ErrBufferFull {
			return out, err
		}
	}
}

// AppendSSE writes one event. data must not contain newlines.
func AppendSSE(dst []byte, event string, data []byte) []byte {
	if event != "" {
		dst = append(dst, "event: "...)
		dst = append(dst, event...)
		dst = append(dst, '\n')
	}
	dst = append(dst, "data: "...)
	dst = append(dst, data...)
	return append(dst, "\n\n"...)
}
