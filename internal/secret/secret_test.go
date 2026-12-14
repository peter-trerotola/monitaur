package secret_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/peter-trerotola/montitaur/internal/secret"
)

// The keyring schemes are not exercised here: touching the OS keyring from a
// test would prompt the user on macOS and fail in CI containers. Only the
// schemes that resolve purely in-process are tested.

func TestResolveLiteral(t *testing.T) {
	got, err := secret.Default{}.Resolve("literal:hunter2")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != "hunter2" {
		t.Errorf("Resolve = %q, want hunter2", got)
	}
}

func TestResolveEnv(t *testing.T) {
	t.Setenv("MONTITAUR_TEST_TOKEN", "ghp_abc")
	got, err := secret.Default{}.Resolve("env:MONTITAUR_TEST_TOKEN")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != "ghp_abc" {
		t.Errorf("Resolve = %q", got)
	}
}

func TestBareReferenceMeansEnv(t *testing.T) {
	t.Setenv("MONTITAUR_TEST_TOKEN", "ghp_abc")
	got, err := secret.Default{}.Resolve("MONTITAUR_TEST_TOKEN")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != "ghp_abc" {
		t.Errorf("Resolve = %q", got)
	}
}

func TestMissingEnvIsNotFound(t *testing.T) {
	t.Setenv("MONTITAUR_TEST_ABSENT", "")
	for _, ref := range []string{"env:MONTITAUR_TEST_ABSENT", "env:MONTITAUR_NEVER_SET_AT_ALL"} {
		_, err := secret.Default{}.Resolve(ref)
		if !errors.Is(err, secret.ErrNotFound) {
			t.Errorf("Resolve(%q) = %v, want ErrNotFound", ref, err)
		}
	}
}

func TestUnknownSchemeIsAnError(t *testing.T) {
	_, err := secret.Default{}.Resolve("vault:prod/token")
	if err == nil {
		t.Fatal("Resolve must reject an unknown scheme")
	}
	if errors.Is(err, secret.ErrNotFound) {
		t.Error("an unknown scheme is a configuration error, not a missing value")
	}
	if !strings.Contains(err.Error(), "vault") {
		t.Errorf("error = %q, want it to name the offending scheme", err)
	}
}

func TestEmptyNameIsAnError(t *testing.T) {
	for _, ref := range []string{"", "env:", "literal:"} {
		if _, err := (secret.Default{}).Resolve(ref); err == nil {
			t.Errorf("Resolve(%q) succeeded, want an error", ref)
		}
	}
}

// TestResolverInterface keeps the frozen interface honest.
func TestResolverInterface(t *testing.T) {
	var r secret.Resolver = secret.Default{}
	if _, err := r.Resolve("literal:x"); err != nil {
		t.Errorf("Resolve: %v", err)
	}
}

func TestServiceName(t *testing.T) {
	if secret.Service != "montitaur" {
		t.Errorf("Service = %q, want montitaur: the keyring service name is user-visible", secret.Service)
	}
}
