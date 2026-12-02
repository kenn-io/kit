package inputrefusal

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

var ErrUnsupportedContent = errors.New("embed content is not text")

// Reason is the kind of failure an embedding endpoint reported. Kit derives
// it from the status and the provider's error body, then discards the body.
type Reason int

const (
	// ReasonUnknown is a failure Kit could not classify. Callers should not
	// treat it as a rejection of one input.
	ReasonUnknown Reason = iota
	// ReasonInputTooLong is an input over the model's token or context limit.
	ReasonInputTooLong
	// ReasonContentPolicy is an input the provider refused under its content
	// policy.
	ReasonContentPolicy
	// ReasonInvalidRequest is a request the endpoint can never accept as
	// sent, whatever the input: an unknown model, a wrong route, or an
	// unsupported field. It points at configuration.
	ReasonInvalidRequest
	// ReasonCredentials is a refused key or permission (401 or 403).
	ReasonCredentials
	// ReasonRateLimited is a rate-limit 429.
	ReasonRateLimited
	// ReasonUnavailable is a timeout or server failure (408 or 5xx).
	ReasonUnavailable
	ReasonUnsupportedContent
	// ReasonQuotaExhausted is a 429 reporting a spent balance or daily quota.
	ReasonQuotaExhausted
	// ReasonInvalidVector is a vector the endpoint could not produce.
	ReasonInvalidVector
)

func (r Reason) String() string {
	switch r {
	case ReasonInvalidVector:
		return "invalid vector"
	case ReasonInputTooLong:
		return "input too long"
	case ReasonContentPolicy:
		return "content refused by policy"
	case ReasonInvalidRequest:
		return "invalid request"
	case ReasonCredentials:
		return "credentials rejected"
	case ReasonRateLimited:
		return "rate limited"
	case ReasonQuotaExhausted:
		return "quota exhausted"
	case ReasonUnsupportedContent:
		return "unsupported content"
	case ReasonUnavailable:
		return "unavailable"
	default:
		return "unknown"
	}
}

// APIError describes an embedding endpoint failure. Reason classifies it; the
// provider body is read only to classify and is never kept or echoed.
// Message holds guidance for selected errors from a Kit service.
type APIError struct {
	StatusCode int
	RetryAfter time.Duration
	Reason     Reason
	Message    string
}

func (e *APIError) Error() string {
	if e.Reason == ReasonInvalidVector {
		return "embed endpoint returned an invalid vector"
	}
	result := fmt.Sprintf("embed endpoint returned %d (%s)", e.StatusCode, e.Reason)
	if e.Message != "" {
		result += ": " + e.Message
	}
	return result
}

func (e *APIError) Is(target error) bool {
	return target == ErrUnsupportedContent && e.Reason == ReasonUnsupportedContent
}

// InputRejected reports that the endpoint refused this input itself: it is
// too long, refused by policy, or produced an invalid vector alongside a
// successful document. The same input may fail again, and other
// inputs may succeed. A 400 Kit cannot attribute to the input is not an input
// rejection.
func (e *APIError) InputRejected() bool {
	return e.Reason == ReasonInputTooLong || e.Reason == ReasonContentPolicy || e.Reason == ReasonInvalidVector
}

// CredentialsRejected reports that the key or the permission was refused.
// That is not a reason to skip one document.
func (e *APIError) CredentialsRejected() bool {
	return e.Reason != ReasonInvalidRequest && (e.Reason == ReasonCredentials || e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden)
}

// Retryable reports a response that may succeed later: 408, 429, or a 5xx.
// Check RetryAfter for the delay the provider asked for.
func (e *APIError) Retryable() bool {
	return !e.CredentialsRejected() && (e.StatusCode == http.StatusRequestTimeout || e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500)
}
