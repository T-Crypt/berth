// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
)

const anthropicTestKey = "berth-test-key-0123456789"

// An engine's error after the stream's headers went out ends the stream as
// one event in the route's shape. The engine's own error object is kept; a
// body that is not one is quoted.
func TestHeldErrorBecomesTheLastEvent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		anthropic bool
		want      string
	}{
		{"openai object over two lines", 400, "{\"error\":\n{\"code\":\"x\"}}", false,
			"data: {\"error\":{\"code\":\"x\"}}\n\ndata: [DONE]\n\n"},
		{"anthropic object", 529, `{"type":"error","error":{"type":"overloaded_error"}}`, true,
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n"},
		{"plain text", 500, "boom\n", false,
			"data: {\"error\":{\"code\":\"engine_error\",\"message\":\"the engine answered 500: boom\",\"type\":\"berth\"}}\n\ndata: [DONE]\n\n"},
		{"openai object on an anthropic route", 429, `{"error":{"code":"x"}}`, true,
			`event: error` + "\n" + `data: {"error":{"message":"the engine answered 429: {\"error\":{\"code\":\"x\"}} (berth code: engine_error)","type":"rate_limit_error"},"type":"error"}` + "\n\n"},
		{"no error", 200, "data: tok\n\n", false, "data: tok\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			b := &bodyOnly{ResponseWriter: rec}
			b.WriteHeader(tc.status)
			half := len(tc.body) / 2
			_, _ = b.Write([]byte(tc.body[:half]))
			b.Flush()
			_, _ = b.Write([]byte(tc.body[half:]))
			b.finish(tc.anthropic)
			if got := rec.Body.String(); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}

	rec := httptest.NewRecorder()
	b := &bodyOnly{ResponseWriter: rec}
	b.WriteHeader(500)
	if n, err := b.Write(make([]byte, 2*maxHeldError)); n != 2*maxHeldError || err != nil || len(b.held) != maxHeldError {
		t.Errorf("a long error body: wrote %d, held %d, err %v", n, len(b.held), err)
	}
}

// Refusals from before a model is known, and the context refusal, reach an
// Anthropic client in the Anthropic shape, on a card's own URL too.
func TestRefusalsOnAnthropicRoutes(t *testing.T) {
	check := func(name string, rec *httptest.ResponseRecorder, status int, typ string) {
		t.Helper()
		var e struct {
			Type  string
			Error struct{ Type, Message string }
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || rec.Code != status || e.Type != "error" || e.Error.Type != typ || e.Error.Message == "" {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body, status, typ)
		}
	}
	h := (&Gateway{Socket: "none", Key: anthropicTestKey, Log: slog.New(slog.DiscardHandler)}).Handler()
	for _, tc := range []struct {
		name, path, host, origin, key string
		status                        int
		typ                           string
	}{
		{"wrong key", "/v1/messages", "127.0.0.1", "", "nope", http.StatusUnauthorized, "authentication_error"},
		{"wrong key on a card", "/cards/gpu0/v1/messages", "127.0.0.1", "", "nope", http.StatusUnauthorized, "authentication_error"},
		{"browser", "/v1/messages/count_tokens", "127.0.0.1", "http://evil.example", anthropicTestKey, http.StatusForbidden, "permission_error"},
		{"foreign host", "/v1/messages", "evil.example", "", anthropicTestKey, http.StatusForbidden, "permission_error"},
		{"card with no berthd", "/cards/gpu0/v1/messages", "127.0.0.1", "", anthropicTestKey, http.StatusServiceUnavailable, "overloaded_error"},
	} {
		r := httptest.NewRequest("POST", "http://"+tc.host+tc.path, strings.NewReader("{}"))
		r.Header.Set("x-api-key", tc.key)
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		check(tc.name, rec, tc.status, tc.typ)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tokens":[1,2,3,4,5]}`))
	}))
	defer srv.Close()
	rec := httptest.NewRecorder()
	g := &Gateway{Engines: []config.Engine{}}
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"longer than the window"}]}`)
	if g.preflight(t.Context(), rec, target{url: srv.URL, live: true}, "m", "m", body,
		[]proto.Engine{{Name: "small", URL: srv.URL, Up: true, Window: 4}}, true) {
		t.Fatal("a prompt over the window passed")
	}
	check("context", rec, http.StatusBadRequest, "invalid_request_error")
	if !strings.Contains(rec.Body.String(), "context_exceeded") {
		t.Errorf("the message lost the code: %s", rec.Body)
	}
}
