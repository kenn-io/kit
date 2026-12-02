package embedclient

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/internal/inputrefusal"
)

// ErrInvalidVector reports that the provider returned a vector that failed
// validation: wrong width, a null or non-finite component, or a zero norm.
// A *VectorError carries the input it belongs to.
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

// Reason classifies an embedding endpoint failure. String returns a short
// description of the reason, or "unknown" for an unrecognized value.
type Reason = inputrefusal.Reason

const (
	ReasonUnknown            = inputrefusal.ReasonUnknown            // The failure could not be classified.
	ReasonInputTooLong       = inputrefusal.ReasonInputTooLong       // The input exceeds the model's limit.
	ReasonContentPolicy      = inputrefusal.ReasonContentPolicy      // The provider refused the content.
	ReasonInvalidRequest     = inputrefusal.ReasonInvalidRequest     // The request itself is invalid.
	ReasonCredentials        = inputrefusal.ReasonCredentials        // The credentials or permission were refused.
	ReasonRateLimited        = inputrefusal.ReasonRateLimited        // The provider rate-limited the request.
	ReasonUnavailable        = inputrefusal.ReasonUnavailable        // The provider timed out or failed.
	ReasonUnsupportedContent = inputrefusal.ReasonUnsupportedContent // The content type is unsupported.
	ReasonQuotaExhausted     = inputrefusal.ReasonQuotaExhausted     // The provider's quota is exhausted.
	ReasonInvalidVector      = inputrefusal.ReasonInvalidVector      // The endpoint produced an invalid vector.
)

// APIError describes an endpoint failure. StatusCode is the HTTP status,
// RetryAfter is the requested delay as a time.Duration, Reason classifies the
// failure, and Message holds guidance from selected Kit responses. The provider
// body is discarded after classification. Error formats the status, reason, and
// any guidance; an invalid vector has its own message.
// InputRejected reports an input that can be skipped:
// one that is too long, refused by policy, or has an invalid vector. The last
// applies only when Fill identifies a different valid document in the response.
// CredentialsRejected reports refused credentials; Retryable reports a timeout,
// rate limit, or server failure unless credentials were rejected. Is matches
// embedmodel.ErrUnsupportedContent for ReasonUnsupportedContent.
type APIError = inputrefusal.APIError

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
func newAPIError(resp *http.Response, api embedconfig.API) *APIError {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1))
	complete := readErr == nil && len(body) <= maxErrorBody
	if len(body) > maxErrorBody {
		body = body[:maxErrorBody]
	}
	err := &APIError{
		StatusCode: resp.StatusCode,
		RetryAfter: retryAfter(resp.Header.Get("Retry-After")),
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

func retryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(header); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	when, err := http.ParseTime(header)
	if err != nil {
		return 0
	}
	if delay := time.Until(when); delay > 0 {
		return delay
	}
	return 0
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
