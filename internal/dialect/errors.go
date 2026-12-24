package dialect

import (
	"net/http"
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
)

// APIError is a failure in a form every codec can express.
type APIError struct {
	Class       Class
	Status      int
	Type        string
	Code        string
	Message     string
	RetryAfter  time.Duration
	ShouldRetry *bool
	ResetAt     time.Time
	Raw         []byte // the provider's own body, for returning it unchanged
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
	case TooLong, Loop:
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

// Classify reads a provider's failure. Filled in by the failure table.
func Classify(f Format, status int, h http.Header, body []byte) *APIError {
	return &APIError{Class: Server, Status: status, Message: string(body)}
}
