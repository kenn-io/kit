package s3store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"
)

func TestReplaceOwnershipAccepts412WhenMarkerAlreadyMatchesNext(t *testing.T) {
	initial := packstore.Ownership{
		Format: packstore.OwnershipFormatV1,
		Vault:  "test-vault",
		Store:  "archive",
		Epoch:  "epoch-1",
	}
	next := initial
	next.Epoch = "epoch-2"

	for _, tt := range []struct {
		name     string
		expected *packstore.Ownership
		target   packstore.Ownership
	}{
		{name: "initial attach", expected: nil, target: initial},
		{name: "takeover", expected: &initial, target: next},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			initialBytes, err := packstore.MarshalOwnership(initial)
			require.NoError(err)
			targetBytes, err := packstore.MarshalOwnership(tt.target)
			require.NoError(err)

			var gets, puts int
			backend := newHTTPBackend(packstore.DefaultLimits(), func(request *http.Request) (*http.Response, error) {
				switch request.Method {
				case http.MethodGet:
					gets++
					body := targetBytes
					etag := `"target-etag"`
					if tt.expected != nil && gets == 1 {
						body = initialBytes
						etag = `"initial-etag"`
					}
					header := make(http.Header)
					header.Set("Content-Length", strconv.Itoa(len(body)))
					header.Set("ETag", etag)
					return &http.Response{
						StatusCode: http.StatusOK, Header: header,
						Body:          io.NopCloser(bytes.NewReader(body)),
						ContentLength: int64(len(body)), Request: request,
					}, nil
				case http.MethodPut:
					puts++
					return xmlResponse(request, http.StatusPreconditionFailed,
						`<Error><Code>PreconditionFailed</Code></Error>`), nil
				default:
					return xmlResponse(request, http.StatusInternalServerError,
						`<Error><Code>UnexpectedRequest</Code></Error>`), nil
				}
			})

			err = backend.ReplaceOwnership(t.Context(), tt.target, tt.expected)
			require.NoError(err)
			assert.Equal(1, puts)
			owner, etag := backend.expectedOwnership()
			require.NotNil(owner)
			assert.Equal(tt.target, *owner)
			assert.Equal(`"target-etag"`, etag)
		})
	}
}

func TestReplaceOwnership412WithOtherOwnerStillFences(t *testing.T) {
	requested := packstore.Ownership{
		Format: packstore.OwnershipFormatV1,
		Vault:  "test-vault",
		Store:  "archive",
		Epoch:  "epoch-1",
	}
	other := requested
	other.Epoch = "epoch-other"
	otherBytes, err := packstore.MarshalOwnership(other)
	require.NoError(t, err)

	backend := newHTTPBackend(packstore.DefaultLimits(), func(request *http.Request) (*http.Response, error) {
		switch request.Method {
		case http.MethodPut:
			return xmlResponse(request, http.StatusPreconditionFailed,
				`<Error><Code>PreconditionFailed</Code></Error>`), nil
		case http.MethodGet:
			header := make(http.Header)
			header.Set("Content-Length", strconv.Itoa(len(otherBytes)))
			header.Set("ETag", `"other-etag"`)
			return &http.Response{
				StatusCode: http.StatusOK, Header: header,
				Body:          io.NopCloser(bytes.NewReader(otherBytes)),
				ContentLength: int64(len(otherBytes)), Request: request,
			}, nil
		default:
			return xmlResponse(request, http.StatusInternalServerError,
				`<Error><Code>UnexpectedRequest</Code></Error>`), nil
		}
	})

	err = backend.ReplaceOwnership(t.Context(), requested, nil)
	require.ErrorIs(t, err, packstore.ErrStoreFenced)
	mismatch, ok := errors.AsType[*packstore.OwnershipMismatchError](err)
	require.True(t, ok)
	assert.Equal(t, other, mismatch.Actual)
}

