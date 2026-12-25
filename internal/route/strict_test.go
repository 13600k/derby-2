package route

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
)

// messy is a conversation that easygoing members take as it is: two system
// messages at the start and one in the middle, user messages in a row and right
// after a tool result, and a tool call ID that another member made.
func messy(f dialect.Format, id string) string {
	switch f {
	case dialect.Chat:
		return fmt.Sprintf(`{"model":"coder","stream":true,"chat_template_kwargs":{"enable_thinking":false},"messages":[
			{"role":"system","content":"rule one"},{"role":"developer","content":"rule two"},
			{"role":"user","name":"ann","content":"word one"},{"role":"user","content":"word two"},
			{"role":"assistant","content":"looking","tool_calls":[{"id":%q,"type":"function","function":{"name":"read","arguments":"{\"n\":1}"}}]},
			{"role":"tool","tool_call_id":%[1]q,"content":"result three"},
			{"role":"user","content":"word four"},{"role":"system","content":"note five"},{"role":"user","content":"word six"},
			{"role":"assistant","content":"answer seven"},{"role":"user","content":"word eight"}]}`, id)
	case dialect.Messages:
		return fmt.Sprintf(`{"model":"coder","stream":true,"max_tokens":500,"chat_template_kwargs":{"enable_thinking":false},"system":[{"type":"text","text":"rule one"},{"type":"text","text":"rule two"}],"messages":[
			{"role":"user","content":"word one"},{"role":"user","content":"word two"},
			{"role":"assistant","content":[{"type":"text","text":"looking"},{"type":"tool_use","id":%q,"name":"read","input":{"n":1}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":%[1]q,"content":"result three"},{"type":"text","text":"word four"}]},
			{"role":"system","content":"note five"},{"role":"user","content":"word six"},
			{"role":"assistant","content":"answer seven"},{"role":"user","content":"word eight"}]}`, id)
	}
	return fmt.Sprintf(`{"model":"coder","stream":true,"chat_template_kwargs":{"enable_thinking":false},"instructions":"rule one","input":[
		{"role":"developer","content":"rule two"},
		{"role":"user","content":"word one"},{"role":"user","content":"word two"},
		{"role":"assistant","content":"looking"},{"type":"function_call","call_id":%q,"name":"read","arguments":"{\"n\":1}"},
		{"type":"function_call_output","call_id":%[1]q,"output":"result three"},
		{"role":"user","content":"word four"},{"role":"developer","content":"note five"},{"role":"user","content":"word six"},
		{"role":"assistant","content":"answer seven"},{"role":"user","content":"word eight"}]}`, id)
}

func TestMembersWithStricterRules(t *testing.T) {
	const claudes = "toolu_01A09q90qw90lq917835lq9"
	for name, c := range map[string]struct {
		rule fakellm.Rule
		id   string
	}{
		"mistral":           {fakellm.MistralRules, claudes},
		"system first":      {fakellm.SystemFirst(400), claudes},
		"system first, 500": {fakellm.SystemFirst(500), claudes},
		"alternate":         {fakellm.Alternate, claudes},
		"plain ids":         {fakellm.PlainIDs, "functions.read:0"},
		"short ids":         {fakellm.ShortIDs, strings.Repeat("long_", 11)},
	} {
		for _, agent := range every {
			for _, speaks := range every {
				t.Run(fmt.Sprintf("%s, %s to %s", name, agent, speaks), func(t *testing.T) {
					g := newRig(t, speaks)
					g.fakes[0].Rule, g.fakes[0].Bare = c.rule, name == "mistral"
					body := messy(agent, c.id)
					r := g.send(agent, body)
					if r.text() != "Hello from a" || g.state(0).State != "ready" {
						t.Fatalf("%+v after %d calls", r.Result.Err, calls(g))
					}
					before := calls(g)
					if r := g.send(agent, body); r.text() != "Hello from a" || calls(g) != before+1 {
						t.Fatalf("it did not remember the rules: %d calls, then %d", before, calls(g))
					}
					sent := string(g.fakes[0].Requests()[before].Body)
					at := 0
					for _, w := range []string{"word one", "word two", "looking", "result three", "word four", "note five", "word six", "answer seven", "word eight"} {
						i := strings.Index(sent[at:], w)
						if i < 0 {
							t.Fatalf("%q is missing or in another place: %s", w, sent)
						}
						at += i
					}
					if !strings.Contains(sent, "rule one") || !strings.Contains(sent, "rule two") {
						t.Fatalf("lost instructions: %s", sent)
					}
					if agent == speaks && !strings.Contains(sent, `"chat_template_kwargs":{"enable_thinking":false}`) {
						t.Fatalf("lost a setting that has nothing to do with it: %s", sent)
					}
				})
			}
		}
	}
}

