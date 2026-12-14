package source_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/source"
)

func TestFatalErrorWrapsAndUnwraps(t *testing.T) {
	cause := errors.New("401 unauthorized")
	err := source.Fatal(cause)

	if !source.IsFatal(err) {
		t.Error("IsFatal must recognise a FatalError")
	}
	if !errors.Is(err, cause) {
		t.Error("errors.Is must see through the wrapper to the cause")
	}
	if got := err.Error(); got != "fatal source error: 401 unauthorized" {
		t.Errorf("Error = %q", got)
	}

	var fe *source.FatalError
	if !errors.As(err, &fe) {
		t.Fatal("errors.As must extract a *FatalError")
	}
	if !errors.Is(fe.Err, cause) {
		t.Errorf("Err = %v, want the original cause", fe.Err)
	}
}

func TestFatalOfNilIsNil(t *testing.T) {
	if err := source.Fatal(nil); err != nil {
		t.Errorf("Fatal(nil) = %v, want nil", err)
	}
}

func TestIsFatalFindsNestedFatalErrors(t *testing.T) {
	// A fatal error stays fatal through further wrapping, which is what
	// lets a source add context without changing the engine's verdict.
	err := fmt.Errorf("polling %s: %w", "https://example.com",
		source.Fatal(errors.New("no such host")))
	if !source.IsFatal(err) {
		t.Error("IsFatal must find a FatalError inside a wrapped chain")
	}
}

func TestIsFatalRejectsOrdinaryErrors(t *testing.T) {
	for _, err := range []error{
		nil,
		errors.New("connection refused"),
		fmt.Errorf("wrapped: %w", errors.New("i/o timeout")),
		context.Canceled,
	} {
		if source.IsFatal(err) {
			t.Errorf("IsFatal(%v) = true, want false: ordinary errors are retryable", err)
		}
	}
}

func TestNilFatalErrorIsSafe(t *testing.T) {
	var fe *source.FatalError
	if got := fe.Error(); got != "fatal source error" {
		t.Errorf("Error on a nil receiver = %q", got)
	}
	if got := fe.Unwrap(); got != nil {
		t.Errorf("Unwrap on a nil receiver = %v, want nil", got)
	}
}

// staticSource is the minimal conforming implementation, present to keep the
// interface honest: if the frozen signature changes, this stops compiling.
type staticSource struct{ id string }

func (s staticSource) Identity() string { return s.id }

func (s staticSource) Run(ctx context.Context, out chan<- source.Observation) error {
	select {
	case out <- source.Observation{Source: "static", Target: s.id, At: time.Now()}:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

var _ source.Source = staticSource{}

func TestSourceInterfaceRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	src := staticSource{id: "example"}
	if src.Identity() != "example" {
		t.Errorf("Identity = %q", src.Identity())
	}

	out := make(chan source.Observation, 1)
	if err := src.Run(ctx, out); err != nil {
		t.Fatalf("Run: %v", err)
	}
	obs := <-out
	if obs.Source != "static" || obs.Target != "example" {
		t.Errorf("observation = %+v", obs)
	}
	if obs.At.IsZero() {
		t.Error("observations must be timestamped")
	}
}

func TestSourceRunHonoursContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// An unbuffered channel nobody reads: the only way out is the context.
	err := staticSource{id: "example"}.Run(ctx, make(chan source.Observation))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
}