func TestRequireOwnershipConnectionFailureIsUnavailableNotFenced(t *testing.T) {
	content := []byte("blocked write")
	hash := hashOf(content)
	for _, tt := range []struct {
		name      string
		roundTrip func(*http.Request) (*http.Response, error)
		wantErr   error
	}{
		{
			name: "connection error",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return nil, errors.New("connection refused")
			},
			wantErr: packstore.ErrStoreUnavailable,
		},
		{
			name: "service unavailable",
			roundTrip: func(request *http.Request) (*http.Response, error) {
				return xmlResponse(request, http.StatusServiceUnavailable,
					`<Error><Code>SlowDown</Code></Error>`), nil
			},
			wantErr: packstore.ErrStoreUnavailable,
		},
		{
			name: "canceled",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return nil, context.Canceled
			},
			wantErr: context.Canceled,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var writes int
			backend := newHTTPBackend(packstore.DefaultLimits(), func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodGet {
					writes++
				}
				return tt.roundTrip(request)
			})
			attachTestBackend(backend)

			_, err := backend.PublishLoose(t.Context(), hash, bytes.NewReader(content), packstore.PublishOptions{})

			require.ErrorIs(t, err, tt.wantErr)
			require.NotErrorIs(t, err, packstore.ErrStoreFenced)
			assert.Zero(t, writes, "write must still be refused when marker cannot be read")
		})
	}
}

func TestRequireOwnershipMissingOrCorruptMarkerStillFences(t *testing.T) {
	for _, tt := range []struct {
		name      string
		roundTrip func(*http.Request) (*http.Response, error)
		cause     error
	}{
		{
			name: "missing marker",
			roundTrip: func(request *http.Request) (*http.Response, error) {
				return xmlResponse(request, http.StatusNotFound,
					`<Error><Code>NoSuchKey</Code></Error>`), nil
			},
			cause: packstore.ErrPhysicalMissing,
		},
		{
			name: "corrupt marker",
			roundTrip: func(request *http.Request) (*http.Response, error) {
				body := []byte("not json")
				header := make(http.Header)
				header.Set("Content-Length", strconv.Itoa(len(body)))
				return &http.Response{
					StatusCode: http.StatusOK, Header: header,
					Body:          io.NopCloser(bytes.NewReader(body)),
					ContentLength: int64(len(body)), Request: request,
				}, nil
			},
			cause: packstore.ErrPhysicalCorrupt,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := newHTTPBackend(packstore.DefaultLimits(), tt.roundTrip)
			attachTestBackend(backend)

			_, err := backend.requireOwnership(t.Context())
			require.ErrorIs(t, err, packstore.ErrStoreFenced)
			require.ErrorIs(t, err, tt.cause)
		})
	}
}

func TestReplaceOwnershipUnavailableMarkerReadIsNotFenced(t *testing.T) {
	initial := packstore.Ownership{
		Format: packstore.OwnershipFormatV1,
		Vault:  "test-vault",
		Store:  "archive",
		Epoch:  "epoch-1",
	}
	next := initial
	next.Epoch = "epoch-2"

	t.Run("pre-read unavailable", func(t *testing.T) {
		backend := newHTTPBackend(packstore.DefaultLimits(), func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp: connection refused")
		})
		err := backend.ReplaceOwnership(t.Context(), next, &initial)
		require.ErrorIs(t, err, packstore.ErrStoreUnavailable)
		require.NotErrorIs(t, err, packstore.ErrStoreFenced)
	})

	t.Run("post-412 read unavailable", func(t *testing.T) {
		backend := newHTTPBackend(packstore.DefaultLimits(), func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPut {
				return xmlResponse(request, http.StatusPreconditionFailed,
					`<Error><Code>PreconditionFailed</Code></Error>`), nil
			}
			return nil, errors.New("connection reset by peer")
		})
		err := backend.ReplaceOwnership(t.Context(), initial, nil)
		require.ErrorIs(t, err, packstore.ErrStoreUnavailable)
		require.NotErrorIs(t, err, packstore.ErrStoreFenced)
	})
}
