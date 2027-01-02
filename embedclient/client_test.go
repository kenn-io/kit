package embedclient_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	jsonv2 "encoding/json/v2"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/vector"
)

func TestEmbedReordersIndexedResponses(t *testing.T) {
	var got map[string]any
	client := newClient(t, embedconfig.Model{
		Name: "m", Dimensions: 2,
		Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationL2,
		RequestDimensions: true, EncodingFormat: "float",
	}, embedconfig.Roles{InputType: embedconfig.InputTypeRetrieval}, embedconfig.Batch{}, func(w http.ResponseWriter, r *http.Request) {
		got = readBody(t, r)
		writeJSON(t, w, map[string]any{
			"usage": map[string]any{"total_tokens": 3},
			"data": []map[string]any{
				{"index": 1, "embedding": []float64{0, 1}},
				{"index": 0, "embedding": []float64{1, 0}},
			},
		})
	})
	vectors, err := client.Embed(t.Context(), []embedmodel.Content{
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "alpha"},
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "beta"},
	})
	require.NoError(t, err)
	require.Len(t, vectors, 2)
	assert.InDeltaSlice(t, []float32{1, 0}, vectors[0], 1e-6)
	assert.InDeltaSlice(t, []float32{0, 1}, vectors[1], 1e-6)
	assert.Equal(t, "document", got["input_type"])
	dims, ok := got["dimensions"].(float64)
	require.True(t, ok)
	assert.InDelta(t, 2.0, dims, 0)
	assert.Equal(t, "float", got["encoding_format"])
}

func TestEmbedOmitsDimensionsUnlessRequested(t *testing.T) {
	var body map[string]any
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{}, func(w http.ResponseWriter, r *http.Request) {
		body = readBody(t, r)
		writeJSON(t, w, map[string]any{
			"data": []map[string]any{{"index": 0, "embedding": []float64{1, 0}}},
		})
	})
	_, err := client.Embed(t.Context(), oneText())
	require.NoError(t, err)
	assert.NotContains(t, body, "dimensions",
		"a provider without dimension selection must not receive the field")
	assert.NotContains(t, body, "encoding_format")
	assert.NotContains(t, body, "input_type")
}

func TestEmbedKeepsPositionalOrderWhenIndexIsAbsent(t *testing.T) {
	client := newClient(t, unitModel(), embedconfig.Roles{DocumentPrefix: "doc: "}, embedconfig.Batch{}, func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		_, indexed := body["input_type"]
		assert.False(t, indexed)
		inputs := body["input"].([]any)
		assert.Equal(t, "doc: alpha", inputs[0])
		writeJSON(t, w, map[string]any{
			"data": []map[string]any{{"embedding": []float64{1, 0}}},
		})
	})
	vectors, err := client.Embed(t.Context(), []embedmodel.Content{{
		Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "alpha",
	}})
	require.NoError(t, err)
	assert.InDeltaSlice(t, []float32{1, 0}, vectors[0], 1e-6)
}

func TestKitRejectsUnindexedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"data": []map[string]any{{"embedding": []float64{0, 1}}, {"embedding": []float64{1, 0}}}})
	}))
	t.Cleanup(server.Close)
	client, err := embedclient.New(embedclient.Options{Model: unitModel(), Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL}})
	require.NoError(t, err)
	_, err = client.Encode(t.Context(), 2, []embedclient.Input{{Role: embedconfig.RoleQuery, Text: "first"}, {Role: embedconfig.RoleQuery, Text: "second"}})
	require.Error(t, err)
}

func TestEmbedRejectsBadResponses(t *testing.T) {
	tests := []struct {
		name string
		body map[string]any
	}{
		{name: "duplicate index", body: map[string]any{"data": []map[string]any{
			{"index": 0, "embedding": []float64{1, 0}},
			{"index": 0, "embedding": []float64{0, 1}},
		}}},
		{name: "mixed index", body: map[string]any{"data": []map[string]any{
			{"index": 0, "embedding": []float64{1, 0}},
			{"embedding": []float64{0, 1}},
		}}},
		{name: "short response", body: map[string]any{"data": []map[string]any{
			{"index": 0, "embedding": []float64{1, 0}},
		}}},
		{name: "wrong dimensions", body: map[string]any{"data": []map[string]any{
			{"index": 0, "embedding": []float64{1, 0, 0}},
			{"index": 1, "embedding": []float64{0, 1}},
		}}},
		{name: "null component", body: map[string]any{"data": []map[string]any{
			{"index": 0, "embedding": []any{1.0, nil}},
			{"index": 1, "embedding": []float64{0, 1}},
		}}},
		{name: "non finite", body: map[string]any{"data": []map[string]any{
			{"index": 0, "embedding": []float64{1e308, 0}},
			{"index": 1, "embedding": []float64{0, 1}},
		}}},
		{name: "zero norm", body: map[string]any{"data": []map[string]any{
			{"index": 0, "embedding": []float64{0, 0}},
			{"index": 1, "embedding": []float64{0, 1}},
		}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{}, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, test.body)
			})
			_, err := client.Embed(t.Context(), twoTexts())
			require.Error(t, err)
		})
	}
}

