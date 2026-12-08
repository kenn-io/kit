package embedserver

import (
	"errors"
	"net/http"
	"strings"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
)

// RequestLimiter decides whether a principal may make another request.
// The application retains the same limiter across requests for that principal.
type RequestLimiter interface{ Allow() bool }

// Principal carries the application's per-request limits.
// Zero caps and a nil Requests impose no limit beyond the body ceiling.
type Principal struct {
	MaxInputs int
	MaxBytes  int64
	Requests  RequestLimiter
}

// ProxyOptions configures authentication and the model and role policy.
type ProxyOptions struct {
	Descriptor     embedmodel.Descriptor
	Authorize      func(*http.Request) (Principal, error)
	AllowDocuments bool
}

// Proxy serves the embedding contract on the application's listener. The
// backend must match Descriptor. Build both from the same configuration; kit
// does not check that they match. The application owns authentication and TLS.
// Route and method errors precede authorization. Thereafter checks run in order:
// authorization, principal limits, body size and request shape, model,
// dimensions, input validity, allowed roles, input count, and request limit.
// The request limit charges only requests admitted to the backend.
// Every Authorize error produces 401 unauthorized with a fixed message and no WWW-Authenticate header.
// An Authorize hook that reads the body must cap it and restore r.Body for the gateway.
// Negative MaxInputs or MaxBytes in a returned Principal produces 500 internal_error.
func Proxy(backend embedclient.Backend, opts ProxyOptions) (http.Handler, error) {
	if backend == nil {
		return nil, errors.New("embed proxy: nil backend")
	}
	if opts.Authorize == nil {
		return nil, errors.New("embed proxy: nil authorize hook")
	}
	if err := opts.Descriptor.Validate(); err != nil {
		return nil, err
	}
	model := strings.TrimSpace(opts.Descriptor.Model.Name)
	dimensions := opts.Descriptor.Model.Dimensions
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !checkKitRoute(w, r) {
			return
		}
		principal, err := opts.Authorize(r)
		if err != nil {
			writeError(w, 401, "unauthorized", "unauthorized")
			return
		}
		if principal.MaxInputs < 0 || principal.MaxBytes < 0 {
			writeError(w, 500, "internal_error", "invalid principal limits")
			return
		}
		maxBody := int64(64 << 20)
		if principal.MaxBytes > 0 && principal.MaxBytes < maxBody {
			maxBody = principal.MaxBytes
		}
		serveKit(w, r, backend, maxBody, func(name string, dims int, inputs []embedclient.Input) (int, *admissionFailure) {
			if name != model {
				return 0, &admissionFailure{404, "model_not_found", "model not found"}
			}
			if dims != 0 && dims != dimensions {
				return 0, &admissionFailure{400, "invalid_request", "invalid dimensions"}
			}
			for _, input := range inputs {
				if input.Validate() != nil {
					return 0, &admissionFailure{400, "invalid_request", "invalid input"}
				}
			}
			for _, input := range inputs {
				if input.Role == embedconfig.RoleDocument && !opts.AllowDocuments {
					return 0, &admissionFailure{403, "forbidden", "role not allowed"}
				}
			}
			if principal.MaxInputs > 0 && len(inputs) > principal.MaxInputs {
				return 0, &admissionFailure{413, "input_too_long", "too many inputs"}
			}
			if principal.Requests != nil && !principal.Requests.Allow() {
				return 0, &admissionFailure{429, "rate_limited", "request rate exceeded"}
			}
			return dimensions, nil
		})
	}), nil
}
