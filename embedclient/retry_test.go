package embedclient_test

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	jsonv2 "encoding/json/v2"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

func retryClient(t *testing.T, retry embedclient.Retry, handler http.HandlerFunc) *embedclient.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{BaseURL: srv.URL},
		Retry:      retry,
	})
	require.NoError(t, err)
	return client
}

func TestRetryRecoversFromTransientFailures(t *testing.T) {
	var calls atomic.Int32
	client := retryClient(t, embedclient.Retry{MaxAttempts: 6, InitialBackoff: time.Millisecond, MaxRetryAfter: time.Millisecond},
		func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) < 6 {
				w.Header().Set("Retry-After", "3600")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
		})
	vectors, err := client.Embed(t.Context(), oneText())
	require.NoError(t, err)
	require.Len(t, vectors, 1)
	assert.Equal(t, int32(6), calls.Load(), "a capped Retry-After still retries")
}

func TestRetryStopsOnAnInputRejection(t *testing.T) {
	var calls atomic.Int32
	client := retryClient(t, embedclient.Retry{MaxAttempts: 5, InitialBackoff: time.Millisecond},
		func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"input too long","code":"context_length_exceeded"}}`)
		})
	_, err := client.Embed(t.Context(), oneText())
	var apiErr *embedclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.True(t, apiErr.InputRejected())
	assert.Equal(t, int32(1), calls.Load(), "a rejected input is never retried")
}

func TestRetryGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	client := retryClient(t, embedclient.Retry{MaxAttempts: 3, InitialBackoff: time.Millisecond},
		func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		})
	_, err := client.Embed(t.Context(), oneText())
	var apiErr *embedclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.Equal(t, int32(3), calls.Load())
}

func TestRetryWaitEndsWithTheContext(t *testing.T) {
	client := retryClient(t, embedclient.Retry{MaxAttempts: 5, InitialBackoff: time.Hour},
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the hour-long backoff ends only when the context does
	defer cancel()
	_, err := client.Embed(ctx, oneText())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var apiErr *embedclient.APIError
	require.ErrorAs(t, err, &apiErr, "the last provider error is kept")
}

func TestZeroRetryDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	client := retryClient(t, embedclient.Retry{}, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err := client.Embed(t.Context(), oneText())
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Load())
}

func TestRetryRateLimitsOutlastMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	client := retryClient(t, embedclient.Retry{MaxAttempts: 2, InitialBackoff: time.Millisecond, RetryRateLimits: true},
		func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) < 6 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
		})
	_, err := client.Embed(t.Context(), oneText())
	require.NoError(t, err)
	assert.Equal(t, int32(6), calls.Load(), "429s do not spend MaxAttempts")
}

func TestRetryRateLimitsStopsOnASpentQuota(t *testing.T) {
	for _, test := range []struct{ name, body string }{
		{"openai", `{"error":{"type":"insufficient_quota"}}`},
		{"gemini", geminiDailyQuotaResponse},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			client := retryClient(t, embedclient.Retry{MaxAttempts: 3, InitialBackoff: time.Millisecond, RetryRateLimits: true},
				func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, test.body)
				})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := client.Embed(ctx, oneText())
			var apiErr *embedclient.APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, embedclient.ReasonQuotaExhausted, apiErr.Reason)
			assert.Equal(t, int32(3), calls.Load())
		})
	}
}

func TestRetryRateLimitsKeepsTheBudgetForOtherFailures(t *testing.T) {
	var calls atomic.Int32
	client := retryClient(t, embedclient.Retry{MaxAttempts: 3, InitialBackoff: time.Millisecond, RetryRateLimits: true},
		func(w http.ResponseWriter, _ *http.Request) {
			// 429, 503, 429, 503, 429, 503: three 503s spend the budget.
			if calls.Add(1)%2 == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
	_, err := client.Embed(t.Context(), oneText())
	var apiErr *embedclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
	assert.Equal(t, int32(6), calls.Load())
}

func TestRetryRateLimitsAloneRetriesOnlyRateLimits(t *testing.T) {
	var calls atomic.Int32
	client := retryClient(t, embedclient.Retry{InitialBackoff: time.Millisecond, RetryRateLimits: true},
		func(w http.ResponseWriter, _ *http.Request) {
			switch calls.Add(1) {
			case 1, 2:
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})
	_, err := client.Embed(t.Context(), oneText())
	require.Error(t, err)
	assert.Equal(t, int32(3), calls.Load(), "a 503 gets no retry without MaxAttempts")
}

func TestRetryRateLimitsRetriesEachSplitRequestAlone(t *testing.T) {
	var inputs atomic.Int32
	var rateLimited, unavailable atomic.Bool
	client := timeoutClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, jsonv2.UnmarshalRead(r.Body, &body)) {
			return
		}
		inputs.Add(int32(len(body.Input)))
		if len(body.Input) > 2 {
			time.Sleep(120 * time.Millisecond) //nolint:kennlint // sleeptest: the handler exceeds the client timeout
			return
		}
		if len(body.Input) == 2 && body.Input[0] == "item2" && rateLimited.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if len(body.Input) == 2 && body.Input[0] == "item0" && unavailable.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		data := make([]map[string]any, len(body.Input))
		for i := range body.Input {
			data[i] = map[string]any{"index": i, "embedding": []float32{1, 1}}
		}
		writeJSON(t, w, map[string]any{"data": data})
	}, embedclient.Retry{MaxAttempts: 2, InitialBackoff: time.Millisecond, RetryRateLimits: true})
	_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"item0", "item1", "item2", "item3"})
	require.NoError(t, err)
	assert.Equal(t, int32(4+2+2+2+2), inputs.Load(),
		"a 429 or 503 inside a split resends that half alone and the parent timeout spends no budget")
}

func TestKennembedBackpressure(t *testing.T) {
	for _, tc := range []struct {
		name, base, server, body string
		header                   string
		wait                     time.Duration
		retry                    embedclient.Retry
		cancel                   bool
		wantCalls                int
	}{
		{name: "local", base: "http://127.0.0.1:1234/v1", server: "kennembed", wantCalls: 2},
		{name: "overflow", base: "http://127.0.0.1:1234/v1", server: "kennembed", header: "9223372037", wait: time.Minute, wantCalls: 2},
		{name: "canceled", base: "http://[::1]:1234/v1", server: "kennembed", cancel: true, wantCalls: 1},
		{name: "explicit single attempt", base: "http://localhost:1234/v1", server: "kennembed", retry: embedclient.Retry{MaxAttempts: 1}, wantCalls: 1},
		{name: "other local service", base: "http://localhost:1234/v1", wantCalls: 1},
		{name: "remote", base: "https://example.org/v1", server: "kennembed", wantCalls: 1},
		{name: "quota", base: "http://localhost:1234/v1", server: "kennembed", body: `{"error":{"code":"insufficient_quota"}}`, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client, err := embedclient.New(embedclient.Options{
					Model: unitModel(), Deployment: embedconfig.Deployment{BaseURL: tc.base}, Retry: tc.retry,
					HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						defer r.Body.Close()
						calls++
						if calls == 1 {
							return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {cmp.Or(tc.header, "1")}, "Server": {tc.server}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
						}
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":[{"index":0,"embedding":[1,0]}]}`))}, nil
					})},
				})
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					time.AfterFunc(time.Second/2, cancel)
				}
				start := time.Now()
				_, err = client.Embed(ctx, oneText())
				assert.Equal(t, tc.wantCalls, calls)
				if tc.wantCalls == 2 {
					require.NoError(t, err)
					assert.Equal(t, cmp.Or(tc.wait, time.Second), time.Since(start))
					return
				}
				var api *embedclient.APIError
				require.ErrorAs(t, err, &api)
				assert.Equal(t, time.Second, api.RetryAfter)
				if tc.cancel {
					assert.ErrorIs(t, err, context.Canceled)
				}
			})
		})
	}
}

