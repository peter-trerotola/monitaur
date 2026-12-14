// Package secret resolves the credentials sources need — API tokens, webhook
// signing keys — without those values ever reaching a log line.
//
// A [Resolver] maps a reference such as "env:GITHUB_TOKEN" or
// "keyring:github" to its value. Callers register every resolved value with
// the event redactor, so that if a secret is echoed back by a remote service
// it is replaced before it is printed.
package secret

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/zalando/go-keyring"
)

// ErrNotFound means the reference was well-formed but no value is stored for
// it.
var ErrNotFound = errors.New("secret not found")

// Resolver turns a secret reference into its value.
//
// Implementations must not log, print, or otherwise emit the value.
type Resolver interface {
	// Resolve returns the value for ref, or an error wrapping
	// [ErrNotFound] if there is none.
	Resolve(ref string) (string, error)
}

// Service is the keyring service name montitaur stores secrets under.
const Service = "montitaur"

// Default resolves references by scheme:
//
//	env:NAME       the NAME environment variable
//	keyring:NAME   the NAME entry in the OS keyring, under [Service]
//	literal:VALUE  VALUE itself, for tests and throwaway invocations
//
// A reference with no scheme is treated as env:.
type Default struct{}

// Resolve implements [Resolver].
func (Default) Resolve(ref string) (string, error) {
	scheme, name, ok := strings.Cut(ref, ":")
	if !ok {
		scheme, name = "env", ref
	}
	if name == "" {
		return "", fmt.Errorf("secret reference %q has no name", ref)
	}

	switch scheme {
	case "literal":
		return name, nil
	case "env":
		v, found := os.LookupEnv(name)
		if !found || v == "" {
			return "", fmt.Errorf("env %s: %w", name, ErrNotFound)
		}
		return v, nil
	case "keyring":
		v, err := keyring.Get(Service, name)
		if errors.Is(err, keyring.ErrNotFound) {
			return "", fmt.Errorf("keyring %s: %w", name, ErrNotFound)
		}
		if err != nil {
			return "", fmt.Errorf("keyring %s: %w", name, err)
		}
		return v, nil
	default:
		return "", fmt.Errorf("unknown secret scheme %q in %q", scheme, ref)
	}
}

// Set stores value in the OS keyring under [Service] and name.
func Set(name, value string) error {
	if err := keyring.Set(Service, name, value); err != nil {
		return fmt.Errorf("keyring set %s: %w", name, err)
	}
	return nil
}

// Delete removes name from the OS keyring. A missing entry is not an error.
func Delete(name string) error {
	err := keyring.Delete(Service, name)
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("keyring delete %s: %w", name, err)
	}
	return nil
}