func TestEmbedFailedResponseDoesNotEchoTheBody(t *testing.T) {
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"secret prompt alpha"}`)
	})
	_, err := client.Embed(t.Context(), oneText())
	var api *embedclient.APIError
	require.ErrorAs(t, err, &api)
	assert.Equal(t, http.StatusTooManyRequests, api.StatusCode)
	assert.Equal(t, 3*time.Second, api.RetryAfter)
	assert.True(t, api.Retryable())
	assert.False(t, api.InputRejected())
	assert.NotContains(t, err.Error(), "secret")
	assert.NotContains(t, err.Error(), "alpha")

	denied := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{}, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "secret prompt alpha", http.StatusBadRequest)
	})
	_, err = denied.Embed(t.Context(), oneText())
	require.ErrorAs(t, err, &api)
	assert.False(t, api.Retryable())
	assert.False(t, api.InputRejected(), "a 400 that names no input problem is not an input rejection")
	assert.Equal(t, embedclient.ReasonUnknown, api.Reason)
	assert.False(t, api.CredentialsRejected())
	assert.NotContains(t, err.Error(), "secret")

	unauthorized := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{}, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "secret prompt alpha", http.StatusUnauthorized)
	})
	_, err = unauthorized.Embed(t.Context(), oneText())
	require.ErrorAs(t, err, &api)
	assert.False(t, api.Retryable())
	assert.False(t, api.InputRejected())
	assert.True(t, api.CredentialsRejected())
	assert.NotContains(t, err.Error(), "secret")
}

func TestEmbedBatchesByRoleAndRequestSize(t *testing.T) {
	var sizes []int
	client := newClient(t, unitModel(), embedconfig.Roles{
		DocumentPrefix: "doc: ",
		QueryPrefix:    "query: ",
	}, embedconfig.Batch{Items: 2}, func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		inputs := body["input"].([]any)
		sizes = append(sizes, len(inputs))
		data := make([]map[string]any, len(inputs))
		for i := range inputs {
			embedding := []float64{1, 0}
			if i == 1 {
				embedding = []float64{0, 1}
			}
			data[len(inputs)-1-i] = map[string]any{"index": i, "embedding": embedding}
		}
		writeJSON(t, w, map[string]any{"data": data})
	})
	vectors, err := client.Embed(t.Context(), []embedmodel.Content{
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "one"},
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "two"},
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "three"},
		{Role: embedconfig.RoleQuery, Kind: embedmodel.KindText, Text: "four"},
	})
	require.NoError(t, err)
	assert.Equal(t, []int{2, 1, 1}, sizes)
	require.Len(t, vectors, 4)
	assert.InDeltaSlice(t, []float32{1, 0}, vectors[0], 1e-6)
	assert.InDeltaSlice(t, []float32{0, 1}, vectors[1], 1e-6)
	assert.InDeltaSlice(t, []float32{1, 0}, vectors[2], 1e-6)
	assert.InDeltaSlice(t, []float32{1, 0}, vectors[3], 1e-6)
}

func TestEmbedKeepsUnnormalizedVectors(t *testing.T) {
	model := unitModel()
	model.Normalization = embedconfig.NormalizationNone
	client := newClient(t, model, embedconfig.Roles{}, embedconfig.Batch{}, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{
			"data": []map[string]any{{"index": 0, "embedding": []float64{3, 4}}},
		})
	})
	vectors, err := client.Embed(t.Context(), oneText())
	require.NoError(t, err)
	assert.InDeltaSlice(t, []float32{3, 4}, vectors[0], 1e-5)
}

func TestEmbedUsesCallerClientWithoutMutatingIt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer resolved-key", r.Header.Get("Authorization"))
		writeJSON(t, w, map[string]any{
			"data": []map[string]any{{"index": 0, "embedding": []float64{1, 0}}},
		})
	}))
	t.Cleanup(srv.Close)
	tr := srv.Client().Transport.(*http.Transport)
	tr.HTTP2 = &http.HTTP2Config{PingTimeout: time.Minute}
	for _, transport := range []http.RoundTripper{nil, tr} {
		owned := &http.Client{Timeout: 5 * time.Second, Transport: transport}
		client, err := embedclient.New(embedclient.Options{
			Model:      unitModel(),
			Deployment: embedconfig.Deployment{BaseURL: srv.URL},
			APIKey:     "resolved-key",
			HTTP:       owned,
		})
		require.NoError(t, err)
		_, err = client.Embed(t.Context(), oneText())
		require.NoError(t, err)
		assert.Equal(t, transport, owned.Transport)
		assert.Equal(t, 5*time.Second, owned.Timeout)
	}
	assert.Zero(t, tr.HTTP2.SendPingTimeout)
}

func TestEmbedRefusesCrossOriginRedirect(t *testing.T) {
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{}, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.test/embeddings", http.StatusFound)
	})
	_, err := client.Embed(t.Context(), oneText())
	require.ErrorIs(t, err, embedclient.ErrOrigin)
}

func TestEmbedStripsTransportDetails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	owned := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial secret-host.example failed")
	})}
	client, err := embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{BaseURL: srv.URL},
		APIKey:     "resolved-key",
		HTTP:       owned,
	})
	require.NoError(t, err)
	_, err = client.Embed(t.Context(), oneText())
	require.EqualError(t, err, "embed request failed")
	var transport *embedclient.TransportError
	require.ErrorAs(t, err, &transport)
	require.ErrorContains(t, transport.Err, "secret-host.example", "the cause stays reachable for retry decisions")

	owned.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, context.Canceled
	})
	client, err = embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{BaseURL: srv.URL},
		HTTP:       owned,
	})
	require.NoError(t, err)
	_, err = client.Embed(t.Context(), oneText())
	require.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), srv.URL)
}

func TestEmbedRejectsBlankAndNonTextBeforeTheRequest(t *testing.T) {
	called := false
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{}, func(http.ResponseWriter, *http.Request) {
		called = true
	})
	_, err := client.Embed(t.Context(), []embedmodel.Content{{
		Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: " \u200b",
	}})
	require.ErrorIs(t, err, vector.ErrEmptyEmbeddingInput)
	_, err = client.Embed(t.Context(), []embedmodel.Content{{
		Role: embedconfig.RoleDocument,
		Kind: embedmodel.KindImage,
		Parts: []embedmodel.Part{{
			Kind: embedmodel.KindImage, MediaType: "image/png",
		}},
	}})
	require.ErrorIs(t, err, embedmodel.ErrUnsupportedContent)
	assert.False(t, called)
}

func TestEncodeFuncSendsPreparedTextUnchanged(t *testing.T) {
	var got []any
	client := newClient(t, unitModel(), embedconfig.Roles{DocumentPrefix: "doc: ", DocumentSuffix: " END"}, embedconfig.Batch{Items: 4}, func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		got = body["input"].([]any)
		writeJSON(t, w, map[string]any{"data": []map[string]any{
			{"embedding": []float64{1, 0}},
		}})
	})
	_, err := client.EncodeFunc(embedconfig.RoleDocument)(t.Context(), []string{"doc: ab END"})
	require.NoError(t, err)
	require.Equal(t, []any{"doc: ab END"}, got)
}

func TestEncodeFuncPreservesOrder(t *testing.T) {
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{Items: 8}, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"data": []map[string]any{
			{"index": 1, "embedding": []float64{0, 1}},
			{"index": 0, "embedding": []float64{1, 0}},
		}})
	})
	vectors, err := client.EncodeFunc(embedconfig.RoleQuery)(t.Context(), []string{"alpha", "beta"})
	require.NoError(t, err)
	assert.InDeltaSlice(t, []float32{1, 0}, vectors[0], 1e-6)
	assert.InDeltaSlice(t, []float32{0, 1}, vectors[1], 1e-6)
}

func TestEmbedKeepsADeadlineThatHitsWhileReadingTheBody(t *testing.T) {
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{}, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[`)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // stall mid-body until the client gives up
	})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the server stalls mid-body until the client gives up
	defer cancel()
	_, err := client.Embed(ctx, oneText())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var transport *embedclient.TransportError
	require.ErrorAs(t, err, &transport)
}

