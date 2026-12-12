package embedserver

import (
	"context"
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
	CacheScope string
	MaxInputs  int
	MaxBytes   int64
	// Requests charges both /lookup and /embed on a cached gateway, so a cold fill costs two requests per batch and a warm fill costs one.
	Requests RequestLimiter
}

// VectorKey identifies text by principal scope, vector identity, role, and
// SHA-256 of the exact text sent to the gateway, including affixes.
type VectorKey struct {
	Scope, Space string
	Role         embedconfig.Role
	SHA256       [32]byte
}

// VectorCache stores validated vectors. Lookup returns one entry per key, with nil for a miss.
// A vector with the wrong dimension, non-finite values, or all zero values fails the entire lookup with 500 internal_error.
// Implementations must be safe for concurrent use. Store reports failures through
// the application's own logging; while Store keeps failing, later lookups miss and the provider is called again until a write succeeds.
// Store runs inline with the request context, so it can delay the response and be canceled on disconnect or deadline.
// The cache fills after a completed embed, so simultaneous cold requests for the same key can each call the provider once.
type VectorCache interface {
	Lookup(context.Context, []VectorKey) ([][]float32, error)
	Store(context.Context, []VectorKey, [][]float32)
}

// ProxyOptions configures authentication and the model and role policy.
type ProxyOptions struct {
	Cache          VectorCache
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
// The request limit charges admitted /embed and /lookup requests.
// Applications serving /lookup should set MaxInputs to limit the number of vectors returned per request.
// Every Authorize error produces 401 unauthorized with a fixed message and no WWW-Authenticate header.
// An Authorize hook that reads the body must cap it and restore r.Body for the gateway.
// Negative MaxInputs or MaxBytes, or a blank CacheScope when Cache is set, produces 500 internal_error.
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
	var space string
	if opts.Cache != nil {
		var err error
		space, err = opts.Descriptor.VectorIdentity()
		if err != nil {
			return nil, err
		}
	}
	model := strings.TrimSpace(opts.Descriptor.Model.Name)
	dimensions := opts.Descriptor.Model.Dimensions
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !checkKitRoute(w, r, opts.Cache != nil) {
			return
		}
		principal, err := opts.Authorize(r)
		if err != nil {
			writeError(w, 401, "unauthorized", "unauthorized")
			return
		}
		if opts.Cache != nil && strings.TrimSpace(principal.CacheScope) == "" {
			writeError(w, 500, "internal_error", "missing cache scope")
			return
		}
		if principal.MaxInputs < 0 || principal.MaxBytes < 0 {
			writeError(w, 500, "internal_error", "invalid principal limits")
			return
		}
		maxBody := int64(maxRequestBody)
		if principal.MaxBytes > 0 && principal.MaxBytes < maxBody {
			maxBody = principal.MaxBytes
		}
		admit := func(name string, dims int, vectorSpace string, inputs []embedclient.Input, validate func() *admissionFailure) (int, *admissionFailure) {
			if name != model {
				return 0, &admissionFailure{404, "model_not_found", "model not found"}
			}
			if dims != 0 && dims != dimensions {
				return 0, &admissionFailure{400, "invalid_request", "invalid dimensions"}
			}
			if vectorSpace != "" && vectorSpace != space {
				return 0, &admissionFailure{400, "invalid_request", "invalid vector space"}
			}
			if failure := validate(); failure != nil {
				return 0, failure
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
		}
		if strings.HasSuffix(r.URL.Path, "/lookup") {
			serveLookup(w, r, maxBody, principal.CacheScope, space, opts.Cache, admit)
			return
		}
		var store func([]embedclient.Input, [][]float32)
		if opts.Cache != nil {
			store = func(inputs []embedclient.Input, vectors [][]float32) {
				var keys []VectorKey
				var values [][]float32
				for i, in := range inputs {
					if in.MediaType == "" {
						keys = append(keys, VectorKey{principal.CacheScope, space, in.Role, embedclient.HashText(in.Text)})
						values = append(values, vectors[i])
					}
				}
				if len(keys) > 0 {
					opts.Cache.Store(r.Context(), keys, values)
				}
			}
		}
		serveKit(w, r, func(string) embedclient.Backend { return backend }, maxBody, func(name string, dims int, inputs []embedclient.Input) (int, *admissionFailure) {
			return admit(name, dims, "", inputs, func() *admissionFailure { return validateInputs(inputs) })
		}, store)
	}), nil
}
