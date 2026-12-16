package quickstart

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchModels_GetsModelsUnderBaseURL(t *testing.T) {
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	body, err := FetchModels(context.Background(), srv.Client(), srv.URL+"/openai/v1/", "")
	require.NoError(t, err)
	assert.Equal(t, `{"data":[]}`, string(body))
	assert.Equal(t, "/openai/v1/models", gotPath, "a trailing slash on base_url is not doubled")
	assert.Equal(t, http.MethodGet, gotMethod)
}

func TestFetchModels_AuthorizationOnlyWithKey(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, present := r.Header["Authorization"]
		if present {
			auth = append(auth, r.Header.Get("Authorization"))
		} else {
			auth = append(auth, "<none>")
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	_, err := FetchModels(context.Background(), srv.Client(), srv.URL, "sk-test")
	require.NoError(t, err)
	_, err = FetchModels(context.Background(), srv.Client(), srv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"Bearer sk-test", "<none>"}, auth)
}

func TestFetchModels_Non2xxIsStatusError(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError, http.StatusMovedPermanently} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if code == http.StatusMovedPermanently {
				w.WriteHeader(code) // no Location: the client cannot follow it
				return
			}
			http.Error(w, "nope", code)
		}))
		_, err := FetchModels(context.Background(), srv.Client(), srv.URL, "")
		srv.Close()
		var se *StatusError
		require.ErrorAs(t, err, &se, "HTTP %d", code)
		assert.Equal(t, code, se.Code)
		assert.Equal(t, fmt.Sprintf("HTTP %d", code), LookupFailure(err))
	}
}

func TestFetchModels_TimeoutIsReported(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := FetchModels(ctx, srv.Client(), srv.URL, "")
	require.Error(t, err)
	assert.Equal(t, "timed out", LookupFailure(err))
}

func TestFetchModels_NoNetwork(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens on the port any more

	_, err := FetchModels(context.Background(), &http.Client{}, url, "")
	require.Error(t, err)
	assert.Equal(t, "no network", LookupFailure(err))
}

func TestFetchModels_BodyOverCapIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", MaxModelsBody+1)))
	}))
	defer srv.Close()

	_, err := FetchModels(context.Background(), srv.Client(), srv.URL, "")
	require.ErrorIs(t, err, ErrModelsTooLarge)
	assert.Equal(t, "response over 1 MiB", LookupFailure(err))
}

func TestFetchModels_BodyAtCapIsAccepted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", MaxModelsBody)))
	}))
	defer srv.Close()

	body, err := FetchModels(context.Background(), srv.Client(), srv.URL, "")
	require.NoError(t, err)
	assert.Len(t, body, MaxModelsBody)
}

func TestFetchModels_BadBaseURL(t *testing.T) {
	_, err := FetchModels(context.Background(), nil, "://nope", "")
	require.Error(t, err)
	assert.NotEqual(t, "no network", LookupFailure(err), "a malformed base_url is not a network failure")
}

func TestLookupFailure_OtherErrorUsesItsText(t *testing.T) {
	assert.Equal(t, "boom", LookupFailure(errors.New("boom")))
}