func TestEmbedSplitsOversizedResponses(t *testing.T) {
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		input, ok := readBody(t, r)["input"].([]any)
		assert.True(t, ok)
		sizes = append(sizes, len(input))
		items := make([]string, len(input))
		for i := range items {
			items[i] = fmt.Sprintf(`{"index":%d,"embedding":[1,0]}`, i)
		}
		w.Header().Set(embedclient.BatchItemsHeader, "4")
		_, _ = fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(items, ","))
	}))
	t.Cleanup(srv.Close)
	client, err := embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{BaseURL: srv.URL},
		Batch:      embedconfig.Batch{Items: 4},
		Transport:  embedconfig.Transport{MaxResponseBytes: 100},
	})
	require.NoError(t, err)

	vectors, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b", "c", "d", "e", "f", "g", "h"})

	require.NoError(t, err)
	require.Len(t, vectors, 8)
	require.Equal(t, []int{4, 2, 2, 2, 2}, sizes, "a server hint must not raise the size again")
}

func TestEmbedRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
	}))
	t.Cleanup(srv.Close)
	limited, err := embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{BaseURL: srv.URL},
		Transport:  embedconfig.Transport{MaxResponseBytes: 8},
	})
	require.NoError(t, err)
	_, err = limited.Embed(t.Context(), oneText())
	require.ErrorIs(t, err, embedclient.ErrResponseTooLarge)
}

