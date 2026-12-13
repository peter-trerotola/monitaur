package engine_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/engine"
	"github.com/peter-trerotola/monitaurus/internal/event"
	"github.com/peter-trerotola/monitaurus/internal/event/state"
	"github.com/peter-trerotola/monitaurus/internal/match"
	"github.com/peter-trerotola/monitaurus/internal/source"
	"github.com/peter-trerotola/monitaurus/internal/testkit"
)

// controlDeadline bounds every wait in these tests. The engine answers a
// control request from its main loop, so anything near this long is a hang.
const controlDeadline = 10 * time.Second

// kickableSource is a ScriptedSource that also accepts an immediate-poll
// request, the way every polling source does via the embedded Kicker.
type kickableSource struct {
	testkit.ScriptedSource
	source.Kicker
}

// startControlled runs the engine with a control channel in the background.
func startControlled(t *testing.T, opts engine.Options) (chan engine.ControlRequest, *syncBuffer, func() (engine.Result, error)) {
	t.Helper()
	ctl := make(chan engine.ControlRequest)
	opts.Control = ctl
	var buf syncBuffer
	if opts.Encoder == nil {
		opts.Encoder = event.NewEncoder(&buf, &buf)
	}

	ctx, cancel := context.WithTimeout(context.Background(), controlDeadline)
	type outcome struct {
		res engine.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := engine.Run(ctx, opts)
		done <- outcome{res, err}
	}()
	t.Cleanup(cancel)
	return ctl, &buf, func() (engine.Result, error) {
		o := <-done
		return o.res, o.err
	}
}

// send delivers one control request and returns the engine's reply.
func send(t *testing.T, ctl chan engine.ControlRequest, req engine.ControlRequest) engine.ControlReply {
	t.Helper()
	reply := make(chan engine.ControlReply, 1)
	req.Reply = reply
	select {
	case ctl <- req:
	case <-time.After(controlDeadline):
		t.Fatal("the engine never accepted the control request")
	}
	select {
	case r := <-reply:
		return r
	case <-time.After(controlDeadline):
		t.Fatal("the engine never answered the control request")
	}
	return engine.ControlReply{}
}

func TestControlStopExitsResumable(t *testing.T) {
	t.Parallel()
	src := &testkit.ScriptedSource{Name: "quiet"}
	ctl, _, wait := startControlled(t, engine.Options{
		Conditions: []engine.Condition{{Name: "c", Source: src}},
	})

	r := send(t, ctl, engine.ControlRequest{Op: "stop"})
	if !r.OK {
		t.Fatalf("stop reply = %+v, want OK", r)
	}
	res, err := wait()
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitResumableTimeout {
		t.Errorf("exit code = %d, want %d", res.ExitCode, engine.ExitResumableTimeout)
	}
	if !strings.Contains(res.Reason, "stopped by poke") {
		t.Errorf("reason = %q, want it to say the stop was poked", res.Reason)
	}
}

func TestControlStatusDescribesTheRun(t *testing.T) {
	t.Parallel()
	src := &testkit.ScriptedSource{Name: "quiet"}
	ctl, _, wait := startControlled(t, engine.Options{
		Conditions: []engine.Condition{{Name: "health", Source: src}},
	})

	r := send(t, ctl, engine.ControlRequest{Op: "status"})
	if !r.OK {
		t.Fatalf("status reply = %+v, want OK", r)
	}
	if r.Data["state"] != "waiting" || r.Data["conditions"] != "health" {
		t.Errorf("status data = %v", r.Data)
	}
	send(t, ctl, engine.ControlRequest{Op: "stop"})
	_, _ = wait()
}

func TestControlCheckKicksPollingSources(t *testing.T) {
	t.Parallel()
	src := &kickableSource{ScriptedSource: testkit.ScriptedSource{Name: "poller"}}
	ctl, _, wait := startControlled(t, engine.Options{
		Conditions: []engine.Condition{{Name: "c", Source: src}},
	})

	r := send(t, ctl, engine.ControlRequest{Op: "check"})
	if !r.OK || r.Data["polled"] != 1 {
		t.Errorf("check reply = %+v, want polled=1", r)
	}
	select {
	case <-src.Kicked():
	default:
		t.Error("check did not deliver a kick to the source")
	}
	send(t, ctl, engine.ControlRequest{Op: "stop"})
	_, _ = wait()
}

func TestControlCheckSaysSoWhenNothingPolls(t *testing.T) {
	t.Parallel()
	src := &testkit.ScriptedSource{Name: "push-only"}
	ctl, _, wait := startControlled(t, engine.Options{
		Conditions: []engine.Condition{{Name: "c", Source: src}},
	})

	if r := send(t, ctl, engine.ControlRequest{Op: "check"}); r.OK {
		t.Errorf("check on a push-only run = %+v, want a refusal", r)
	}
	send(t, ctl, engine.ControlRequest{Op: "stop"})
	_, _ = wait()
}

