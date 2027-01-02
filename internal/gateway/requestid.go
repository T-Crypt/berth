// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
)

// requestIDHeader names one request to the client, in the gateway's log
// lines and to the engine.
const requestIDHeader = "X-Request-ID"

// safeRequestID is an inbound ID the gateway keeps. Anything longer, or with
// a character that could forge a log line, is replaced.
var safeRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

type requestIDKey struct{}

// withRequestID gives every request one ID: the client's own when it is
// safe, else a new one. It sits outside every guard, so a refusal has one.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		in := r.Header.Values(requestIDHeader)
		id := ""
		if len(in) == 1 && safeRequestID.MatchString(in[0]) {
			id = in[0]
		} else {
			id = rand.Text()
		}
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))
		r.Header.Set(requestIDHeader, id) // the proxied request carries it on
		w.Header().Set(requestIDHeader, id)
		next.ServeHTTP(w, r)
	})
}

// requestID is the ID of the client request behind ctx, "" for the
// gateway's own work.
func requestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// logFor is the log for work done for the request behind ctx.
func (g *Gateway) logFor(ctx context.Context) *slog.Logger {
	if id := requestID(ctx); id != "" {
		return g.log().With("request_id", id)
	}
	return g.log()
}

// proxyTo is the reverse proxy for one request. It streams, logs under the
// request's ID, and answers with the gateway's ID in place of the upstream's.
// The ID is set again on w because ReverseProxy clears the headers after it
// relays a 1xx response.
func (g *Gateway) proxyTo(u *url.URL, w http.ResponseWriter, r *http.Request) *httputil.ReverseProxy {
	id := requestID(r.Context())
	log := g.logFor(r.Context())
	anthropic := anthropicPath(r.URL.Path)
	p := httputil.NewSingleHostReverseProxy(u)
	p.FlushInterval = -1 // stream tokens as the engine sends them
	p.ErrorLog = slog.NewLogLogger(log.Handler(), slog.LevelWarn)
	p.ModifyResponse = func(resp *http.Response) error {
		resp.Header.Del(requestIDHeader)
		w.Header().Set(requestIDHeader, id)
		return nil
	}
	p.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		log.Warn("gateway proxy failed", "upstream", u.Host, "err", err)
		w.Header().Set(requestIDHeader, id)
		apiErrorFor(w, http.StatusBadGateway, "engine_unreachable", fmt.Sprintf("the engine at %s did not answer: %v", u.Host, err), anthropic)
	}
	return p
}
