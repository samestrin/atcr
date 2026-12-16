package quickstart

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// ModelsTimeout bounds one /models lookup, connect through body.
const ModelsTimeout = 10 * time.Second

// MaxModelsBody caps a /models response. Synthetic's list is a few KiB; 1 MiB
// leaves room for a provider with many models and still bounds a hostile one.
const MaxModelsBody = 1 << 20

// ErrModelsTooLarge is returned when a /models response exceeds MaxModelsBody.
var ErrModelsTooLarge = errors.New("response over 1 MiB")

// StatusError is a /models response with a non-2xx status.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// FetchModels GETs <baseURL>/models and returns the body. It sends
// `Authorization: Bearer <apiKey>` only when apiKey is set (Synthetic serves
// /models without a key), bounds the call by ModelsTimeout and the body by
// MaxModelsBody, and reports a non-2xx status as *StatusError. A nil client
// uses http.DefaultClient. This is the one /models fetcher quickstart and
// doctor share; the refresh job keeps its curl and calls SelectFamilies on the
// body directly.
func FetchModels(ctx context.Context, client *http.Client, baseURL, apiKey string) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(ctx, ModelsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(baseURL, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &StatusError{Code: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxModelsBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > MaxModelsBody {
		return nil, ErrModelsTooLarge
	}
	return body, nil
}

// LookupFailure names why a FetchModels call failed in a few words, for a
// one-line stderr note: "timed out", "HTTP 401", "no network",
// "response over 1 MiB", or the error's own text for anything else. It never
// includes the request URL or headers, so the key cannot leak through it.
func LookupFailure(err error) string {
	var se *StatusError
	var ne net.Error
	var oe *net.OpError
	switch {
	case errors.As(err, &se):
		return se.Error()
	case errors.Is(err, ErrModelsTooLarge):
		return ErrModelsTooLarge.Error()
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timed out"
	case errors.As(err, &oe):
		return "no network"
	}
	return err.Error()
}
