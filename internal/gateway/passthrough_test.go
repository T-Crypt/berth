// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/T-Crypt/berth/internal/config"
)

// apiCall is one request an Anthropic- or Responses-API engine stand-in
// received: its path, body, and the credential headers the gateway sent.
type apiCall struct {
	path, body, auth, apiKey string
}

// apiEngine is an engine that answers the Anthropic messages and Responses
// APIs as well as /v1/models, and records each request it gets.
func apiEngine(t *testing.T, model string) (*httptest.Server, func() []apiCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []apiCall
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"object":"list","data":[{"id":%q}]}`, model)
	})
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/responses"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			calls = append(calls, apiCall{
				path: r.URL.Path, body: string(b),
				auth: r.Header.Get("Authorization"), apiKey: r.Header.Get("x-api-key"),
			})
			mu.Unlock()
			fmt.Fprintf(w, `{"marker":%q}`, path)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() []apiCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]apiCall(nil), calls...)
	}
}

// anthropicGateway is a gateway in front of one live apiEngine.
func anthropicGateway(t *testing.T) (*httptest.Server, func() []apiCall) {
	t.Helper()
	srv, calls := apiEngine(t, "sonnet-on-berth")
	gw, _ := keyGateway(t, config.Engine{Name: "anthropic", Type: "custom", URL: srv.URL,
		Serves: []string{"sonnet-on-berth"}})
	return gw, calls
}

// A Claude Code client sends its key in x-api-key. The gateway admits it,
// and the request reaches the engine with the model and body unchanged and
// with neither the node key nor the header it came in.
func TestAnthropicMessagesForwardedWithXAPIKey(t *testing.T) {
	gw, calls := anthropicGateway(t)
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/responses"} {
		body := fmt.Sprintf(`{"model":"sonnet-on-berth","max_tokens":64,"messages":[{"role":"user","content":"hi from %s"}]}`, path)
		req, err := http.NewRequest("POST", gw.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-api-key", testKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(got), `"marker":"`+path+`"`) {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, got)
		}
	}
	got := calls()
	if len(got) != 3 {
		t.Fatalf("the engine saw %d requests, want 3", len(got))
	}
	for i, c := range got {
		wantBody := fmt.Sprintf(`{"model":"sonnet-on-berth","max_tokens":64,"messages":[{"role":"user","content":"hi from %s"}]}`, c.path)
		if c.body != wantBody {
			t.Errorf("%s body = %q, want %q", c.path, c.body, wantBody)
		}
		if !strings.Contains(c.body, `"model":"sonnet-on-berth"`) {
			t.Errorf("%s lost the model", c.path)
		}
		if c.apiKey != "" {
			t.Errorf("%s reached the engine with x-api-key %q", c.path, c.apiKey)
		}
		if c.auth != "" {
			t.Errorf("%s reached the engine with Authorization %q", c.path, c.auth)
		}
		if c.path != []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/responses"}[i] {
			t.Errorf("request %d went to %s", i, c.path)
		}
	}
}

// Without x-api-key, or with a wrong one, the Anthropic routes are refused
// before anything is resolved, as the bearer path is.
func TestAnthropicAuthRefused(t *testing.T) {
	gw, calls := anthropicGateway(t)
	for _, key := range []string{"", "berth-wrong-key-0123456789"} {
		req, err := http.NewRequest("POST", gw.URL+"/v1/messages", strings.NewReader(`{"model":"sonnet-on-berth","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set("x-api-key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("x-api-key %q: status %d, want 401", key, resp.StatusCode)
		}
	}
	if n := len(calls()); n != 0 {
		t.Fatalf("the engine saw %d request(s) for a refused key", n)
	}
}
