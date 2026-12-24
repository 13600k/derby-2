package dialect

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	oai := func(typ, code, msg string) string {
		return string(marshal(obj{"error": obj{"type": typ, "code": code, "message": msg, "param": nil}}))
	}
	ant := func(typ, msg string, details any) string {
		return string(marshal(obj{"type": "error", "error": obj{"type": typ, "message": msg, "details": details}, "request_id": "req_1"}))
	}
	goog := func(code int, status, msg string, details ...obj) string {
		return string(marshal(obj{"error": obj{"code": code, "status": status, "message": msg, "details": details}}))
	}
	perDay := obj{"@type": "type.googleapis.com/google.rpc.QuotaFailure", "violations": []obj{{"quotaId": "GenerateRequestsPerDayPerProjectPerModel-FreeTier"}}}
	perMinute := obj{"@type": "type.googleapis.com/google.rpc.QuotaFailure", "violations": []obj{{"quotaId": "GenerateRequestsPerMinutePerProjectPerModel"}}}
	retryIn := obj{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": "34.5s"}
	head := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	soon := time.Now().Add(3 * time.Hour)

	for _, c := range []struct {
		name   string
		f      Format
		status int
		h      http.Header
		body   string
		want   Class
		wait   time.Duration
	}{
		{"openai rate limit", Chat, 429, head("retry-after", "7"), oai("requests", "rate_limit_exceeded", "Rate limit reached"), RateLimit, 7 * time.Second},
		{"openai ms header wins", Chat, 429, head("retry-after-ms", "1500", "retry-after", "2"), oai("tokens", "rate_limit_exceeded", "x"), RateLimit, 1500 * time.Millisecond},
		{"openai slow down", Chat, 429, nil, oai("rate_limit_error", "slow_down", "x"), RateLimit, 0},
		{"openai credits", Responses, 429, nil, oai("insufficient_quota", "credit_balance_exhausted", "x"), Quota, 0},
		{"openai old quota", Chat, 429, nil, oai("insufficient_quota", "insufficient_quota", "You exceeded your current quota"), Quota, 0},
		{"openai billing", Chat, 429, nil, oai("", "billing_not_active", "x"), Quota, 0},
		{"openai org spend", Chat, 429, nil, oai("", "organization_spend_limit_exceeded", "x"), Quota, 0},
		{"openai project spend", Chat, 429, nil, oai("", "project_spend_limit_exceeded", "x"), Quota, 0},
		{"openai key spend", Chat, 429, nil, oai("", "api_key_spend_limit_exceeded", "x"), Quota, 0},
		{"openai usage limit", Chat, 429, nil, oai("", "organization_usage_limit_exceeded", "x"), Quota, 0},
		{"openai overloaded", Chat, 503, nil, oai("service_unavailable_error", "server_is_overloaded", "x"), Overloaded, 0},
		{"openai too long", Chat, 400, nil, oai("invalid_request_error", "context_length_exceeded", "x"), TooLong, 0},
		{"openai policy prompt", Responses, 400, nil, oai("invalid_request_error", "invalid_prompt", "Your prompt was flagged as potentially violating our usage policy."), Policy, 0},
		{"openai bad prompt", Responses, 400, nil, oai("invalid_request_error", "invalid_prompt", "Invalid request."), BadRequest, 0},
		{"openai misalignment", Responses, 403, nil, oai("", "misalignment_policy_violation", "x"), Policy, 0},
		{"openai other reasoning", Responses, 400, nil, oai("invalid_request_error", "invalid_encrypted_content", "x"), BadReasoning, 0},
		{"openai bad key", Chat, 401, nil, oai("invalid_request_error", "invalid_api_key", "x"), Auth, 0},
		{"openai no model", Chat, 404, nil, oai("invalid_request_error", "model_not_found", "x"), NotFound, 0},
		{"openai stream failure", Responses, 0, nil, `{"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"x"}}}`, RateLimit, 0},
		{"openai stream error event", Responses, 0, nil, `{"type":"error","code":"server_is_overloaded","message":"x"}`, Overloaded, 0},

		{"anthropic rate limit", Messages, 429, head("retry-after", "12"), ant("rate_limit_error", "x", nil), RateLimit, 12 * time.Second},
		{"anthropic billing", Messages, 402, nil, ant("billing_error", "x", nil), Quota, 0},
		{"anthropic enforced spend", Messages, 429, nil, ant("rate_limit_error", "x", obj{"error_code": "enforced_spend_limit_reached"}), Quota, 0},
		{"anthropic contract spend", Messages, 429, nil, ant("rate_limit_error", "x", obj{"error_code": "contract_spend_limit_reached"}), Quota, 0},
		{"anthropic ramp", Messages, 429, head("retry-after", "3"), ant("rate_limit_error", "x", obj{"error_code": "ramp_limit_exceeded"}), RateLimit, 3 * time.Second},
		{"anthropic plan used up", Messages, 429, head("anthropic-ratelimit-unified-status", "rejected", "anthropic-ratelimit-unified-reset", itoa(soon.Unix())), ant("rate_limit_error", "x", nil), Quota, 0},
		{"anthropic low balance", Messages, 400, nil, ant("invalid_request_error", "Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing.", nil), Quota, 0},
		{"anthropic own limit", Messages, 400, nil, ant("invalid_request_error", "You have reached your specified API usage limits. You will regain access on 2099-01-01 at 00:00 UTC.", nil), Quota, 0},
		{"anthropic too long", Messages, 400, nil, ant("invalid_request_error", "prompt is too long: 210000 tokens > 200000 maximum", nil), TooLong, 0},
		{"anthropic too large", Messages, 413, nil, ant("request_too_large", "Request exceeds the maximum size", nil), TooLong, 0},
		{"anthropic overloaded", Messages, 529, nil, ant("overloaded_error", "Overloaded", nil), Overloaded, 0},
		{"anthropic stream overloaded", Messages, 0, nil, ant("overloaded_error", "Overloaded", nil), Overloaded, 0},
		{"anthropic signature", Messages, 400, nil, ant("invalid_request_error", "messages.1.content.0: Invalid `signature` in `thinking` block", nil), BadReasoning, 0},
		{"anthropic bad key", Messages, 401, nil, ant("authentication_error", "invalid x-api-key", nil), Auth, 0},
		{"anthropic on hold", Messages, 400, nil, ant("invalid_request_error", "x", obj{"error_code": "organization_on_hold"}), Auth, 0},
		{"anthropic bad request", Messages, 400, nil, ant("invalid_request_error", "tools.0: bad", nil), BadRequest, 0},

		{"google per minute", Gemini, 429, nil, goog(429, "RESOURCE_EXHAUSTED", "You exceeded your current quota", perMinute, retryIn), RateLimit, 34500 * time.Millisecond},
		{"google per day", Gemini, 429, nil, goog(429, "RESOURCE_EXHAUSTED", "You exceeded your current quota", perDay, retryIn), Quota, 34500 * time.Millisecond},
		{"google prepay", Gemini, 402, nil, goog(402, "RESOURCE_EXHAUSTED", "Your Prepay credit balance is depleted."), Quota, 0},
		{"google bad key", Gemini, 400, nil, goog(400, "INVALID_ARGUMENT", "API key not valid.", obj{"@type": "x", "reason": "API_KEY_INVALID"}), Auth, 0},
		{"google too long", Gemini, 400, nil, goog(400, "INVALID_ARGUMENT", "The input token count (1200000) exceeds the maximum number of tokens allowed (1048576)."), TooLong, 0},
		{"google overloaded", Gemini, 503, nil, goog(503, "UNAVAILABLE", "The model is overloaded."), Overloaded, 0},
		{"google signature", Gemini, 400, nil, goog(400, "INVALID_ARGUMENT", "Function call is missing a thought_signature in functionCall parts."), BadReasoning, 0},
		{"google in an array", Gemini, 429, nil, "[" + goog(429, "RESOURCE_EXHAUSTED", "x", retryIn) + "]", RateLimit, 34500 * time.Millisecond},

		{"openrouter credits", Chat, 402, nil, `{"error":{"code":402,"message":"Insufficient credits"}}`, Quota, 0},
		{"openrouter in flight", Chat, 402, head("retry-after", "4"), `{"error":{"code":402,"message":"x","metadata":{"limit_source":"openrouter_in_flight_budget"}}}`, RateLimit, 4 * time.Second},
		{"openrouter key limit", Chat, 403, nil, `{"error":{"code":403,"message":"x","metadata":{"limit_source":"openrouter_key_limit","resets_at":"2099-01-01T00:00:00Z"}}}`, Quota, 0},
		{"openrouter flagged", Chat, 403, nil, `{"error":{"code":403,"message":"x","metadata":{"reasons":["violence"],"flagged_input":"y"}}}`, Policy, 0},
		{"openrouter stream", Chat, 0, nil, `{"id":"g","error":{"code":502,"message":"Provider disconnected"},"choices":[]}`, Server, 0},

		{"llama.cpp loading", Chat, 503, nil, `{"error":{"code":503,"message":"Loading model","type":"unavailable_error"}}`, Overloaded, 0},
		{"llama.cpp too long", Chat, 400, nil, `{"error":{"code":400,"message":"request (26565 tokens) exceeds the available context size (16384 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":26565,"n_ctx":16384}}`, TooLong, 0},
		{"vllm too long", Chat, 400, nil, `{"object":"error","message":"This model's maximum context length is 4096 tokens. However, you requested 5000 tokens","type":"BadRequestError","param":null,"code":400}`, TooLong, 0},
		{"vllm no model", Chat, 404, nil, `{"object":"error","message":"The model x does not exist.","type":"NotFoundError","code":404}`, NotFound, 0},
		{"fastapi", Chat, 422, nil, `{"detail":[{"msg":"bad"}]}`, BadRequest, 0},
		{"proxy page", Chat, 502, nil, "<html><body><h1>502 Bad Gateway</h1></body></html>", Server, 0},
		{"token limit is not length", Chat, 429, nil, oai("tokens", "rate_limit_exceeded", "Request too large for gpt on tokens per min. Limit 30000, maximum context length n/a"), RateLimit, 0},
		{"empty", Chat, 500, nil, "", Server, 0},
		{"llama.cpp without images", Chat, 500, nil, `{"error":{"code":500,"message":"image input is not supported - hint: if this is unexpected, you may need to provide the mmproj","type":"server_error"}}`, BadRequest, 0},

		{"retry negative", Chat, 429, head("retry-after", "-5"), "{}", RateLimit, time.Second},
		{"retry week", Chat, 429, head("retry-after", "604800"), "{}", RateLimit, 7 * 24 * time.Hour},
		{"retry nonsense", Chat, 429, head("retry-after", "soon"), "{}", RateLimit, 0},
	} {
		e := Classify(c.f, c.status, c.h, []byte(c.body))
		if e.Class != c.want || e.RetryAfter != c.wait {
			t.Errorf("%s: got %s wait %v, want %s wait %v (%q)", c.name, e.Class, e.RetryAfter, c.want, c.wait, e.Message)
		}
		if e.Message == "" || strings.Contains(e.Message, "<") {
			t.Errorf("%s: message %q", c.name, e.Message)
		}
	}
}

