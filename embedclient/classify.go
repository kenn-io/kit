package embedclient

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// classifyFailure derives the Reason for a non-2xx response. The status
// decides most classes. For 400, 413, and 422 the provider's error code or
// message tells an input the endpoint refuses from a request it never
// accepts, and a 403 naming a missing model is a configuration problem.
func classifyFailure(status int, body []byte) Reason {
	code, message := errorDetail(body)
	message = strings.ToLower(message)
	switch {
	case status == http.StatusBadGateway && code == "upstream_credentials":
		return ReasonCredentials
	case status == http.StatusFailedDependency && code == "model_unavailable":
		return ReasonInvalidRequest
	case status == http.StatusUnsupportedMediaType && code == "unsupported_content":
		return ReasonUnsupportedContent
	case status == http.StatusForbidden && code == "model_not_found":
		return ReasonInvalidRequest
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ReasonCredentials
	case status == http.StatusTooManyRequests && (slices.Contains(spentQuotaCodes, code) || spentDailyQuota(body)):
		return ReasonQuotaExhausted
	case status == http.StatusTooManyRequests:
		return ReasonRateLimited
	case status == http.StatusInternalServerError && strings.Contains(message, "too large to process") && strings.Contains(message, "physical batch size"):
		// llama-server refuses one input longer than its -ub setting this way.
		return ReasonInputTooLong
	case status == http.StatusRequestTimeout || status >= 500:
		return ReasonUnavailable
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
		return ReasonInvalidRequest
	case status == http.StatusBadRequest ||
		status == http.StatusRequestEntityTooLarge ||
		status == http.StatusUnprocessableEntity:
	default:
		return ReasonUnknown
	}
	if reason, ok := errorCodeReasons[code]; ok {
		return reason
	}
	if reason := messageReason(message); reason != ReasonUnknown {
		return reason
	}
	if status == http.StatusRequestEntityTooLarge {
		return ReasonInputTooLong
	}
	return ReasonUnknown
}

func spentDailyQuota(body []byte) bool {
	type quotaEnvelope struct {
		Error struct {
			Details []struct {
				Violations []struct {
					QuotaID string `json:"quotaId"`
				} `json:"violations"`
			} `json:"details"`
		} `json:"error"`
	}
	var envelopes []quotaEnvelope
	if jsonv2.Unmarshal(body, &envelopes) != nil {
		var envelope quotaEnvelope
		if jsonv2.Unmarshal(body, &envelope) != nil {
			return false
		}
		envelopes = append(envelopes, envelope)
	}
	for _, envelope := range envelopes {
		for _, detail := range envelope.Error.Details {
			for _, violation := range detail.Violations {
				if strings.Contains(violation.QuotaID, "PerDay") {
					return true
				}
			}
		}
	}
	return false
}

var spentQuotaCodes = []string{
	"insufficient_quota",
	"credit_balance_exhausted",
	"organization_usage_limit_exceeded",
	"organization_spend_limit_exceeded",
	"project_spend_limit_exceeded",
}

// errorCodeReasons maps the string error codes providers send to a Reason.
// Many servers send no code, a null code, or a numeric one, so the message
// is the usual signal.
var errorCodeReasons = map[string]Reason{
	"input_too_long":           ReasonInputTooLong,
	"invalid_request":          ReasonInvalidRequest,
	"context_length_exceeded":  ReasonInputTooLong,
	"content_policy_violation": ReasonContentPolicy,
	"content_filter":           ReasonContentPolicy,
	"model_not_found":          ReasonInvalidRequest,
}

