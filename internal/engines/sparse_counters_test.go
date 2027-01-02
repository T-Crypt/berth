// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package engines

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/config"
)

func TestLlamaSwapMissingCounters(t *testing.T) {
	for _, gap := range []string{"both", "decode", "prefill"} {
		t.Run(gap, func(t *testing.T) {
			var step atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(step.Load())
				switch r.URL.Path {
				case "/running":
					fmt.Fprintf(w, `{"running":[{"model":"orchard","state":"ready","proxy":"http://%s/a"}]}`, r.Host)
				case "/a/metrics":
					fmt.Fprintln(w, "llamacpp:requests_processing 1")
					// A missing series returns unchanged. The other phase
					// continues working. Both are frozen on poll four.
					progress := func(phase string) int {
						if gap == "both" || gap == phase {
							return []int{0, 1, 1, 1, 1, 2}[i]
						}
						return []int{0, 1, 2, 3, 3, 4}[i]
					}
					if i != 2 || gap == "prefill" {
						p := progress("decode")
						fmt.Fprintf(w, "llamacpp:tokens_predicted_total %d\nllamacpp:tokens_predicted_seconds_total %d\n", 1000+40*p, 20+p)
					}
					if i != 2 || gap == "decode" {
						p := progress("prefill")
						fmt.Fprintf(w, "llamacpp:prompt_tokens_total %d\nllamacpp:prompt_seconds_total %d\n", 500+20*p, 10+p)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			w := &Watcher{Engines: []config.Engine{{Name: "local", Type: "llama-swap", URL: srv.URL}}}
			for i := range 6 {
				step.Store(int32(i))
				w.Poll(t.Context())
				got := w.Snapshot()[0]
				if !got.Up || !got.MetricsReported || !got.Metrics.InFlightReported || got.Metrics.Processing != 1 {
					t.Fatalf("poll %d: busy report lost: %+v", i, got)
				}
				wantDecode, wantPrefill := 40.0, 20.0
				if i == 0 || (i >= 2 && i <= 4 && gap != "prefill") {
					wantDecode = 0
				}
				if i == 0 || (i >= 2 && i <= 4 && gap != "decode") {
					wantPrefill = 0
				}
				if got.DecodeTPS != wantDecode || got.PrefillTPS != wantPrefill {
					t.Errorf("poll %d: decode/prefill %g/%g, want %g/%g", i, got.DecodeTPS, got.PrefillTPS, wantDecode, wantPrefill)
				}
			}
			want := 80.0
			if gap == "prefill" {
				want = 160
			}
			got := w.Insights(time.Now())
			if got == nil || len(got.Leaderboard) != 1 {
				t.Fatalf("expected a single model on the leaderboard")
			}
			if n := got.Leaderboard[0].Output; n != want {
				t.Errorf("generated tokens = %g, want %g", n, want)
			}
		})
	}
}
