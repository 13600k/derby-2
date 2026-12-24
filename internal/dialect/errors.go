package dialect

import "time"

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
}

func (e *APIError) Error() string { return string(e.Class) + ": " + e.Message }

type Class string