// messageReason classifies a lowercased error message by its wording. A bare
// keyword is not enough: "invalid token" is a credential failure and
// "unsupported content type" is a media-type failure, so a size word must
// pair with an input word, and "content" must pair with "policy". A message
// about the model or the requested dimensions is a request the endpoint
// never accepts. A limit on the whole batch or request is not about one
// input, so it stays unknown.
func messageReason(message string) Reason {
	switch {
	case message == "":
		return ReasonUnknown
	case strings.Contains(message, "dimension") || modelMissing(message):
		return ReasonInvalidRequest
	case strings.Contains(message, "content") && strings.Contains(message, "policy"):
		return ReasonContentPolicy
	case containsAny(message, "batch", "per request", "number of inputs", "too many inputs"):
		return ReasonUnknown
	case sizeLimit(message) &&
		containsAny(message, "token", "context", "input", "text", "character"):
		return ReasonInputTooLong
	}
	return ReasonUnknown
}

// requestLimit recognizes complete, known upper-limit messages. A range or
// unfamiliar wording must retain the original refusal.
var requestLimitPatterns = regexp.MustCompile(`^(?:maximum number of inputs(?: per request)? is [0-9]+|maximum inputs per request is [0-9]+|too many inputs\. the max number of inputs is [0-9]+|batch size [0-9]+ > maximum allowed batch size [0-9]+|batch size limit is [0-9]+|batch size exceeds maximum (?:[0-9]+ tokens|context)|batch size must be <= [0-9]+|at most [0-9]+ inputs? per request|(?:<400> internalerror\.algo\.invalidparameter: )?(?:value error, )?batch size is invalid, it should not be larger than [0-9]+(?:\.: input\.contents)?|batch size must not be greater than [0-9]+|batch size is greater than the maximum allowed batch size [0-9]+|(?:requested [0-9]+ tokens, )?max (?:[0-9]+ tokens|allowed tokens) per (?:request|batch|submitted batch)|too many tokens overall, split into more batches|request to model '[^']+' failed\. the max allowed tokens per submitted batch is [0-9]+\. your batch has [0-9]+ tokens after truncation\. please lower the number of tokens in the batch)\.?$`)

func requestLimit(message string) bool {
	return requestLimitPatterns.MatchString(strings.TrimSpace(message))
}

func sizeLimit(message string) bool {
	return containsAny(message, "maximum", "exceed", "too long", "too many", "too large", "length", "overflow", "less than")
}

func modelMissing(message string) bool {
	return strings.Contains(message, "model") &&
		containsAny(message, "not found", "does not exist", "no such", "unknown")
}

func containsAny(s string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// errorDetail extracts an error code and message from the error shapes
// OpenAI-compatible servers send: {"error":{"code","message"}} (OpenAI,
// LiteLLM, vLLM), {"error":"message"} (Ollama's native route), and a flat
// {"code","message"} (TEI, older vLLM), and a string "detail" (Voyage).
// A body that is not JSON, such as a framework's plain-text rejection, is
// used whole as the message.
func errorDetail(body []byte) (code, message string) {
	var envelope struct {
		Error   jsontext.Value `json:"error"`
		Code    any            `json:"code"`
		Message string         `json:"message"`
		Detail  any            `json:"detail"`
	}
	if err := jsonv2.Unmarshal(body, &envelope); err != nil {
		return "", string(body)
	}
	code, message = stringCode(envelope.Code), envelope.Message
	if message == "" {
		message = stringCode(envelope.Detail)
	}
	var nested struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
		Type    any    `json:"type"`
	}
	var text string
	switch {
	case jsonv2.Unmarshal(envelope.Error, &nested) == nil:
		if c := stringCode(nested.Code); c != "" {
			code = c
		}
		if strings.EqualFold(stringCode(nested.Type), "insufficient_quota") {
			code = "insufficient_quota"
		}
		if nested.Message != "" {
			message = nested.Message
		}
	case jsonv2.Unmarshal(envelope.Error, &text) == nil && text != "":
		message = text
	}
	return strings.ToLower(code), message
}

// stringCode returns a string error code. Some servers send a numeric code,
// which carries no class beyond the status.
func stringCode(code any) string {
	s, _ := code.(string)
	return s
}
