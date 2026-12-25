package dialect

import (
	"encoding/json/jsontext"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Class says what kind of failure happened, whichever provider it came from.
type Class string

const (
	RateLimit    Class = "rate_limit"
	Quota        Class = "quota"
	Overloaded   Class = "overloaded"
	Auth         Class = "auth"
	NotFound     Class = "not_found"
	Unreachable  Class = "unreachable"
	FirstToken   Class = "no_first_token"
	Stalled      Class = "stalled"
	Server       Class = "server_error"
	TooLong      Class = "too_long"
	Policy       Class = "policy"
	BadReasoning Class = "reasoning_rejected" // earlier reasoning the member cannot use
	BadRequest   Class = "bad_request"
	Resting      Class = "all_resting"
	Denied       Class = "denied"  // the agent's own key was refused
	Limited      Class = "limited" // a limit set on the agent's key
	Loop         Class = "loop"
	Different    Class = "vectors_differ"  // its vectors are not those of the model
	Expired      Class = "session_expired" // a realtime session reached its time limit, which is nobody's fault
)

// OutcomeUnknown is the code of a failure after which a video may be in the
// making, or not. Agents have to be able to tell it from others.
const OutcomeUnknown = "outcome_unknown"

// APIError is a failure in a form every codec can express.
type APIError struct {
	Class       Class
	Status      int
	Type        string
	Code        string
	Message     string
	Param       string // the request field at fault, when the provider says
	RetryAfter  time.Duration
	ShouldRetry *bool
	ResetAt     time.Time
	Raw         []byte      // the provider's own body, for returning it unchanged
	Header      http.Header // the provider's own headers, if the agent called with its own login
}

func (e *APIError) Error() string { return string(e.Class) + ": " + e.Message }

// HTTPStatus is the status the agent should see.
func (e *APIError) HTTPStatus() int {
	switch e.Class {
	case RateLimit, Limited:
		return 429
	case Overloaded, Resting:
		return 503
	case Denied:
		return 401
	case TooLong:
		if e.Status == 413 {
			return 413
		}
		return 400
	case Loop:
		return 400
	case Quota, Auth, Unreachable, Server, Stalled, FirstToken:
		if e.Status >= 500 {
			return e.Status
		}
		return 502
	}
	if e.Status >= 400 {
		return e.Status
	}
	return 400
}

// FailOver reports whether another member might succeed where this one failed.
func (c Class) FailOver() bool {
	switch c {
	case RateLimit, Quota, Overloaded, Auth, NotFound, Unreachable, FirstToken, Stalled, Server:
		return true
	}
	return false
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

type errorDetail struct {
	Reason     string `json:"reason"`
	RetryDelay string `json:"retryDelay"`
	Violations []struct {
		QuotaID string `json:"quotaId"`
	} `json:"violations"`
}

type errorBody struct {
	Type     string         `json:"type"`
	Code     jsontext.Value `json:"code"` // a word, or the status as a number
	Status   string         `json:"status"`
	Message  string         `json:"message"`
	Param    string         `json:"param"`
	Details  jsontext.Value `json:"details"`
	ResetsAt jsontext.Value `json:"resets_at"`
	Metadata *struct {
		LimitSource string         `json:"limit_source"`
		ResetsAt    string         `json:"resets_at"`
		Reasons     jsontext.Value `json:"reasons"`
		Flagged     string         `json:"flagged_input"`
	} `json:"metadata"`
}

// parseError finds the error inside the shapes providers use.
func parseError(body []byte) (e errorBody) {
	raw := jsontext.Value(body)
	if !raw.IsValid(lenientText) {
		return e
	}
	if raw.Kind() == '[' { // Google wraps streamed errors in an array
		var list []jsontext.Value
		if unmarshal(raw, &list) != nil || len(list) == 0 {
			return e
		}
		raw = list[0]
	}
	var outer struct {
		Error    jsontext.Value `json:"error"`
		Response *struct {
			Error jsontext.Value `json:"error"`
		} `json:"response"`
		Detail jsontext.Value `json:"detail"`
	}
	if unmarshal(raw, &outer) != nil {
		return e
	}
	inner := outer.Error
	if outer.Response != nil && !isNull(outer.Response.Error) {
		inner = outer.Response.Error
	}
	switch {
	case inner.Kind() == '{':
		_ = unmarshal(inner, &e)
	case inner.Kind() == '"':
		_ = unmarshal(inner, &e.Message)
	case !isNull(outer.Detail):
		e.Message = detailText(outer.Detail)
	default:
		_ = unmarshal(raw, &e)
	}
	return e
}

// detailText reads a list of faults the way FastAPI writes it. Each of them also
// quotes the input, which may be the user's words and doesn't belong in a log.
func detailText(raw jsontext.Value) string {
	var text string
	var faults []struct {
		At  []jsontext.Value `json:"loc"`
		Msg string           `json:"msg"`
	}
	switch {
	case raw.Kind() == '"' && unmarshal(raw, &text) == nil:
		return text
	case raw.Kind() != '[' || unmarshal(raw, &faults) != nil:
		return strings.Trim(compact(raw), `"`)
	}
	var out []string
	for _, f := range faults {
		var at []string
		for _, p := range f.At {
			if p := strings.Trim(string(p), `"`); p != "body" {
				at = append(at, p)
			}
		}
		out = append(out, strings.TrimPrefix(strings.Join(at, ".")+": "+f.Msg, ": "))
	}
	return strings.Join(out, "; ")
}

var typeStatus = map[string]int{
	"overloaded_error": 529, "rate_limit_error": 429, "billing_error": 402, "authentication_error": 401, "permission_error": 403,
	"not_found_error": 404, "request_too_large": 413, "invalid_request_error": 400, "timeout_error": 504, "api_error": 500,
	"service_unavailable_error": 503, "server_error": 500, "insufficient_quota": 429,
}

var codeStatus = map[string]int{
	"rate_limit_exceeded": 429, "slow_down": 429, "server_is_overloaded": 503, "server_error": 500,
	"context_length_exceeded": 400, "invalid_prompt": 400, "invalid_api_key": 401, "model_not_found": 404,
}

var (
	quotaCodes = []string{
		"credit_balance_exhausted", "billing_not_active", "insufficient_quota", "billing_hard_limit_reached",
		"organization_spend_limit_exceeded", "project_spend_limit_exceeded", "api_key_spend_limit_exceeded",
		"organization_usage_limit_exceeded", "spend_limit_reached", "usage_limit_reached",
		"enforced_spend_limit_reached", "contract_spend_limit_reached",
		"linked_organization_billing_unavailable", "linked_organization_spend_limit_reached",
	}
	policyCodes = []string{
		"misalignment_policy_violation", "bio_policy", "cyber_policy", "content_policy_violation", "content_filter", "moderation_blocked",
	}
	// Account problems that providers report as an ordinary bad request.
	accountCodes = []string{
		"organization_on_hold", "claude_code_key_creator_not_member", "cmek_key_disabled", "inference_geo_required",
		"access_transparency_not_approved", "human_review_exemption_not_approved", "storage_not_approved", "cmek_not_approved",
	}
	tooLongText = regexp.MustCompile(`prompt is too long|maximum context length|exceeds? the (available )?context|exceeds the maximum number of tokens|` +
		`context (window|length|size) (is |was )?(exceeded|limit)|exceeds? (the )?(model's )?(maximum )?context|input is too long|longer than the model's context|is too large to process`)
	regainText = regexp.MustCompile(`regain access on (\d{4}-\d{2}-\d{2}) at (\d{2}:\d{2}) UTC`)
)

// UnsupportedFeature is the router's own code for what a member can't do and
// another one may. No provider uses it.
const UnsupportedFeature = "unsupported_feature"

// A chat template or tokenizer that can't take a conversation. That says nothing
// about the server, or about other members.
var templateText = regexp.MustCompile(`jinja exception|parser for this template|roles must alternate|message must be at the beginning|unexpected (message )?role\b|tool call id was`)

var refusedFeature = regexp.MustCompile(`\b(?:is|are) not supported\b|\bdoes not support\b`)

// Classify reads a provider's failure. status is 0 for an error that arrived
// inside a stream.
func Classify(f Format, status int, h http.Header, body []byte) *APIError {
	w := parseError(body)
	code := ""
	if w.Code.Kind() == '"' {
		_ = unmarshal(w.Code, &code)
	} else if !isNull(w.Code) && status == 0 {
		_ = unmarshal(w.Code, &status)
	}
	var details []errorDetail
	switch w.Details.Kind() {
	case '[':
		_ = unmarshal(w.Details, &details)
	case '{':
		var d struct {
			ErrorCode string `json:"error_code"`
		}
		if unmarshal(w.Details, &d) == nil && d.ErrorCode != "" {
			code = d.ErrorCode
		}
	}
	if status == 0 {
		if status = codeStatus[code]; status == 0 {
			status = typeStatus[w.Type]
		}
	}

	e := &APIError{Status: status, Type: w.Type, Code: code, Message: w.Message, Param: w.Param, Raw: slices.Clone(body)}
	if text := strings.TrimSpace(string(body)); e.Message == "" && strings.HasPrefix(h.Get("Content-Type"), "text/plain") && text != "" {
		e.Message = strings.ToValidUTF8(text[:min(len(text), 300)], "")
	}
	if e.Message == "" {
		e.Message = "The member answered with status " + strconv.Itoa(status) + " and no explanation."
	}
	e.RetryAfter = retryAfter(h)
	if v := h.Get("x-should-retry"); v != "" {
		e.ShouldRetry = ptr(v == "true")
	}
	perDay, badKey := false, false
	for _, d := range details {
		if v, err := time.ParseDuration(d.RetryDelay); err == nil && e.RetryAfter == 0 {
			e.RetryAfter = max(v, time.Second)
		}
		badKey = badKey || d.Reason == "API_KEY_INVALID"
		for _, v := range d.Violations {
			perDay = perDay || strings.Contains(v.QuotaID, "PerDay")
		}
	}
	msg := strings.ToLower(w.Message)
	limit := ""
	if m := w.Metadata; m != nil {
		limit = m.LimitSource
		if at, err := time.Parse(time.RFC3339, m.ResetsAt); err == nil {
			e.ResetAt = at
		}
	}
	if !isNull(w.ResetsAt) {
		var at int64
		if unmarshal(w.ResetsAt, &at) == nil && at > 0 {
			e.ResetAt = time.Unix(at, 0)
		}
	}
	if m := regainText.FindStringSubmatch(w.Message); m != nil {
		e.ResetAt, _ = time.Parse("2006-01-02 15:04", m[1]+" "+m[2])
	}
	planUsedUp := h.Get("anthropic-ratelimit-unified-status") == "rejected"
	if at, err := strconv.ParseInt(h.Get("anthropic-ratelimit-unified-reset"), 10, 64); err == nil && planUsedUp {
		e.ResetAt = time.Unix(at, 0)
	}

	flagged := w.Metadata != nil && (w.Metadata.Flagged != "" || !isNull(w.Metadata.Reasons))
	blockedPrompt := code == "invalid_prompt" && (strings.Contains(msg, "policy") || strings.Contains(msg, "flagged") || strings.Contains(msg, "blocked"))
	aboutReasoning := (strings.Contains(msg, "thinking") || strings.Contains(msg, "thought")) && strings.Contains(msg, "signature") ||
		strings.Contains(msg, "thinking") && strings.Contains(msg, "cannot be modified")

	switch {
	case slices.Contains(policyCodes, code) || flagged || blockedPrompt:
		e.Class = Policy
	case (status == 400 || status >= 500) && templateText.MatchString(msg):
		e.Class, e.Status, e.Code = BadRequest, 400, UnsupportedFeature
	case status >= 500 && refusedFeature.MatchString(msg): // llama.cpp says this with a 500
		e.Class, e.Status = BadRequest, 400
	case status != 429 && (code == "context_length_exceeded" || w.Type == "exceed_context_size_error" || status == 413 || tooLongText.MatchString(msg)):
		e.Class = TooLong
	case code == "invalid_encrypted_content" || status == 400 && aboutReasoning:
		e.Class = BadReasoning
	case limit == "openrouter_in_flight_budget":
		e.Class = RateLimit
	case status == 402 || slices.Contains(quotaCodes, code) || slices.Contains(quotaCodes, w.Type) || w.Type == "billing_error" || perDay || planUsedUp ||
		status == 403 && strings.HasPrefix(limit, "openrouter_") ||
		strings.Contains(msg, "credit balance is too low") || strings.Contains(msg, "specified api usage limits"):
		e.Class = Quota
	case status == 429:
		e.Class = RateLimit
	case code == "authorization_check_inconclusive":
		e.Class = Server
	case status == 529 || status == 503:
		e.Class = Overloaded
	case status == 401 || status == 403 || badKey || slices.Contains(accountCodes, code):
		e.Class = Auth
	case status == 404:
		e.Class = NotFound
	case status >= 500 || status == 408 || status < 400:
		e.Class = Server
	default:
		e.Class = BadRequest
	}
	return e
}

// retryAfter reads the wait a provider asks for, at least a second if it asks
// for any.
func retryAfter(h http.Header) time.Duration {
	if ms, err := strconv.ParseFloat(h.Get("retry-after-ms"), 64); err == nil && ms > 0 {
		return time.Duration(ms * float64(time.Millisecond))
	}
	v := h.Get("retry-after")
	if v == "" {
		return 0
	}
	if s, err := strconv.ParseFloat(v, 64); err == nil {
		return max(time.Duration(min(s, 1e8)*float64(time.Second)), time.Second)
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(time.Until(at), time.Second)
	}
	return 0
}
