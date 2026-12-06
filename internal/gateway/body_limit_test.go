// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const bodyTestKey = "berth-body-test-key"

// forwardServe sends a POST /v1/chat/completions with the node key and a
// loopback Host, the way an OpenAI client calls the gateway.
func forwardServe(t *testing.T, body io.Reader, length int64) *httptest.ResponseRecorder {
	t.Helper()
	g := &Gateway{Key: bodyTestKey}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	req.Host = "127.0.0.1"
	req.Header.Set("Authorization", "Bearer "+bodyTestKey)
	req.ContentLength = length
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	return rec
}

// errorReader fails if anything reads it: the Content-Length path must
// answer before a single byte comes off the wire.
type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("body must not be read") }

// fillReader makes n bytes without holding them: a large body whose length
// httptest cannot see, as a chunked upload arrives.
type fillReader struct{ n int64 }

func (f *fillReader) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > f.n {
		p = p[:f.n]
	}
	for i := range p {
		p[i] = 'a'
	}
	f.n -= int64(len(p))
	return len(p), nil
}

// A body past the limit with no Content-Length is refused with 413 after the
// limit plus one byte is read, not cut and parsed as a missing model.
func TestForwardRefusesOversizedBody(t *testing.T) {
	// io.LimitReader hides the length from httptest.NewRequest, so the
	// request arrives without a Content-Length, as a chunked upload does.
	r := io.LimitReader(&fillReader{n: maxRequestBody + 1}, maxRequestBody+1)
	rec := forwardServe(t, r, -1)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body %s", rec.Code, rec.Body.String())
	}
	if want := fmt.Sprintf("%d MiB", maxRequestBody>>20); !strings.Contains(rec.Body.String(), want) {
		t.Errorf("message does not name the %s limit: %s", want, rec.Body.String())
	}
}

// A Content-Length past the limit is refused before the body is read.
func TestForwardRefusesOversizedContentLength(t *testing.T) {
	rec := forwardServe(t, errorReader{}, maxRequestBody+1)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body %s", rec.Code, rec.Body.String())
	}
	if want := fmt.Sprintf("%d MiB", maxRequestBody>>20); !strings.Contains(rec.Body.String(), want) {
		t.Errorf("message does not name the %s limit: %s", want, rec.Body.String())
	}
}

// Bad JSON and a missing model are two different 400s.
func TestForwardSplitsBadJSONFromMissingModel(t *testing.T) {
	bad := forwardServe(t, strings.NewReader(`{"model":`), -1)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON status = %d, want 400", bad.Code)
	}
	if !strings.Contains(bad.Body.String(), "not valid JSON") {
		t.Errorf("bad JSON message = %s", bad.Body.String())
	}
	if strings.Contains(bad.Body.String(), "needs a model") {
		t.Errorf("bad JSON answered as a missing model: %s", bad.Body.String())
	}

	none := forwardServe(t, strings.NewReader(`{"stream":true}`), -1)
	if none.Code != http.StatusBadRequest {
		t.Fatalf("missing model status = %d, want 400", none.Code)
	}
	if !strings.Contains(none.Body.String(), "the request needs a model") {
		t.Errorf("missing model message = %s", none.Body.String())
	}
}