func TestInvalidVectorRetry(t *testing.T) {
	type response struct {
		status int
		body   string
	}
	ok := response{200, `{"data":[{"embedding":[1,0]}]}`}
	zero := response{200, `{"data":[{"embedding":[0,0]}]}`}
	invalid := response{500, "json: unsupported value: NaN"}
	for _, tc := range []struct {
		name         string
		input, probe response
		calls        int32
		status       int
	}{
		{"zero", zero, ok, 3, 200},
		{"NaN", invalid, ok, 3, 500},
		{"positive infinity", response{500, `{"error":"json: unsupported value: +Inf"}`}, ok, 3, 500},
		{"negative infinity", response{500, "json: unsupported value: -Inf"}, ok, 3, 500},
		{"broken model", invalid, zero, 2, 500},
		{"probe refused", invalid, response{413, ""}, 2, 500},
		{"rate limited", zero, response{429, ""}, 2, 429},
		{"plain 500", response{500, "internal error"}, ok, 1, 500},
		{"oversized 500", response{500, invalid.body + strings.Repeat(" ", 4096)}, ok, 1, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := retryClient(t, embedclient.Retry{}, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				reply := tc.input
				if readBody(t, r)["input"].([]any)[0] != "alpha" {
					reply = tc.probe
				}
				if reply.status == 429 {
					w.Header().Set("Retry-After", "7")
				}
				w.WriteHeader(reply.status)
				_, _ = io.WriteString(w, reply.body)
			})
			_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"alpha"})
			assert.Equal(t, tc.calls, calls.Load())
			var api *embedclient.APIError
			require.ErrorAs(t, err, &api)
			assert.Equal(t, tc.status, api.StatusCode)
			assert.Equal(t, tc.calls == 3, api.InputRejected())
			assert.Equal(t, tc.calls != 3, api.Retryable())
			if tc.calls == 3 {
				assert.Equal(t, embedclient.ReasonInputFailed, api.Reason)
				require.ErrorIs(t, err, embedclient.ErrInvalidVector)
			}
			if tc.status == 429 {
				assert.Equal(t, 7*time.Second, api.RetryAfter)
			}
		})
	}
}

