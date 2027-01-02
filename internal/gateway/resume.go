// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

// A parked engine answers its model list while the weights sit in RAM,
// so the gateway resumes before it probes: vLLM would otherwise see a
// request proxied to a sleeping engine. The resume queues the lease at
// its own priority; the runner wakes the engine and berthd pushes
// lease.resumed when the probe answers again. Until that event the
// gateway waits, with the same keep-alive a cold start gets.

package gateway

import (
	"context"
	"errors"
	"fmt"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/server"
)

// errNotParked tells the caller the engine has nothing parked, and the
// start runs as today.
var errNotParked = errors.New("engine is not parked")

// parks reports whether the engine's entry can park: park = "hook", the
// checkpoint park that moves the engine's memory into RAM behind its front,
// or the keep_comfyui_up alias for a ComfyUI with a drain URL.
func parks(e *config.Engine) bool {
	return e.Park == "hook" || e.Park == "checkpoint" || (e.KeepComfyUI && e.DrainComfyUI != "")
}

// resume puts a parked engine's lease back in the queue and waits for
// the runner's wake. Not parked is not an error: the caller starts the
// engine the usual way.
func (g *Gateway) resume(ctx context.Context, e *config.Engine, switched bool) error {
	st := g.nodeStatus()
	if st == nil {
		return errNotParked // berthd is not answering; nothing is parked
	}
	since := st.LastEvent
	conn, raw, err := server.Dial(g.Socket)
	if err != nil {
		return err
	}
	defer raw.Close()
	if err := conn.Send(proto.Msg{Op: proto.OpResume, Engine: e.Name, Switched: switched}); err != nil {
		return err
	}
	m, err := conn.Recv()
	if err != nil {
		return err
	}
	switch {
	case m.Op == proto.OpRefused:
		return errNotParked
	case m.Op != proto.OpGranted:
		return fmt.Errorf("berthd answered the resume with op %q", m.Op)
	}
	return g.waitForWake(ctx, e.Name, since)
}

// waitForWake watches the event stream until lease.resumed names the
// engine: the wake is what the gateway waits for, never the model list
// the engine answers while parked.
func (g *Gateway) waitForWake(ctx context.Context, engine string, since uint64) error {
	wctx, cancel := context.WithTimeout(ctx, g.ready())
	defer cancel()
	conn, raw, err := server.Dial(g.Socket)
	if err != nil {
		return err
	}
	defer raw.Close()
	// Recv blocks until berthd has an event, which a quiet node may not
	// have for hours: the end of the wait closes the connection.
	defer context.AfterFunc(wctx, func() { raw.Close() })()
	if err := conn.Send(proto.Msg{Op: proto.OpEvents, Since: since, Watch: true}); err != nil {
		return err
	}
	for {
		m, err := conn.Recv()
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case wctx.Err() != nil:
			return &startError{code: "not_ready",
				msg: fmt.Sprintf("%s is still waking after %s", engine, g.ready())}
		case err != nil:
			return err
		}
		if m.Op == proto.OpEvent && m.Event != nil &&
			m.Event.Kind == proto.EvResumed && m.Event.Engine == engine {
			return nil
		}
	}
}

// switchQueued tells berthd a person switched to e. A refusal means
// there is no queued lease. The run may still be on its way to the queue.
func (g *Gateway) switchQueued(e *config.Engine) (noWaiter bool) {
	conn, raw, err := server.Dial(g.Socket)
	if err != nil {
		return false
	}
	defer raw.Close()
	if conn.Send(proto.Msg{Op: proto.OpSwitch, Engine: e.Name}) != nil {
		return false
	}
	m, err := conn.Recv()
	return err == nil && m.Op == proto.OpRefused
}