func TestControlInjectEmitsASyntheticMatch(t *testing.T) {
	t.Parallel()
	matchers, err := match.CompileAll([]match.Spec{{Kind: match.KindJQ, Pattern: `.state == "done"`}})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	src := &testkit.ScriptedSource{Name: "quiet"}
	ctl, buf, wait := startControlled(t, engine.Options{
		Conditions:     []engine.Condition{{Name: "deploy", Source: src, Matchers: matchers}},
		IncludePayload: true,
	})

	// A payload the matchers decline is reported as such, and nothing is
	// emitted.
	r := send(t, ctl, engine.ControlRequest{Op: "inject", Payload: []byte(`{"state":"running"}`)})
	if !r.OK || r.Data["matched"] != false {
		t.Errorf("declined inject reply = %+v, want OK with matched=false", r)
	}

	r = send(t, ctl, engine.ControlRequest{Op: "inject", Payload: []byte(`{"state":"done"}`)})
	if !r.OK || r.Data["matched"] != true {
		t.Fatalf("inject reply = %+v, want matched=true", r)
	}

	send(t, ctl, engine.ControlRequest{Op: "stop"})
	res, err := wait()
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The injection is excluded from the run's arithmetic: it neither
	// counted as a match nor satisfied the wait.
	if res.ExitCode != engine.ExitResumableTimeout || res.Matches != 0 {
		t.Errorf("result = %+v; a synthetic match must not satisfy or count", res)
	}

	var matchLine map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("output line is not JSON: %v\n%s", err, line)
		}
		if ev["event"] == "match" {
			matchLine = ev
		}
	}
	if matchLine == nil {
		t.Fatalf("no match event in output:\n%s", buf.String())
	}
	if matchLine["synthetic"] != true {
		t.Errorf("match = %v, want synthetic:true", matchLine)
	}
	if matchLine["source"] != "poke" {
		t.Errorf("match.source = %v, want poke", matchLine["source"])
	}
	if matchLine["seq"] != nil {
		t.Errorf("a synthetic match must not consume a sequence number, got %v", matchLine["seq"])
	}
}

func TestControlInjectRefusals(t *testing.T) {
	t.Parallel()
	src := &testkit.ScriptedSource{Name: "quiet"}
	ctl, _, wait := startControlled(t, engine.Options{
		Conditions: []engine.Condition{{Name: "only", Source: src}},
	})

	if r := send(t, ctl, engine.ControlRequest{Op: "inject", Payload: []byte(`not json`)}); r.OK {
		t.Errorf("a non-JSON inject must be refused, got %+v", r)
	}
	if r := send(t, ctl, engine.ControlRequest{Op: "inject", Condition: "nope", Payload: []byte(`{}`)}); r.OK {
		t.Errorf("an inject naming an unknown condition must be refused, got %+v", r)
	}
	if r := send(t, ctl, engine.ControlRequest{Op: "warp"}); r.OK {
		t.Errorf("an unknown op must be refused, got %+v", r)
	}
	send(t, ctl, engine.ControlRequest{Op: "stop"})
	_, _ = wait()
}

func TestControlResetForgetsTheCursor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := state.Open(dir, "reset-run")
	if err != nil {
		t.Fatalf("open state: %v", err)
	}

	obs := source.Observation{Source: "s", Target: "t", Body: []byte(`{"id":1}`)}
	src := &testkit.ScriptedSource{Name: "s", Emit: []source.Observation{obs}}
	ctl, _, wait := startControlled(t, engine.Options{
		Conditions: []engine.Condition{{
			Name:   "items",
			Source: src,
			Stream: engine.Stream{Emit: engine.EmitNew},
		}},
		State: st,
	})

	// The first poll baselines, which persists a cursor. Watch the file on
	// disk rather than the live store: the store belongs to the engine.
	waitForBaseline(t, dir, "reset-run", true)

	r := send(t, ctl, engine.ControlRequest{Op: "reset"})
	if !r.OK || r.Data["reset"] != 1 {
		t.Fatalf("reset reply = %+v, want reset=1", r)
	}
	waitForBaseline(t, dir, "reset-run", false)

	send(t, ctl, engine.ControlRequest{Op: "stop"})
	_, _ = wait()
}

// waitForBaseline polls the state file until the condition's baselined flag
// has the wanted value.
func waitForBaseline(t *testing.T, dir, runID string, want bool) {
	t.Helper()
	deadline := time.Now().Add(controlDeadline)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(dir + string(os.PathSeparator) + runID + ".json")
		if err == nil {
			var st struct {
				Cursors map[string]struct {
					Baselined bool `json:"baselined"`
				} `json:"cursors"`
			}
			if json.Unmarshal(raw, &st) == nil {
				if c, ok := st.Cursors["items"]; ok && c.Baselined == want {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the state file never reached baselined=%v", want)
}