func TestInvalidVectorProbeUsesDocumentAffixes(t *testing.T) {
	roles := embedconfig.Roles{DocumentPrefix: "doc: ", DocumentSuffix: " END"}
	client := newClient(t, unitModel(), roles, embedconfig.Batch{}, func(w http.ResponseWriter, r *http.Request) {
		text := readBody(t, r)["input"].([]any)[0].(string)
		if strings.HasPrefix(text, roles.DocumentPrefix) && strings.HasSuffix(text, roles.DocumentSuffix) {
			_, _ = io.WriteString(w, `{"data":[{"embedding":[0,0]}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"embedding":[1,0]}]}`)
	})
	_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"alpha"})
	require.ErrorIs(t, err, embedclient.ErrInvalidVector)
	if api, ok := errors.AsType[*embedclient.APIError](err); ok {
		assert.False(t, api.InputRejected())
	}
}

func TestInvalidVectorProbeRetryCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		client, err := embedclient.New(embedclient.Options{
			Model: unitModel(), Deployment: embedconfig.Deployment{BaseURL: "http://127.0.0.1:1"},
			Retry: embedclient.Retry{MaxAttempts: 2, InitialBackoff: time.Second},
			HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":[{"embedding":[0,0]}]}`))}, nil
				}
				time.AfterFunc(time.Millisecond, cancel)
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("json: unsupported value: NaN"))}, nil
			})},
		})
		require.NoError(t, err)
		_, err = client.EmbedTexts(ctx, embedconfig.RoleDocument, []string{"alpha"})
		assert.Equal(t, 2, calls)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, embedclient.ErrInvalidVector)
		var vectorErr *embedclient.VectorError
		require.ErrorAs(t, err, &vectorErr)
		assert.Equal(t, 0, vectorErr.Index)
		var api *embedclient.APIError
		assert.NotErrorAs(t, err, &api)
	})
}