func TestEmbedReportsABadVectorAtTheCallerIndex(t *testing.T) {
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{Items: 2}, func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		if body["input"].([]any)[0] == "gamma" {
			_, _ = io.WriteString(w, `{"data":[{"embedding":[null,1]}]}`)
			return
		}
		data := make([]map[string]any, len(body["input"].([]any)))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float64{1, 0}}
		}
		writeJSON(t, w, map[string]any{"data": data})
	})
	inputs := append(twoTexts(), embedmodel.Content{Role: embedconfig.RoleDocument, Text: "gamma"})
	_, err := client.Embed(t.Context(), inputs)
	require.ErrorIs(t, err, embedclient.ErrInvalidVector)
	var api *embedclient.APIError
	require.ErrorAs(t, err, &api)
	assert.True(t, api.InputRejected())
	assert.Equal(t, http.StatusOK, api.StatusCode)
	assert.False(t, api.Retryable())
	var vectorErr *embedclient.VectorError
	require.ErrorAs(t, err, &vectorErr)
	assert.Equal(t, 2, vectorErr.Index, "the third input, not the first of the second request")
}

func TestEmbedTextsAppliesTheRoleAffixes(t *testing.T) {
	var sent []any
	client := newClient(t, unitModel(), embedconfig.Roles{QueryPrefix: "q: "}, embedconfig.Batch{}, func(w http.ResponseWriter, r *http.Request) {
		sent = readBody(t, r)["input"].([]any)
		writeJSON(t, w, map[string]any{"data": []map[string]any{{"index": 0, "embedding": []float64{1, 0}}}})
	})
	vectors, err := client.EmbedTexts(t.Context(), embedconfig.RoleQuery, []string{"alpha"})
	require.NoError(t, err)
	require.Len(t, vectors, 1)
	assert.Equal(t, []any{"q: alpha"}, sent)
}

func TestEmbedSplitsOneRoleWhenTokenBudgetIsSmall(t *testing.T) {
	var sizes []int
	client := newClient(t, unitModel(), embedconfig.Roles{}, embedconfig.Batch{
		Items: 8, MaxTokens: 5, InputTokenUpperBound: 2,
	}, func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		inputs := body["input"].([]any)
		sizes = append(sizes, len(inputs))
		data := make([]map[string]any, len(inputs))
		for i := range inputs {
			data[i] = map[string]any{"index": i, "embedding": []float64{1, 0}}
		}
		writeJSON(t, w, map[string]any{"data": data})
	})
	vectors, err := client.Embed(t.Context(), []embedmodel.Content{
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "one"},
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "two"},
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "three"},
	})
	require.NoError(t, err)
	assert.Equal(t, []int{2, 1}, sizes)
	require.Len(t, vectors, 3)
}

func TestEmbedDecodesBase64Float32Payload(t *testing.T) {
	want := []float32{1.25, -3.5}
	raw := make([]byte, 8)
	binary.LittleEndian.PutUint32(raw[0:4], math.Float32bits(want[0]))
	binary.LittleEndian.PutUint32(raw[4:8], math.Float32bits(want[1]))
	encoded := base64.StdEncoding.EncodeToString(raw)
	model := unitModel()
	model.Normalization = embedconfig.NormalizationNone
	model.EncodingFormat = "base64"
	client := newClient(t, model, embedconfig.Roles{}, embedconfig.Batch{}, func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		assert.Equal(t, "base64", body["encoding_format"])
		writeJSON(t, w, map[string]any{
			"data": []map[string]any{{"embedding": encoded}},
		})
	})
	vectors, err := client.Embed(t.Context(), oneText())
	require.NoError(t, err)
	require.Len(t, vectors, 1)
	assert.InDeltaSlice(t, want, vectors[0], 0)
}

func TestNewRejectsNonCosineMetric(t *testing.T) {
	for _, metric := range []embedconfig.Metric{embedconfig.MetricDotProduct, embedconfig.MetricL2} {
		t.Run(string(metric), func(t *testing.T) {
			model := unitModel()
			model.Metric = metric
			_, err := embedclient.New(embedclient.Options{
				Model:      model,
				Deployment: embedconfig.Deployment{BaseURL: "https://example.test/v1"},
			})
			require.EqualError(t, err, "embed model metric must be cosine; dot_product and l2 are not storable yet")
		})
	}
}

func TestNewRejectsUnsupportedEncodingFormat(t *testing.T) {
	model := unitModel()
	model.EncodingFormat = "bytes"
	_, err := embedclient.New(embedclient.Options{
		Model:      model,
		Deployment: embedconfig.Deployment{BaseURL: "https://example.test/v1"},
	})
	require.EqualError(t, err, "embed encoding format must be empty, float, or base64")
}

