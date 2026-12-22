// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/config"
)

// anthropicErrorBody is the Anthropic error envelope a client parses.
type anthropicErrorBody struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// An engine that dies before it answers gives an Anthropic client the
// Anthropic error shape: a JSON body on a non-streamed request, an error
// event with no DONE on a streamed one. The berth code stays in the message.
func TestAnthropicStartFailureShapes(t *testing.T) {
	sock, _ := daemon(t)
	crash := `echo "prefill gemm: cublasCreate: cuBLAS status 1" >&2; exit 1`
	g := &Gateway{Socket: sock, Ready: 5 * time.Second, Key: testKey, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Engines: []config.Engine{{Name: "crashy", URL: "http://" + freeAddr(t),
			Start: []string{"sh", "-c", crash}, Serves: []string{"m"}}}}
	gw := httptest.NewServer(g.Handler())
	defer gw.Close()

	reqBody := `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`

	t.Run("non-streamed", func(t *testing.T) {
		resp := call(t, "POST", gw.URL+"/v1/messages", reqBody)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503: %s", resp.StatusCode, body)
		}
		var got anthropicErrorBody
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("body is not JSON: %v: %s", err, body)
		}
		if got.Type != "error" || got.Error.Type != "api_error" {
			t.Fatalf("type %q, error.type %q, want error/api_error: %s", got.Type, got.Error.Type, body)
		}
		if !strings.Contains(got.Error.Message, "engine_oom") || !strings.Contains(got.Error.Message, "cuBLAS status 1") {
			t.Fatalf("message %q does not keep the berth code and the cause", got.Error.Message)
		}
	})

	t.Run("streamed", func(t *testing.T) {
		resp := call(t, "POST", gw.URL+"/v1/messages", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		s := string(body)
		if !strings.HasPrefix(s, "event: error\n") {
			t.Fatalf("stream does not open with the error event: %s", s)
		}
		if strings.Contains(s, "[DONE]") {
			t.Fatalf("Anthropic stream carries an OpenAI DONE: %s", s)
		}
		var got anthropicErrorBody
		for line := range strings.SplitSeq(s, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				if err := json.Unmarshal([]byte(data), &got); err != nil {
					t.Fatalf("error event is not JSON: %v: %s", err, data)
				}
			}
		}
		if got.Type != "error" || got.Error.Type != "api_error" {
			t.Fatalf("type %q, error.type %q, want error/api_error: %s", got.Type, got.Error.Type, s)
		}
		if !strings.Contains(got.Error.Message, "engine_oom") {
			t.Fatalf("message %q does not keep the berth code", got.Error.Message)
		}
	})

	t.Run("openai route unchanged", func(t *testing.T) {
		resp := call(t, "POST", gw.URL+"/v1/chat/completions", reqBody)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503: %s", resp.StatusCode, body)
		}
		if !strings.Contains(string(body), `"type":"berth"`) || !strings.Contains(string(body), `"code":"engine_oom"`) {
			t.Fatalf("chat error is not the OpenAI shape: %s", body)
		}
	})
}

// A start that waits for the card or gets no berth is Anthropic's
// overloaded_error, since the client should try again later. The status
// stays berth's 503.
func TestAnthropicOverloadedError(t *testing.T) {
	g := &Gateway{Log: slogDiscard()}
	w := httptest.NewRecorder()
	g.startFailed(context.Background(), w, "e", "m", &startError{code: "no_berth", msg: "e got no berth: gave up"}, true)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", w.Code)
	}
	var got anthropicErrorBody
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, w.Body.String())
	}
	if got.Type != "error" || got.Error.Type != "overloaded_error" {
		t.Fatalf("type %q, error.type %q, want error/overloaded_error: %s", got.Type, got.Error.Type, w.Body.String())
	}
	if !strings.Contains(got.Error.Message, "no_berth") {
		t.Fatalf("message %q does not keep the berth code", got.Error.Message)
	}
}