func TestInvalidVectorRetryCancellation(t *testing.T) {
	for name, cancelOn := range map[string]int{"probe": 2, "resend": 3} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			client, err := embedclient.New(embedclient.Options{
				Model: unitModel(), Deployment: embedconfig.Deployment{BaseURL: "http://127.0.0.1:1"},
				HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					calls++
					if calls == cancelOn {
						cancel()
						return nil, r.Context().Err()
					}
					body := `{"data":[{"embedding":[0,0]}]}`
					if calls == 2 {
						body = `{"data":[{"embedding":[1,0]}]}`
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				})},
			})
			require.NoError(t, err)
			_, err = client.EmbedTexts(ctx, embedconfig.RoleDocument, []string{"alpha"})
			assert.Equal(t, cancelOn, calls)
			require.ErrorIs(t, err, context.Canceled)
			var api *embedclient.APIError
			assert.NotErrorAs(t, err, &api)
		})
	}
}

func TestInvalidVectorProbeScope(t *testing.T) {
	ctx := t.Context()
	texts := []string{"alpha"}
	const role = embedconfig.RoleDocument
	embedTexts := func(c *embedclient.Client) ([][]float32, error) {
		return c.EmbedTexts(ctx, role, texts)
	}
	for _, tc := range []struct {
		name  string
		roles embedconfig.Roles
		call  func(*embedclient.Client) ([][]float32, error)
		calls int32
	}{
		{"Embed", embedconfig.Roles{}, func(c *embedclient.Client) ([][]float32, error) {
			return c.Embed(ctx, oneText())
		}, 1},
		{"EncodeFunc", embedconfig.Roles{}, func(c *embedclient.Client) ([][]float32, error) {
			return c.EncodeFunc(role)(ctx, texts)
		}, 1},
		{"image", embedconfig.Roles{}, func(c *embedclient.Client) ([][]float32, error) {
			return c.EmbedInputs(ctx, []embedclient.Input{{Role: role, MediaType: "image/png", Data: []byte{1}}})
		}, 1},
		{"document formatter", embedconfig.Roles{DocumentFormatter: "titled"}, embedTexts, 1},
		{"query formatter", embedconfig.Roles{QueryFormatter: "titled"}, embedTexts, 1},
		{"EmbedTexts", embedconfig.Roles{}, embedTexts, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				input := readBody(t, r)["inputs"].([]any)[0].(map[string]any)
				if input["text"] == "The quick brown fox jumps over the lazy dog." {
					_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
					return
				}
				_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[0,0]}]}`)
			}))
			t.Cleanup(server.Close)
			client, err := embedclient.New(embedclient.Options{Model: unitModel(), Roles: tc.roles, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL}})
			require.NoError(t, err)
			_, err = tc.call(client)
			require.ErrorIs(t, err, embedclient.ErrInvalidVector)
			assert.Equal(t, tc.calls, calls.Load())
			api, ok := errors.AsType[*embedclient.APIError](err)
			assert.Equal(t, tc.calls == 3, ok && api.InputRejected())
		})
	}
}

func TestInvalidVectorRetryAfterSplit(t *testing.T) {
	var calls atomic.Int32
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{Items: 2}, func(w http.ResponseWriter, r *http.Request) {
		input := readBody(t, r)["input"].([]any)
		switch calls.Add(1) {
		case 1:
			assert.Equal(t, []any{"a", "b"}, input)
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		case 2:
			assert.Equal(t, []any{"a"}, input)
			_, _ = io.WriteString(w, `{"data":[{"embedding":[1,0]}]}`)
		case 3:
			assert.Equal(t, []any{"b"}, input)
			_, _ = io.WriteString(w, `{"data":[{"embedding":[0,0]}]}`)
		case 4:
			assert.Len(t, input, 1)
			assert.NotContains(t, input, "a")
			assert.NotContains(t, input, "b")
			_, _ = io.WriteString(w, `{"data":[{"embedding":[1,0]}]}`)
		case 5:
			assert.Equal(t, []any{"b"}, input)
			_, _ = io.WriteString(w, `{"data":[{"embedding":[0,1]}]}`)
		}
	})
	got, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
	require.NoError(t, err)
	assert.Equal(t, int32(5), calls.Load())
	assert.Equal(t, [][]float32{{1, 0}, {0, 1}}, got)
}

func TestInvalidVectorRetryBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client, err := embedclient.New(embedclient.Options{
			Model: unitModel(), Deployment: embedconfig.Deployment{BaseURL: "http://127.0.0.1:1"},
			HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				calls++
				body := `{"data":[{"embedding":[1,0]}]}`
				switch calls {
				case 1:
					body = `{"data":[{"embedding":[0,0]}]}`
				case 2, 4:
					return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"1"}, "Server": {"kennembed"}}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})},
		})
		require.NoError(t, err)
		start := time.Now()
		_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"alpha"})
		require.NoError(t, err)
		assert.Equal(t, 5, calls)
		assert.Equal(t, 2*time.Second, time.Since(start))
	})
}

func TestInvalidVectorRetrySplitsRefusedResend(t *testing.T) {
	var calls atomic.Int32
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{Items: 2}, func(w http.ResponseWriter, r *http.Request) {
		input := readBody(t, r)["input"].([]any)
		switch calls.Add(1) {
		case 1:
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[0,0]}]}`)
		case 3:
			assert.Equal(t, []any{"a", "b"}, input)
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		default:
			assert.Len(t, input, 1)
			_, _ = io.WriteString(w, `{"data":[{"embedding":[1,0]}]}`)
		}
	})
	got, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
	require.NoError(t, err)
	assert.Len(t, got, 2)
	assert.Equal(t, int32(5), calls.Load())
}