func TestNewRejectsTokenBoundAboveTheBudget(t *testing.T) {
	_, err := embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{BaseURL: "https://example.test/v1"},
		Batch:      embedconfig.Batch{Items: 4, MaxTokens: 3, InputTokenUpperBound: 4},
	})
	require.EqualError(t, err, "embed batch per-input token bound must fit in the aggregate cap")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newClient(
	t *testing.T,
	model embedconfig.Model,
	roles embedconfig.Roles,
	batch embedconfig.Batch,
	handler http.HandlerFunc,
) *embedclient.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := embedclient.New(embedclient.Options{
		Model:      model,
		Roles:      roles,
		Deployment: embedconfig.Deployment{BaseURL: srv.URL},
		Batch:      batch,
	})
	require.NoError(t, err)
	return client
}

func unitModel() embedconfig.Model {
	return embedconfig.Model{
		Name: "m", Dimensions: 2,
		Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationL2,
	}
}

func oneText() []embedmodel.Content {
	return []embedmodel.Content{{
		Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "alpha",
	}}
}

func twoTexts() []embedmodel.Content {
	return []embedmodel.Content{
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "alpha"},
		{Role: embedconfig.RoleDocument, Kind: embedmodel.KindText, Text: "beta"},
	}
}

func readBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	defer func() { _ = r.Body.Close() }()
	payload, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, jsonv2.Unmarshal(payload, &body))
	return body
}

func writeJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	payload, err := jsonv2.Marshal(body)
	require.NoError(t, err)
	w.Header().Set("Content-Type", "application/json")
	_, err = w.Write(payload)
	require.NoError(t, err)
}

const geminiDailyQuotaResponse = `{"error":{"code":429,"message":"You exceeded your current quota, please check your plan and billing details.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/embed_content_free_tier_requests","quotaId":"EmbedContentRequestsPerDayPerProjectPerModel-FreeTier"}]}]}}`

func TestEmbedSplitsRequestLimit(t *testing.T) {
	t.Run("face boundary", testRequestLimitErrorBoundary)
	t.Run("cancellation", testRequestLimitErrorCancellation)
	t.Run("incomplete read", testRequestLimitIncompleteRead)
	tests := []struct {
		name   string
		status int
		body   string
		split  bool
		reason embedclient.Reason
	}{
		{"input count", 400, `{"error":{"message":"maximum number of inputs is 1"}}`, true, embedclient.ReasonUnknown},
		{"input count per request", 400, `{"error":{"message":"maximum number of inputs per request is 1"}}`, true, embedclient.ReasonUnknown},
		{"inputs per request", 400, `{"error":"maximum inputs per request is 1"}`, true, embedclient.ReasonUnknown},
		{"tei", 422, `{"message":"batch size 64 > maximum allowed batch size 32"}`, true, embedclient.ReasonUnknown},
		{"batch limit", 400, "batch size limit is 1", true, embedclient.ReasonUnknown},
		{"truncated limit", 400, "batch size limit is 1" + strings.Repeat(" ", 4096) + " at minimum", false, embedclient.ReasonUnknown},
		{"suffix qualifier", 400, "batch size limit is 10 at minimum", false, embedclient.ReasonUnknown},
		{"prefix qualifier", 422, "at minimum, batch size limit is 10", false, embedclient.ReasonUnknown},
		{"batch token limit", 400, "batch size exceeds maximum 100 tokens", true, embedclient.ReasonUnknown},
		{"less or equal", 400, "batch size must be <= 1", true, embedclient.ReasonUnknown},
		{"at most", 400, "at most 1 input per request", true, embedclient.ReasonUnknown},
		{"not greater than", 400, "batch size must not be greater than 1", true, embedclient.ReasonUnknown},
		{"greater than maximum", 400, "batch size is greater than the maximum allowed batch size 1", true, embedclient.ReasonUnknown},
		{"alibaba documented", 400, `{"error":"Value error, batch size is invalid, it should not be larger than 1."}`, true, embedclient.ReasonUnknown},
		{"alibaba", 400, `{"error":"batch size is invalid, it should not be larger than 10"}`, true, embedclient.ReasonUnknown},
		{"alibaba response", 400, `{"error":{"message":"<400> InternalError.Algo.InvalidParameter: Value error, batch size is invalid, it should not be larger than 10.: input.contents","type":"InvalidParameter","code":"InvalidParameter"}}`, true, embedclient.ReasonUnknown},
		{"other status", 409, `{"error":"maximum number of inputs is 1"}`, false, embedclient.ReasonUnknown},
		{"invalid request", 400, `{"error":{"code":"invalid_request","message":"maximum number of inputs is 1"}}`, false, embedclient.ReasonInvalidRequest},
		{"unknown model", 400, `{"error":{"message":"model not found"}}`, false, embedclient.ReasonInvalidRequest},
		{"invalid dimensions", 400, `{"error":{"message":"invalid dimensions"}}`, false, embedclient.ReasonInvalidRequest},
		{"rejected key", 401, `{"error":{"message":"invalid api key"}}`, false, embedclient.ReasonCredentials},
		{"unrecognized refusal", 400, `{"error":{"message":"invalid request"}}`, false, embedclient.ReasonUnknown},
		{"too many inputs", 400, `{"error":{"message":"Too many inputs. The max number of inputs is 2048."}}`, true, embedclient.ReasonUnknown},
		{"Mistral tokens per batch", 400, `{"message":"Too many tokens overall, split into more batches.","code":"3210"}`, true, embedclient.ReasonUnknown},
		{"tokens per request", 400, `{"error":{"message":"Requested 400000 tokens, max 300000 tokens per request","code":null}}`, true, embedclient.ReasonUnknown},
		{"voyage batch tokens", 400, "max allowed tokens per submitted batch", true, embedclient.ReasonUnknown},
		{"voyage response", 400, `{"detail":"Request to model 'voyage-3-large' failed. The max allowed tokens per submitted batch is 120000. Your batch has 128810 tokens after truncation. Please lower the number of tokens in the batch."}`, true, embedclient.ReasonUnknown},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var sizes []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := readBody(t, r)
				sizes = append(sizes, len(body["input"].([]any)))
				w.WriteHeader(test.status)
				_, err := w.Write([]byte(test.body))
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)
			client, err := embedclient.New(embedclient.Options{Model: unitModel(), Deployment: embedconfig.Deployment{API: embedconfig.APIOpenAI, BaseURL: server.URL}, Batch: embedconfig.Batch{Items: 8}})
			require.NoError(t, err)
			_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"one", "two"})
			apiErr, ok := errors.AsType[*embedclient.APIError](err)
			require.True(t, ok)
			assert.Equal(t, reflect.TypeOf(apiErr), reflect.TypeOf(err))
			assert.Equal(t, &embedclient.APIError{StatusCode: test.status, Reason: test.reason}, apiErr)
			if test.split {
				assert.Equal(t, []int{2, 1}, sizes)
			} else {
				assert.Equal(t, []int{2}, sizes)
			}
		})
	}
}

