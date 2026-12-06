// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package insights

import (
	"sort"
	"time"

	"github.com/T-Crypt/berth/internal/proto"
)

// The model health check reads the request log and names the models whose
// requests mostly failed. The node raises one alert per model and clears it
// when the model recovers.
const (
	DefaultFailureWindow      = 10 * time.Minute
	DefaultFailureMinRequests = 20
	DefaultFailureRate        = 0.5
)

// ModelFailure is one model over the failure threshold in the window:
// Failed of Total requests answered with HTTP 5xx.
type ModelFailure struct {
	Model  string
	Failed int
	Total  int
}

// FailingModels returns the models in reqs whose 5xx rate over the window
// ending at now is above rate, with at least minRequests requests in that
// window. A failure is an HTTP status of 500 or more. The result is sorted
// by model name, so callers and tests see one order.
func FailingModels(reqs []proto.Request, now time.Time, window time.Duration,
	minRequests int, rate float64) []ModelFailure {
	type tally struct{ failed, total int }
	by := map[string]*tally{}
	for _, q := range reqs {
		if q.Model == "" || now.Sub(q.T) > window {
			continue
		}
		t := by[q.Model]
		if t == nil {
			t = &tally{}
			by[q.Model] = t
		}
		t.total++
		if q.Status >= 500 {
			t.failed++
		}
	}
	out := []ModelFailure{}
	for model, t := range by {
		if t.total < minRequests {
			continue
		}
		if float64(t.failed)/float64(t.total) <= rate {
			continue
		}
		out = append(out, ModelFailure{Model: model, Failed: t.failed, Total: t.total})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}