// Only the IDs change for a member that is strict about nothing else.
func TestOnlyToolCallIDsChange(t *testing.T) {
	const id = "toolu_01A09q90qw90lq917835lq9"
	for _, f := range every {
		g := newRig(t, f)
		g.member(0).Rejects = []string{"tool_ids"}
		body := messy(f, id)
		if r := g.send(f, body); r.text() != "Hello from a" || !r.Raw && r.Result.Err != nil {
			t.Fatalf("%s: %+v", f, r.Result.Err)
		}
		sent := g.fakes[0].Requests()[0].Body
		var want, got map[string]any
		_, rest, _ := bytes.Cut(sent, []byte(map[dialect.Format]string{dialect.Chat: `"tool_call_id":"`, dialect.Messages: `"tool_use_id":"`, dialect.Responses: `"call_id":"`}[f]))
		short, _, _ := bytes.Cut(rest, []byte(`"`))
		if len(short) != 9 || bytes.Contains(sent, []byte(id)) {
			t.Fatalf("%s: %s", f, sent)
		}
		if err := json.Unmarshal([]byte(strings.ReplaceAll(body, id, string(short))), &want); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(sent, &got); err != nil {
			t.Fatal(err)
		}
		delete(got, "stream_options")
		if want["model"] = "ok"; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: more than the IDs changed\n%v\n%v", f, got, want)
		}
	}
}

func TestMistralIsKnownToBeStrict(t *testing.T) {
	g := newRig(t, dialect.Chat)
	g.cfg.Endpoints[0].Kind = "mistral"
	g.fakes[0].Rule = func(ms []map[string]any, in map[string]any) (int, string) {
		if status, msg := fakellm.MistralRules(ms, in); strings.Contains(msg, "length of 9") {
			return status, msg
		}
		return 0, ""
	}
	if r := g.send(dialect.Chat, messy(dialect.Chat, "call_0")); r.text() != "Hello from a" || calls(g) != 1 {
		t.Fatalf("%+v after %d calls", r.Result.Err, calls(g))
	}
}

// A template that can't take a conversation says nothing about the server, or
// about other members.
func TestTemplateErrorsRestNobody(t *testing.T) {
	for _, agent := range every {
		g := newRig(t, dialect.Chat, dialect.Messages)
		g.fakes[0].Rule = fakellm.Stubborn
		if r := g.send(agent, messy(agent, "call_0")); r.by() != "b" || len(r.Attempts) != 2 {
			t.Fatalf("%s: %+v", agent, r.Result)
		}
		if g.state(0).State != "ready" {
			t.Fatalf("%s: the server rests: %+v", agent, g.state(0))
		}
	}
	g := newRig(t, dialect.Chat)
	g.fakes[0].Rule = fakellm.Stubborn
	r := g.send(dialect.Chat, hello)
	if e := r.Result.Err; e == nil || e.HTTPStatus() != 400 || !strings.Contains(e.Message, "parser for this template") {
		t.Fatalf("%+v", r.Result)
	}
}

// The first member's complaint is the answer when nobody else can help. It was
// made in another format than the agent's, so its raw words are of no use.
func TestRawErrorsAreInTheAgentsFormat(t *testing.T) {
	g := newRig(t, dialect.Chat, dialect.Messages)
	g.fakes[0].Set("", fakellm.BadRequest)
	g.fakes[1].Set("", fakellm.Broken)
	r := g.send(dialect.Messages, hello)
	if e := r.Result.Err; e == nil || e.Class != dialect.BadRequest || len(r.Attempts) != 2 {
		t.Fatalf("%+v", r.Result)
	}
	if r.Raw {
		t.Fatalf("a Chat error would reach a Messages agent: %s", r.Result.Err.Raw)
	}
}
