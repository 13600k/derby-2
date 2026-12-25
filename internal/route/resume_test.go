package route

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/store"
)

var numbers = func() string {
	var b strings.Builder
	for i := range 200 {
		fmt.Fprintf(&b, "%d ", i)
	}
	return b.String()
}()

// seamless checks that a stream looks as if one server had written it.
func seamless(t *testing.T, f dialect.Format, raw string) {
	t.Helper()
	once := map[dialect.Format][]string{
		dialect.Chat:      {`"role":"assistant"`, `"finish_reason":"stop"`, "data: [DONE]"},
		dialect.Messages:  {"event: message_start", "event: content_block_start", "event: content_block_stop", "event: message_stop"},
		dialect.Responses: {"event: response.created", "event: response.output_item.added", "event: response.content_part.added", "event: response.output_text.done", "event: response.completed"},
	}[f]
	for _, s := range once {
		if n := strings.Count(raw, s); n != 1 {
			t.Errorf("%d times %s", n, s)
		}
	}
	ids, seq := map[string]bool{}, 0
	for _, line := range strings.Split(raw, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var v struct {
			ID     string `json:"id"`
			ItemID string `json:"item_id"`
			Seq    *int   `json:"sequence_number"`
		}
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			t.Fatal(err)
		}
		if id := v.ID + v.ItemID; id != "" {
			ids[id] = true
		}
		if v.Seq != nil {
			if *v.Seq != seq {
				t.Fatalf("event %d has number %d", seq, *v.Seq)
			}
			seq++
		}
	}
	if len(ids) > 1 {
		t.Errorf("the halves have different IDs: %v", ids)
	}
}

func TestCutReplyGoesOn(t *testing.T) {
	for _, mode := range []string{fakellm.Cut, fakellm.Stall, fakellm.ErrorMid} {
		for _, server := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages} {
			for _, agent := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages} {
				t.Run(fmt.Sprintf("%s/%s/%s", mode, server, agent), func(t *testing.T) {
					t.Parallel()
					g := newLlamas(t, server)
					g.cfg.Endpoints[1].Formats = []dialect.Format{server, dialect.Chat}
					for i := range g.fakes { // enough time for a busy computer
						g.member(i).Timers = store.Timers{Connect: 5, FirstToken: 10, Thinking: 10, Gap: 0.6}
					}
					g.fakes[0].Set("", mode+"+long")
					g.fakes[1].Set("", fakellm.Long)
					body := turn(agent, "ann", 1)
					j := g.job(agent, body, nil)
					j.Keep = true
					r := g.do(t.Context(), j)
					if r.Result.Err != nil || r.Collector.Err != nil || !r.Done || r.text() != numbers {
						t.Fatalf("%v, %v, %q", r.Result.Err, r.Collector.Err, r.text())
					}
					seamless(t, agent, r.raw)
					if len(r.Attempts) != 2 || r.Attempts[0].Class == "" || r.Attempts[0].Resumed || !r.Attempts[1].Resumed || r.Attempts[1].Class != "" {
						t.Errorf("%+v", r.Attempts)
					}
					if u := r.Reply.Usage; u.Output <= 7 || u.Prompt() == 0 || !r.Estimated || r.First == 0 {
						t.Errorf("%+v", u)
					}
					if !strings.Contains(string(r.Body), strings.TrimSpace(numbers)) {
						t.Errorf("the stored reply is not whole: %.300s", r.Body)
					}
					// The conversation lives on the second server now.
					if again := g.send(agent, turn(agent, "ann", 2)); again.by() != "b" {
						t.Errorf("%+v", again.Attempts)
					}
				})
			}
		}
	}
}

func TestReasoningGoesAlong(t *testing.T) {
	g := newLlamas(t, dialect.Chat)
	g.fakes[0].Set("", "cut+thought")
	if r := g.send(dialect.Messages, turn(dialect.Messages, "ann", 1)); r.Result.Err != nil || !strings.HasPrefix(r.text(), "Hello from") || strings.Count(r.text(), "Hello") != 1 {
		t.Fatalf("%v %q", r.Result.Err, r.text())
	}
	b := g.bodies(1)[0]
	if !strings.Contains(b, `"reasoning_content":"Let me think."`) || !strings.Contains(b, `"content":"Hello "`) {
		t.Errorf("the second server must see what the first one wrote: %s", b[max(0, len(b)-400):])
	}
}