func testRequestLimitIncompleteRead(t *testing.T) {
	calls := 0
	owned := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		body := io.MultiReader(strings.NewReader("batch size limit is 1"), iotest.ErrReader(io.ErrUnexpectedEOF))
		return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(body)}, nil
	})}
	client, err := embedclient.New(embedclient.Options{Model: unitModel(), Deployment: embedconfig.Deployment{API: embedconfig.APIOpenAI, BaseURL: "https://example.com"}, Batch: embedconfig.Batch{Items: 8}, HTTP: owned})
	require.NoError(t, err)
	_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"one", "two"})
	require.Error(t, err)
	assert.Equal(t, 1, calls)
}

func testRequestLimitErrorBoundary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, err := w.Write([]byte("maximum number of inputs per request is 1"))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	client, err := embedclient.New(embedclient.Options{Model: embedconfig.Model{Name: embedclient.FaceModel, Dimensions: 512, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/v1"}})
	require.NoError(t, err)
	_, err = client.EmbedFaces(t.Context(), []byte("preview"), []embedclient.FaceBox{{Width: 1, Height: 1}})
	require.Equal(t, reflect.TypeFor[*embedclient.APIError](), reflect.TypeOf(err))
	assert.Equal(t, &embedclient.APIError{StatusCode: http.StatusBadRequest, Reason: embedclient.ReasonUnknown}, err)
}

func testRequestLimitErrorCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	owned := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		cancel()
		return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("maximum number of inputs is 1"))}, nil
	})}
	client, err := embedclient.New(embedclient.Options{Model: unitModel(), Deployment: embedconfig.Deployment{API: embedconfig.APIOpenAI, BaseURL: "https://example.com"}, Batch: embedconfig.Batch{Items: 8}, HTTP: owned, Retry: embedclient.Retry{MaxAttempts: 2}})
	require.NoError(t, err)
	_, err = client.EmbedTexts(ctx, embedconfig.RoleDocument, []string{"one", "two"})
	require.ErrorIs(t, err, context.Canceled)
	apiErr, ok := errors.AsType[*embedclient.APIError](err)
	require.True(t, ok)
	assert.Equal(t, &embedclient.APIError{StatusCode: http.StatusBadRequest, Reason: embedclient.ReasonUnknown}, apiErr)
}

