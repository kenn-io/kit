package embedclient

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/httpretry"
)

// ErrInvalidVector reports that the provider returned a vector that failed
// validation: wrong width, a null or non-finite component, or a zero norm.
// A *VectorError identifies the input when the provider returned a vector.
var ErrInvalidVector = errors.New("embed vector is invalid")

// ErrResponseTooLarge reports a response body above Transport.MaxResponseBytes.
var ErrResponseTooLarge = errors.New("embed response exceeds the configured cap")

// VectorError is an invalid vector for one input. Index is the position in
// the inputs passed to Embed, EmbedTexts, or the EncodeFunc call. It matches
// ErrInvalidVector with errors.Is.
type VectorError struct {
	Index int
	Err   error
}

func (e *VectorError) Error() string {
	return fmt.Sprintf("embed vector %d: %v", e.Index, e.Err)
}

func (e *VectorError) Unwrap() []error { return []error{ErrInvalidVector, e.Err} }

// TransportError is a request that did not produce an HTTP response, such as
// a DNS, connection, or TLS failure. Its message omits the cause, because
// transport errors can name internal hosts. Unwrap returns the cause, so
// errors.As and errors.Is still reach it. Cancellation and deadline errors
// are returned wrapped in TransportError too.
type TransportError struct {
	Err error
}

func (e *TransportError) Error() string {
	if e.Timeout() {
		return "embed request timed out"
	}
	return "embed request failed"
}

// Timeout reports whether the underlying transport error timed out.
func (e *TransportError) Timeout() bool {
	err, ok := errors.AsType[net.Error](e.Err)
	return ok && err.Timeout()
}

func (e *TransportError) Unwrap() error { return e.Err }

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
	// ReasonInputFailed is an input that got an invalid vector twice while the
	// model embedded an ordinary sentence.
	ReasonInputFailed
)

func (r Reason) String() string {
	switch r {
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
	case ReasonInputFailed:
		return "input could not be embedded"
	case ReasonUnavailable:
		return "unavailable"
	default:
		return "unknown"
	}
}

// APIError is a non-2xx embedding response, or a repeated invalid vector in
// any successful one, with StatusCode 200. Reason classifies it; the
// provider body is read only to classify and is never kept or echoed.
// Message holds guidance for selected errors from a Kit service.
type APIError struct {
	StatusCode int
	RetryAfter time.Duration
	Reason     Reason
	Message    string
}

// kennembedBusyError distinguishes local backpressure without changing APIError.
type kennembedBusyError struct{ *APIError }

func (e *kennembedBusyError) Unwrap() error { return e.APIError }

type requestLimitError struct{ err *APIError }

func (e *requestLimitError) Error() string { return e.err.Error() }

func (e *requestLimitError) Unwrap() error { return e.err }

func publicError(err error) error {
	if busy, ok := errors.AsType[*kennembedBusyError](err); ok {
		return busy.APIError
	}
	if limited, ok := errors.AsType[*requestLimitError](err); ok {
		return limited.err
	}
	return err
}

func (e *APIError) Error() string {
	result := fmt.Sprintf("embed endpoint returned %d (%s)", e.StatusCode, e.Reason)
	if e.Message != "" {
		result += ": " + e.Message
	}
	return result
}

func (e *APIError) Is(target error) bool {
	return target == embedmodel.ErrUnsupportedContent && e.Reason == ReasonUnsupportedContent
}

// InputRejected reports that the endpoint refused this input itself: it is
// too long, refused by policy, or repeatedly gets an invalid vector.
// The same input will fail again, and other inputs may succeed. A 400 Kit cannot attribute to the input is not an input
// rejection.
func (e *APIError) InputRejected() bool {
	return e.Reason == ReasonInputTooLong || e.Reason == ReasonContentPolicy || e.Reason == ReasonInputFailed
}

// CredentialsRejected reports that the key or the permission was refused.
// That is not a reason to skip one document.
func (e *APIError) CredentialsRejected() bool {
	return e.Reason != ReasonInvalidRequest && (e.Reason == ReasonCredentials || e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden)
}

// Retryable reports a response that may succeed later: 408, 429, or a 5xx that
// did not reject the input.
// Check RetryAfter for the delay the provider asked for.
func (e *APIError) Retryable() bool {
	return !e.CredentialsRejected() && !e.InputRejected() && (e.StatusCode == http.StatusRequestTimeout || e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500)
}

// maxErrorBody bounds how much of a failed response Kit reads to classify it.
const maxErrorBody = 4096

type statusCode struct {
	status int
	code   string
}

var guidanceStatusCodes = map[statusCode]struct{}{
	{http.StatusRequestEntityTooLarge, "input_too_long"}:     {},
	{http.StatusUnsupportedMediaType, "unsupported_content"}: {},
	{http.StatusNotFound, "model_not_found"}:                 {},
	{http.StatusForbidden, "model_not_found"}:                {},
}

// newAPIError reads one byte past maxErrorBody to detect oversized responses.
// It classifies the first maxErrorBody bytes and retains selected guidance.
func newAPIError(resp *http.Response, api embedconfig.API) error {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1))
	complete := readErr == nil && len(body) <= maxErrorBody
	if len(body) > maxErrorBody {
		body = body[:maxErrorBody]
	}
	retryAfter, _ := httpretry.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now(), 0)
	err := &APIError{
		StatusCode: resp.StatusCode,
		RetryAfter: retryAfter,
		Reason:     classifyFailure(resp.StatusCode, body),
	}
	code, message := errorDetail(body)
	if _, ok := guidanceStatusCodes[statusCode{resp.StatusCode, code}]; api == embedconfig.APIKit && complete && ok {
		err.Message = guidanceText(message)
	}
	message = strings.ToLower(message)
	if api == embedconfig.APIVertex && resp.StatusCode == http.StatusBadRequest && err.Reason == ReasonUnknown && strings.Contains(message, "token") && (sizeLimit(message) || containsAny(message, "up to")) {
		err.Reason = ReasonInputTooLong
	}
	if complete && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) && err.Reason == ReasonUnknown && requestLimit(message) {
		return &requestLimitError{err: err}
	}
	if complete && resp.StatusCode == http.StatusInternalServerError && containsAny(string(body), "json: unsupported value: NaN", "json: unsupported value: +Inf", "json: unsupported value: -Inf") {
		// Ollama before 0.30 fails the whole request when one vector is not finite.
		return errors.Join(err, ErrInvalidVector)
	}
	return err
}

func guidanceText(message string) string {
	message = strings.Map(func(r rune) rune {
		directional := r >= '\u2066' && r <= '\u2069'
		if (unicode.IsControl(r) && !unicode.IsSpace(r)) || (unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d' && !directional) {
			return -1
		}
		return r
	}, message)
	return strings.Join(strings.Fields(message), " ")
}

func classifyTransport(err error) error {
	if errors.Is(err, ErrOrigin) {
		return ErrOrigin
	}
	return &TransportError{Err: err}
}

// remapVectorIndex rewrites the index of a VectorError in err with index.
// Each request numbers its own inputs; callers see their own positions.
func remapVectorIndex(err error, index func(int) int) error {
	if vectorErr, ok := errors.AsType[*VectorError](err); ok {
		vectorErr.Index = index(vectorErr.Index)
	}
	return err
}