func TestClassifyResetTimes(t *testing.T) {
	date := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	e := Classify(Chat, 429, http.Header{"Retry-After": {date}}, nil)
	if e.RetryAfter < 85*time.Second || e.RetryAfter > 91*time.Second {
		t.Fatalf("date gave %v", e.RetryAfter)
	}
	e = Classify(Chat, 429, http.Header{"Retry-After": {"Wed, 21 Oct 2015 07:28:00 GMT"}}, nil)
	if e.RetryAfter != time.Second {
		t.Fatalf("a past date gave %v", e.RetryAfter)
	}
	e = Classify(Messages, 400, nil, []byte(`{"error":{"type":"invalid_request_error","message":"You have reached your specified API usage limits. You will regain access on 2099-01-01 at 00:00 UTC."}}`))
	if e.ResetAt.Year() != 2099 {
		t.Fatalf("reset %v", e.ResetAt)
	}
	e = Classify(Chat, 500, http.Header{"X-Should-Retry": {"false"}}, nil)
	if e.ShouldRetry == nil || *e.ShouldRetry {
		t.Fatal("x-should-retry was ignored")
	}
	e = Classify(Chat, 400, nil, []byte(`{"error":{"type":"invalid_request_error","code":"unsupported_parameter","param":"temperature","message":"Unsupported parameter"}}`))
	if e.Param != "temperature" {
		t.Fatalf("param %q", e.Param)
	}
}
