package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/peter-trerotola/montitaur/internal/engine"
	"github.com/peter-trerotola/montitaur/internal/event"
)

// maxKeptEvents is how many of a run's most recent match events watch_result
// reports. A tool result is read by a model, so the stream is capped rather
// than accumulated without bound; the count in events_so_far still reflects
// everything the run produced.
const maxKeptEvents = 100

// sink is the event-stream writer handed to the run's encoder: it parses the
// NDJSON lines the encoder produces and keeps the match events among them.
//
// Reading the encoder's own output, rather than tapping the engine, is what
// makes redaction and payload truncation apply to what the tool returns
// exactly as they apply to what the CLI prints — the encoder has already done
// both by the time a line reaches here.
type sink struct {
	mu      sync.Mutex
	partial bytes.Buffer
	events  []event.Event
	total   int
}

func newSink() *sink { return &sink{} }

func (s *sink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rest := p
	for {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			s.partial.Write(rest)
			return len(p), nil
		}
		s.partial.Write(rest[:i])
		line := bytes.TrimSpace(s.partial.Bytes())
		s.partial.Reset()
		rest = rest[i+1:]

		if len(line) == 0 {
			continue
		}
		var ev event.Event
		if err := json.Unmarshal(line, &ev); err != nil {
			// A line the encoder wrote always parses; one that does
			// not is not worth failing a live run over.
			continue
		}
		if ev.Event != event.KindMatch {
			continue
		}
		s.total++
		s.events = append(s.events, ev)
		if len(s.events) > maxKeptEvents {
			s.events = s.events[len(s.events)-maxKeptEvents:]
		}
	}
}

// snapshot returns the kept match events and how many the run has produced in
// total, which may be larger.
func (s *sink) snapshot() ([]event.Event, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]event.Event, len(s.events))
	copy(out, s.events)
	return out, s.total
}

func (s *sink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// watch is one engine run started through watch_start.
type watch struct {
	id     string
	sink   *sink
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	finished bool
	res      engine.Result
	err      error
}

// finish records how the run ended and releases everyone waiting on it.
func (w *watch) finish(res engine.Result, err error) {
	w.mu.Lock()
	if w.finished {
		w.mu.Unlock()
		return
	}
	w.finished, w.res, w.err = true, res, err
	w.mu.Unlock()
	close(w.done)
}

func (w *watch) status() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.finished {
		return statusDone
	}
	return statusRunning
}

// outcome reports the finished run's exit code and reason. The engine already
// puts the failure in Result.Reason for everything it reports as an error, so
// a run that failed without one still says something useful.
func (w *watch) outcome() (int, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	reason := w.res.Reason
	if reason == "" && w.err != nil {
		reason = w.err.Error()
	}
	return w.res.ExitCode, reason
}

const (
	statusRunning = "running"
	statusDone    = "done"
)

// registry holds this session's watches. Ids are sequential so that a
// transcript of a session reads the same way twice.
type registry struct {
	mu      sync.Mutex
	n       int
	order   []string
	watches map[string]*watch
}

func newRegistry() *registry {
	return &registry{watches: map[string]*watch{}}
}

// add registers a new watch and returns it with its id assigned.
func (r *registry) add(sk *sink, cancel context.CancelFunc) *watch {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	w := &watch{
		id:     fmt.Sprintf("w%d", r.n),
		sink:   sk,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	r.watches[w.id] = w
	r.order = append(r.order, w.id)
	return w
}

func (r *registry) get(id string) (*watch, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.watches[id]
	return w, ok
}

// list returns every watch in the order it was started.
func (r *registry) list() []*watch {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*watch, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.watches[id])
	}
	return out
}

// cancelAll cancels every run, which is what a client disconnect means: the
// session that asked for the runs is gone, so nothing is left to report to.
func (r *registry) cancelAll() {
	for _, w := range r.list() {
		w.cancel()
	}
}