func TestOtherServersAreTold(t *testing.T) {
	for _, kind := range []string{"vllm", "sglang"} {
		g := newRig(t, dialect.Chat, dialect.Chat)
		for i := range g.cfg.Endpoints {
			g.cfg.Endpoints[i].Kind, g.cfg.Endpoints[i].CacheGroup = kind, "gpu"
		}
		g.fakes[0].Set("", "cut+long")
		g.fakes[1].Set("", fakellm.Long)
		r := g.send(dialect.Messages, strings.Replace(turn(dialect.Messages, "ann", 1), `"max_tokens":100`, `"max_tokens":50`, 1))
		if r.Result.Err != nil || r.text() != numbers {
			t.Fatalf("%s: %v %q", kind, r.Result.Err, r.text())
		}
		if b := g.bodies(1)[0]; !strings.Contains(b, `"continue_final_message":true`) || !strings.Contains(b, `"add_generation_prompt":false`) || strings.Contains(b, `"max_tokens":50`) {
			t.Errorf("%s: %s", kind, b[max(0, len(b)-300):])
		}
	}
}

// TestCutReplyThatCannotGoOn: the agent gets one error, as before.
func TestCutReplyThatCannotGoOn(t *testing.T) {
	tools := `,"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]}`
	for name, c := range map[string]struct {
		mode, more string
		change     func(*rig)
	}{
		"inside a tool call":     {"cut+tool", tools, nil},
		"inside its reasoning":   {"cut+think", "}", nil},
		"another quantization":   {"cut+long", "}", func(g *rig) { g.fakes[1].Llama.Quant = "Q4" }},
		"no cache group":         {"cut+long", "}", func(g *rig) { g.cfg.Endpoints[0].CacheGroup = "" }},
		"the second is off":      {"cut+long", "}", func(g *rig) { g.member(1).Enabled = false }},
		"the second fails too":   {"cut+long", "}", func(g *rig) { g.fakes[1].Set("", fakellm.Broken) }},
		"the second breaks too":  {"cut+long", "}", func(g *rig) { g.fakes[1].Set("", "cut+long") }},
		"structured output":      {"cut+long", `,"response_format":{"type":"json_object"}}`, nil},
		"probabilities of words": {"cut+long", `,"logprobs":true}`, nil},
	} {
		g := newLlamas(t, dialect.Chat)
		g.fakes[0].Set("", c.mode)
		g.fakes[1].Set("", fakellm.Long)
		if c.change != nil {
			c.change(g)
		}
		body := strings.TrimSuffix(turn(dialect.Chat, "ann", 1), "}") + c.more
		r := g.send(dialect.Chat, body)
		if r.Result.Err == nil || r.Collector.Err == nil || r.Done || strings.Count(r.raw, `"error"`) != 1 || !strings.Contains(r.raw, "Send the request again") {
			t.Errorf("%s: %v, %d attempts: %s", name, r.Result.Err, len(r.Attempts), r.raw[max(0, len(r.raw)-300):])
		}
	}
}

func TestThirdServerGoesOn(t *testing.T) {
	g := newRig(t, dialect.Chat, dialect.Chat, dialect.Chat)
	folder := &fakellm.Folder{}
	for i := range g.fakes {
		g.fakes[i].Llama = &fakellm.Llama{Quant: "Q8_0", Build: "b1", Folder: folder}
		g.cfg.Endpoints[i].Kind, g.cfg.Endpoints[i].CacheGroup = "llamacpp", "shared"
		g.fakes[i].Set("", "cut+long")
	}
	g.fakes[2].Set("", fakellm.Long)
	r := g.send(dialect.Responses, turn(dialect.Responses, "ann", 1))
	if r.Result.Err != nil || r.text() != numbers || r.by() != "c" {
		t.Errorf("%v %q %+v", r.Result.Err, r.text(), r.Attempts)
	}
	seamless(t, dialect.Responses, r.raw)
}