// TestEmbedClassifiesFailedResponses pins how a failed response becomes a
// Reason: the status decides most classes, and for 400, 413, and 422 the
// provider's error code or message separates an input the endpoint refuses
// from a request it never accepts. Only an input rejection may skip a
// document, so an unrecognized 400 must not become one.
func TestEmbedClassifiesFailedResponses(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   embedclient.Reason
		vertex bool
	}{
		{
			"structured context length code", http.StatusBadRequest,
			`{"error":{"message":"This model's maximum context length is 8192 tokens","type":"invalid_request_error","code":"context_length_exceeded"}}`,
			embedclient.ReasonInputTooLong, false,
		},
		{
			"structured model code", http.StatusBadRequest,
			`{"error":{"message":"The model does not exist","code":"model_not_found"}}`,
			embedclient.ReasonInvalidRequest, false,
		},
		{
			"plain error string over the context", http.StatusBadRequest,
			`{"error":"maximum context length is 8192 tokens"}`, embedclient.ReasonInputTooLong, false,
		},
		{"text body token overflow", http.StatusBadRequest, "token window overflow", embedclient.ReasonInputTooLong, false},
		{"llama-server batch too small", http.StatusInternalServerError, `{"error":{"code":500,"message":"input (702 tokens) is too large to process. increase the physical batch size (current batch size: 512)","type":"server_error"}}`, embedclient.ReasonInputTooLong, false},
		{"payload too large", http.StatusRequestEntityTooLarge, "input too large", embedclient.ReasonInputTooLong, false},
		{"payload too large without a body", http.StatusRequestEntityTooLarge, "", embedclient.ReasonInputTooLong, false},
		{"payload too large invalid request", http.StatusRequestEntityTooLarge, `{"error":{"code":"invalid_request","message":"request body too large"}}`, embedclient.ReasonInvalidRequest, false},
		{"content policy", http.StatusUnprocessableEntity, "content policy violation", embedclient.ReasonContentPolicy, false},
		{
			"unsupported dimensions", http.StatusBadRequest,
			`{"error":"input exceeds supported dimensions"}`, embedclient.ReasonInvalidRequest, false,
		},
		{"unknown model", http.StatusBadRequest, `{"error":"model \"x\" not found"}`, embedclient.ReasonInvalidRequest, false},
		// Bodies below follow the error shapes each server sends.
		{
			"openai context length with a null code", http.StatusBadRequest,
			`{"error":{"message":"Invalid 'input': maximum context length is 8192 tokens.","type":"invalid_request_error","param":null,"code":null}}`,
			embedclient.ReasonInputTooLong, false,
		},
		{
			"openai unsupported dimensions", http.StatusBadRequest,
			`{"error":{"message":"This model does not support specifying dimensions.","type":"invalid_request_error","param":null,"code":null}}`,
			embedclient.ReasonInvalidRequest, false,
		},
		{
			"openai model without access", http.StatusForbidden,
			`{"error":{"message":"The model does not exist or you do not have access to it.","code":"model_not_found"}}`,
			embedclient.ReasonInvalidRequest, false,
		},
		{
			"ollama native context length", http.StatusBadRequest,
			`{"error":"the input length exceeds the context length"}`, embedclient.ReasonInputTooLong, false,
		},
		{
			"ollama openai route invalid input", http.StatusBadRequest,
			`{"error":{"message":"invalid input","type":"invalid_request_error","param":null,"code":null}}`,
			embedclient.ReasonUnknown, false,
		},
		{
			"tei token limit", http.StatusUnprocessableEntity,
			`{"message":"Input validation error: ` + "`inputs`" + ` must have less than 512 tokens. Given: 600","code":422,"type":"Validation"}`,
			embedclient.ReasonInputTooLong, false,
		},
		{
			"tei batch limit", http.StatusUnprocessableEntity,
			`{"message":"batch size 64 > maximum allowed batch size 32","code":422,"type":"Validation"}`,
			embedclient.ReasonUnknown, false,
		},
		{
			"tei plain text rejection", http.StatusUnprocessableEntity,
			"Failed to deserialize the JSON body into the target type", embedclient.ReasonUnknown, false,
		},
		{
			"vllm context length", http.StatusBadRequest,
			`{"error":{"message":"This model's maximum context length is 512 tokens. However, you requested 600 tokens.","type":"BadRequestError","param":"input_tokens","code":400}}`,
			embedclient.ReasonInputTooLong, false,
		},
		{
			"vllm matryoshka dimensions", http.StatusBadRequest,
			`{"error":{"message":"Model 'x' does not support Matryoshka embeddings; dimensions must be unset","type":"BadRequestError","param":null,"code":400}}`,
			embedclient.ReasonInvalidRequest, false,
		},
		{
			"litellm context window", http.StatusBadRequest,
			`{"error":{"message":"litellm.ContextWindowExceededError: input too long","type":null,"param":null,"code":"400"}}`,
			embedclient.ReasonInputTooLong, false,
		},
		{
			"request input count", http.StatusBadRequest,
			`{"error":{"message":"Too many inputs. The max number of inputs is 2048.","code":null}}`,
			embedclient.ReasonUnknown, false,
		},
		{
			"request token total", http.StatusBadRequest,
			`{"error":{"message":"Requested 400000 tokens, max 300000 tokens per request","code":null}}`,
			embedclient.ReasonUnknown, false,
		},
		{"empty 400", http.StatusBadRequest, "", embedclient.ReasonUnknown, false},
		{"route text", http.StatusBadRequest, "no route", embedclient.ReasonUnknown, false},
		{"invalid token wording", http.StatusBadRequest, "invalid token", embedclient.ReasonUnknown, false},
		{"unsupported content type", http.StatusUnprocessableEntity, "unsupported content type", embedclient.ReasonUnknown, false},
		{"not found", http.StatusNotFound, "model not found", embedclient.ReasonInvalidRequest, false},
		{"unauthorized", http.StatusUnauthorized, "invalid token", embedclient.ReasonCredentials, false},
		{"forbidden", http.StatusForbidden, "forbidden", embedclient.ReasonCredentials, false},
		{"rate limited", http.StatusTooManyRequests, "input rate limited", embedclient.ReasonRateLimited, false},
		{"daily quota", http.StatusTooManyRequests, geminiDailyQuotaResponse, embedclient.ReasonQuotaExhausted, false},
		{"minute quota", http.StatusTooManyRequests, `{"error":{"details":[{"violations":[{"quotaId":"EmbedContentRequestsPerMinutePerProjectPerModel"}]}]}}`, embedclient.ReasonRateLimited, false},
		{"mixed quotas", http.StatusTooManyRequests, `{"error":{"details":[{"violations":[{"quotaId":"EmbedContentRequestsPerMinutePerProjectPerModel"},{"quotaId":"EmbedContentRequestsPerDayPerProjectPerModel-FreeTier"}]}]}}`, embedclient.ReasonQuotaExhausted, false},
		{"array daily quota", http.StatusTooManyRequests, `[` + geminiDailyQuotaResponse + `]`, embedclient.ReasonQuotaExhausted, false},
		{"array minute quota", http.StatusTooManyRequests, `[{"error":{"details":[{"violations":[{"quotaId":"EmbedContentRequestsPerMinutePerProjectPerModel"}]}]}}]`, embedclient.ReasonRateLimited, false},
		{"forbidden model with daily quota", http.StatusForbidden, `{"error":{"code":"model_not_found","details":[{"violations":[{"quotaId":"EmbedContentRequestsPerDayPerProjectPerModel-FreeTier"}]}]}}`, embedclient.ReasonInvalidRequest, false},
		{"openai quota type", http.StatusTooManyRequests, `{"error":{"type":"insufficient_quota","code":null}}`, embedclient.ReasonQuotaExhausted, false},
		{"openai quota code with numeric type", http.StatusTooManyRequests, `{"error":{"type":123,"code":"insufficient_quota"}}`, embedclient.ReasonQuotaExhausted, false},
		{"openai credit balance", http.StatusTooManyRequests, `{"error":{"code":"credit_balance_exhausted"}}`, embedclient.ReasonQuotaExhausted, false},
		{"openai organization usage", http.StatusTooManyRequests, `{"error":{"code":"organization_usage_limit_exceeded"}}`, embedclient.ReasonQuotaExhausted, false},
		{"openai organization spend", http.StatusTooManyRequests, `{"error":{"code":"organization_spend_limit_exceeded"}}`, embedclient.ReasonQuotaExhausted, false},
		{"openai project spend", http.StatusTooManyRequests, `{"error":{"code":"project_spend_limit_exceeded"}}`, embedclient.ReasonQuotaExhausted, false},
		{"openai rate limit", http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded"}}`, embedclient.ReasonRateLimited, false},
		{"server error", http.StatusInternalServerError, "token error", embedclient.ReasonUnavailable, false},
		{"bad gateway", http.StatusBadGateway, "", embedclient.ReasonUnavailable, false},
		{"vertex single token limit", http.StatusBadRequest, `{"error":{"message":"input token count is 3000 but the model supports up to 2048"}}`, embedclient.ReasonInputTooLong, true},
		{"vertex invalid token", http.StatusBadRequest, `{"error":{"message":"Invalid token"}}`, embedclient.ReasonUnknown, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			t.Cleanup(server.Close)
			deployment := embedconfig.Deployment{BaseURL: server.URL}
			if test.vertex {
				deployment.API = embedconfig.APIVertex
				deployment.BaseURL += "/publishers/google/models"
			}
			client, err := embedclient.New(embedclient.Options{Model: unitModel(), Deployment: deployment})
			require.NoError(t, err)
			_, err = client.Embed(t.Context(), oneText())
			api, ok := errors.AsType[*embedclient.APIError](err)
			require.True(t, ok, "got %v", err)
			assert.Equal(t, test.want, api.Reason)
			assert.Equal(t, test.want == embedclient.ReasonInputTooLong || test.want == embedclient.ReasonContentPolicy,
				api.InputRejected())
			assert.Contains(t, err.Error(), test.want.String())
		})
	}
}