func TestInvalidVectorRetryRecovery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		primary500 bool
		cpuStatus  int
	}{
		{"CPU recovers NaN", true, 200},
		{"CPU returns NaN twice", true, 500},
		{"CPU returns zero twice", false, 200},
		{"CPU unavailable on resend", false, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cpuCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/embeddings":
					if readBody(t, r)["input"].([]any)[0] != "alpha" {
						_, _ = io.WriteString(w, `{"data":[{"embedding":[1,0]}]}`)
					} else if tc.primary500 {
						http.Error(w, "json: unsupported value: NaN", http.StatusInternalServerError)
					} else {
						_, _ = io.WriteString(w, `{"data":[{"embedding":[0,0]}]}`)
					}
				case "/api/ps":
					_, _ = io.WriteString(w, `{"models":[]}`)
				case "/api/embed":
					if readBody(t, r)["options"] != nil {
						if cpuCalls.Add(1) == 2 && tc.cpuStatus == 503 {
							http.Error(w, "CPU failed", http.StatusServiceUnavailable)
							return
						}
						if tc.cpuStatus == 500 {
							http.Error(w, "json: unsupported value: NaN", http.StatusInternalServerError)
							return
						}
						if tc.primary500 {
							_, _ = io.WriteString(w, `{"embeddings":[[0,1]]}`)
							return
						}
					}
					_, _ = io.WriteString(w, `{"embeddings":[[0,0]]}`)
				}
			}))
			t.Cleanup(srv.Close)
			client, err := embedclient.New(embedclient.Options{
				Model: unitModel(), Deployment: embedconfig.Deployment{BaseURL: srv.URL + "/v1"},
				OllamaMetalRecovery: true,
			})
			require.NoError(t, err)
			got, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"alpha"})
			if tc.primary500 && tc.cpuStatus == 200 {
				require.NoError(t, err)
				assert.Equal(t, [][]float32{{0, 1}}, got)
				return
			}
			var api *embedclient.APIError
			require.ErrorAs(t, err, &api)
			assert.Equal(t, tc.cpuStatus, api.StatusCode)
			assert.Equal(t, tc.cpuStatus != 503, api.InputRejected())
			assert.Equal(t, int32(2), cpuCalls.Load())
		})
	}
}
