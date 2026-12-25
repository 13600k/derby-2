package dialect

import (
	"net/http"
	"regexp"
	"testing"
)

// Kimi's own IDs look like functions.read:0, and Claude takes only letters,
// digits, _ and -. An agent sends back what it was given.
func TestReplyIDsSuitEveryMember(t *testing.T) {
	for _, id := range []string{"functions.read:0", "call_1", "", "länge"} {
		f := NewFixer(ReplyMeta{ID: "r", Request: &Request{}})
		var got string
		for _, e := range f.Fix([]Event{
			{Kind: EvStart},
			{Kind: EvBlockStart, Block: &Block{Kind: KindToolCall, Call: &ToolCall{ID: id, Name: "read"}}},
			{Kind: EvBlockStop},
		}) {
			if e.Kind == EvBlockStart {
				got = e.Block.Call.ID
			}
		}
		if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,40}$`).MatchString(got) || plainName(id) && got != id {
			t.Errorf("%q became %q", id, got)
		}
	}
}

func TestShortIDs(t *testing.T) {
	o := EncodeOptions{Accepts: rejects("tool_ids")}
	a, b := o.wireID("toolu_01"), o.wireID("toolu_02")
	if !regexp.MustCompile(`^[a-zA-Z0-9]{9}$`).MatchString(a) || a == b || a != o.wireID("toolu_01") {
		t.Fatalf("%q %q", a, b)
	}
	if got := o.wireID("D681PevKs"); got != "D681PevKs" {
		t.Fatalf("changed an ID that fits to %q", got)
	}
}

func TestClassifyTemplateErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
	}{
		{500, `{"error":{"code":500,"message":"\n------------\nWhile executing CallExpression at line 85\nError: Jinja Exception: System message must be at the beginning.","type":"server_error"}}`},
		{500, `{"error":{"code":500,"message":"Unable to generate parser for this template. Automatic parser generation failed: x","type":"server_error"}}`},
		{400, `{"object":"error","message":"Conversation roles must alternate user/assistant/user/assistant/...","type":"BadRequestError","param":null,"code":400}`},
		{400, `{"object":"error","message":"Unexpected role 'user' after role 'tool'","type":"invalid_request_message_order","param":null,"code":"3230"}`},
		{400, `{"object":"error","message":"Tool call id was call_1 but must be a-z, A-Z, 0-9, with a length of 9.","type":"invalid_function_call","param":null,"code":"3280"}`},
	} {
		if e := Classify(Chat, c.status, http.Header{}, []byte(c.body)); e.Class != BadRequest || e.HTTPStatus() != 400 || e.Code != UnsupportedFeature {
			t.Errorf("%s: %s, %d, %s", c.body, e.Class, e.HTTPStatus(), e.Code)
		}
	}
	if e := Classify(Chat, 500, http.Header{}, []byte(`{"error":{"message":"slot unavailable"}}`)); e.Class != Server {
		t.Errorf("%+v", e)
	}
}
