package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/peter-trerotola/monitaur/internal/control"
	"github.com/peter-trerotola/monitaur/internal/engine"
	"github.com/peter-trerotola/monitaur/internal/event/state"
)

// stateDirOf returns the directory a run's state file lives in, which is also
// where its control socket and run record live.
func stateDirOf(st *state.Store) string {
	if st == nil {
		return ""
	}
	return filepath.Dir(st.Path())
}

// controlReplyWait bounds how long the socket bridge waits for the engine's
// main loop to answer one control request.
const controlReplyWait = 5 * time.Second

// superviseRun makes a run with a run id controllable from another terminal:
// it records the exact invocation into the state directory (what `resume`
// re-arms) and binds the run's control socket (what `poke` and `ps` speak
// to), bridging socket requests into the engine's control channel.
//
// The socket is the ONLY control path into the run. Nothing a source observes
// can reach this channel: payloads are data, and control arrives exclusively
// from a same-uid process on this machine via a 0600 unix socket.
//
// The returned function tears supervision down; call it once the run is over.
func superviseRun(ctx context.Context, runID string, opts *engine.Options) (func(), error) {
	dir, err := state.DefaultDir()
	if err != nil {
		return nil, err
	}

	rf := control.RunFile{
		RunID:     runID,
		Argv:      os.Args,
		StartedAt: time.Now().UTC(),
		PID:       os.Getpid(),
	}
	if wd, err := os.Getwd(); err == nil {
		rf.Dir = wd
	}
	if len(opts.Conditions) > 0 {
		id := opts.Conditions[0].Source.Identity()
		rf.Target = id
		if kind, _, ok := strings.Cut(id, ":"); ok {
			rf.Source = kind
		}
	}
	if err := control.WriteRunFile(dir, rf); err != nil {
		return nil, err
	}

	ctl := make(chan engine.ControlRequest)
	done := make(chan struct{})

	srv, err := control.Listen(dir, runID, func(req control.Request) control.Response {
		return bridge(ctx, ctl, done, req)
	})
	if err != nil {
		return nil, err
	}
	opts.Control = ctl

	return func() {
		close(done)
		srv.Close()
	}, nil
}

// bridge forwards one socket request into the engine's control channel and
// waits for the answer. A run that is shutting down, or wedged past
// [controlReplyWait], answers honestly instead of hanging the client.
func bridge(ctx context.Context, ctl chan engine.ControlRequest, done <-chan struct{}, req control.Request) control.Response {
	reply := make(chan engine.ControlReply, 1)
	creq := engine.ControlRequest{
		Op:        string(req.Op),
		Condition: req.Condition,
		Payload:   []byte(req.Payload),
		Reply:     reply,
	}
	timer := time.NewTimer(controlReplyWait)
	defer timer.Stop()

	select {
	case ctl <- creq:
	case <-done:
		return control.Response{OK: false, Message: "the run is shutting down"}
	case <-ctx.Done():
		return control.Response{OK: false, Message: "the run is shutting down"}
	case <-timer.C:
		return control.Response{OK: false, Message: "the run did not accept the request in time"}
	}
	select {
	case r := <-reply:
		return control.Response{OK: r.OK, Message: r.Message, Data: r.Data}
	case <-done:
		// The engine may have answered just before shutting down; that
		// answer is the true one.
		select {
		case r := <-reply:
			return control.Response{OK: r.OK, Message: r.Message, Data: r.Data}
		default:
		}
		return control.Response{OK: false, Message: "the run stopped before answering"}
	case <-timer.C:
		return control.Response{OK: false, Message: "the run did not answer in time"}
	}
}

// printResult writes one NDJSON line describing a supervision command's
// outcome. The line carries the standard event discriminator and timestamp so
// it can share a stream with a run's own events without breaking a consumer.
func printResult(cmdOut func(string), kind string, fields map[string]any) error {
	out := map[string]any{
		"event": kind,
		"ts":    nowUTC().Format(time.RFC3339Nano),
	}
	for k, v := range fields {
		out[k] = v
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("encode %s result: %w", kind, err)
	}
	cmdOut(string(raw))
	return nil
}
