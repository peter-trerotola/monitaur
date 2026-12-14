package secret_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/peter-trerotola/montitaur/internal/event"
	"github.com/peter-trerotola/montitaur/internal/secret"
	"github.com/zalando/go-keyring"
)

// fakeKeyring stands in for the OS keychain, which is absent on a headless CI
// machine and would prompt a human on macOS.
type fakeKeyring struct {
	entries map[string]string
	err     error
}

func (f fakeKeyring) Get(service, key string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	v, ok := f.entries[service+"/"+key]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return v, nil
}

func TestStoreResolveEnv(t *testing.T) {
	t.Setenv("MONTITAUR_REF_TOKEN", "ghp_fromenv")
	s := secret.NewStore(nil)
	got, err := s.Resolve("env:MONTITAUR_REF_TOKEN")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "ghp_fromenv" || got.Name != "MONTITAUR_REF_TOKEN" {
		t.Errorf("Resolve = %+v", got)
	}
	if got.Ref() != "env:MONTITAUR_REF_TOKEN" {
		t.Errorf("Ref = %q", got.Ref())
	}
	if got.Warning != nil {
		t.Errorf("unexpected warning %v", got.Warning)
	}
}

func TestStoreDefaultSchemeIsEnv(t *testing.T) {
	t.Setenv("MONTITAUR_REF_TOKEN", "bare")
	got, err := secret.NewStore(nil).Resolve("MONTITAUR_REF_TOKEN")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "bare" {
		t.Errorf("Resolve = %q, want bare", got.Value)
	}
}

func TestStoreMissingEnvIsNotFound(t *testing.T) {
	_, err := secret.NewStore(nil).Resolve("env:MONTITAUR_REF_NEVER_SET")
	if !errors.Is(err, secret.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestStoreUnknownScheme(t *testing.T) {
	_, err := secret.NewStore(nil).Resolve("vault:prod/token")
	if err == nil || errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("err = %v, want a configuration error", err)
	}
	if !strings.Contains(err.Error(), "vault") {
		t.Errorf("err = %q, want it to name the scheme", err)
	}
}

func TestStoreResolveFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	if err := os.WriteFile(path, []byte("  s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := secret.NewStore(nil).Resolve("file:" + path)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "s3cret" {
		t.Errorf("Resolve = %q, want the trimmed contents", got.Value)
	}
	if got.Warning != nil {
		t.Errorf("mode 600 must not warn, got %v", got.Warning)
	}
}

func TestStoreResolveFileMissing(t *testing.T) {
	_, err := secret.NewStore(nil).Resolve("file:" + filepath.Join(t.TempDir(), "absent"))
	if !errors.Is(err, secret.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestStoreFileWorldReadableWarns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix mode bits")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "loose")
	if err := os.WriteFile(path, []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	s := secret.NewStore(nil)
	got, err := s.Resolve("file:" + path)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "s3cret" {
		t.Errorf("a loose file is still usable, got %q", got.Value)
	}
	if got.Warning == nil {
		t.Fatal("a world-readable credential file must warn")
	}
	if !strings.Contains(got.Warning.Detail, "world-readable") {
		t.Errorf("Detail = %q", got.Warning.Detail)
	}
	if got.Warning.Ref != "file:"+path {
		t.Errorf("Ref = %q", got.Warning.Ref)
	}
	if w := s.Warnings(); len(w) != 1 {
		t.Errorf("Warnings() = %d, want 1", len(w))
	}
}

func TestStoreFileGroupReadableWarns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix mode bits")
	}
	path := filepath.Join(t.TempDir(), "grouped")
	if err := os.WriteFile(path, []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	got, err := secret.NewStore(nil).Resolve("file:" + path)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Warning == nil || !strings.Contains(got.Warning.Detail, "group-readable") {
		t.Errorf("Warning = %v, want a group-readable complaint", got.Warning)
	}
}

func TestStoreFileExpandsTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Skip("HOME is not the home directory on windows")
	}
	if err := os.WriteFile(filepath.Join(home, ".tok"), []byte("tilde"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := secret.NewStore(nil).Resolve("file:~/.tok")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "tilde" {
		t.Errorf("Resolve = %q, want tilde", got.Value)
	}
}

func TestStoreResolveCmd(t *testing.T) {
	got, err := secret.NewStore(nil).Resolve("cmd:echo from-cmd")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "from-cmd" {
		t.Errorf("Resolve = %q, want the trimmed stdout", got.Value)
	}
}

func TestStoreCmdNonZeroExitIsAnError(t *testing.T) {
	_, err := secret.NewStore(nil).Resolve("cmd:echo nope >&2; exit 3")
	if err == nil {
		t.Fatal("a failing command must be an error")
	}
	if !strings.Contains(err.Error(), "exit 3") {
		t.Errorf("err = %q, want the exit status", err)
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Errorf("err = %q, want stderr included for diagnosis", err)
	}
}

func TestStoreCmdEmptyOutputIsNotFound(t *testing.T) {
	_, err := secret.NewStore(nil).Resolve("cmd:true")
	if !errors.Is(err, secret.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

// shellPath makes a path safe to paste into a shell command line: the `cmd:`
// resolver runs through a POSIX shell, which eats the backslashes of a
// Windows path as escapes.
func shellPath(p string) string { return filepath.ToSlash(p) }

func TestReresolvePicksUpRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rotating")
	if err := os.WriteFile(path, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := secret.NewStore(nil).Resolve("cmd:cat " + shellPath(path))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "v1" {
		t.Fatalf("Resolve = %q", got.Value)
	}
	if err := os.WriteFile(path, []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := got.Reresolve()
	if err != nil {
		t.Fatalf("Reresolve: %v", err)
	}
	if again.Value != "v2" {
		t.Errorf("Reresolve = %q, want the rotated value v2", again.Value)
	}
	if again.Ref() != got.Ref() {
		t.Errorf("Reresolve lost the ref: %q", again.Ref())
	}
}

func TestReresolveWithoutStoreIsAnError(t *testing.T) {
	var zero secret.Resolved
	if _, err := zero.Reresolve(); err == nil {
		t.Error("a Resolved not produced by a Store cannot be re-resolved")
	}
}

func TestStoreResolveKeychain(t *testing.T) {
	s := secret.NewStore(nil)
	s.Keyring = fakeKeyring{entries: map[string]string{"github/token": "kc"}}
	got, err := s.Resolve("keychain:github/token")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "kc" || got.Name != "github/token" {
		t.Errorf("Resolve = %+v", got)
	}
}

func TestStoreKeychainDefaultService(t *testing.T) {
	s := secret.NewStore(nil)
	s.Keyring = fakeKeyring{entries: map[string]string{secret.Service + "/solo": "kc"}}
	got, err := s.Resolve("keychain:solo")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "kc" {
		t.Errorf("a bare key must fall back to the %s service, got %+v", secret.Service, got)
	}
}

func TestStoreKeychainMissingIsNotFound(t *testing.T) {
	s := secret.NewStore(nil)
	s.Keyring = fakeKeyring{entries: map[string]string{}}
	if _, err := s.Resolve("keychain:github/token"); !errors.Is(err, secret.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestStoreKeychainUnsupportedPlatform(t *testing.T) {
	s := secret.NewStore(nil)
	s.Keyring = fakeKeyring{err: keyring.ErrUnsupportedPlatform}
	_, err := s.Resolve("keychain:github/token")
	if err == nil {
		t.Fatal("want an error")
	}
	if errors.Is(err, secret.ErrNotFound) {
		t.Error("an unsupported platform is not a missing value")
	}
	if !strings.Contains(err.Error(), "keychain") || !strings.Contains(err.Error(), "env:") {
		t.Errorf("err = %q, want it to name the problem and the alternatives", err)
	}
}

func TestStoreKeyringSchemeIsAnAlias(t *testing.T) {
	s := secret.NewStore(nil)
	s.Keyring = fakeKeyring{entries: map[string]string{"github/token": "kc"}}
	got, err := s.Resolve("keyring:github/token")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "kc" {
		t.Errorf("Resolve = %q", got.Value)
	}
}

func TestStoreStdinIsSingleUse(t *testing.T) {
	s := secret.NewStore(strings.NewReader("piped-secret\n"))
	got, err := s.Resolve("stdin:")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Value != "piped-secret" {
		t.Errorf("Resolve = %q", got.Value)
	}
	if _, err := s.Resolve("stdin:"); !errors.Is(err, secret.ErrStdinConsumed) {
		t.Errorf("second stdin ref err = %v, want ErrStdinConsumed", err)
	}
}

func TestStoreStdinWithoutReader(t *testing.T) {
	if _, err := secret.NewStore(nil).Resolve("stdin:"); !errors.Is(err, secret.ErrNoStdin) {
		t.Errorf("err = %v, want ErrNoStdin", err)
	}
}

func TestStoreEmptyLocator(t *testing.T) {
	s := secret.NewStore(nil)
	for _, ref := range []string{"", "env:", "file:", "cmd:", "keychain:"} {
		if _, err := s.Resolve(ref); err == nil {
			t.Errorf("Resolve(%q) succeeded, want an error", ref)
		}
	}
}

func TestResolveAllUsesCallerNames(t *testing.T) {
	t.Setenv("MONTITAUR_REF_A", "aaa")
	s := secret.NewStore(nil)
	got, err := s.ResolveAll(map[string]string{
		"github": "env:MONTITAUR_REF_A",
		"api":    "literal:xoxb-123",
	})
	if err != nil {
		t.Fatalf("ResolveAll: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ResolveAll returned %d values, want 2", len(got))
	}
	if got["github"].Value != "aaa" || got["github"].Name != "github" {
		t.Errorf("github = %+v", got["github"])
	}
	if got["api"].Value != "xoxb-123" || got["api"].Name != "api" {
		t.Errorf("api = %+v", got["api"])
	}
}

func TestResolveAllReportsWhichSecretFailed(t *testing.T) {
	_, err := secret.NewStore(nil).ResolveAll(map[string]string{"github": "env:MONTITAUR_REF_NEVER_SET"})
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(err.Error(), "github") {
		t.Errorf("err = %q, want it to name the config key", err)
	}
	if !errors.Is(err, secret.ErrNotFound) {
		t.Errorf("err = %v, want it to wrap ErrNotFound", err)
	}
}

func TestRegisterWithRedactor(t *testing.T) {
	t.Setenv("MONTITAUR_REF_A", "super-secret-value")
	s := secret.NewStore(nil)
	if _, err := s.ResolveAll(map[string]string{"github": "env:MONTITAUR_REF_A"}); err != nil {
		t.Fatalf("ResolveAll: %v", err)
	}
	r := event.NewRedactor()
	s.RegisterWithRedactor(r.Register)
	if r.Len() != 1 {
		t.Fatalf("Redactor.Len = %d, want 1", r.Len())
	}
	got := r.Redact("token=super-secret-value tail")
	if got != "token=[redacted:github] tail" {
		t.Errorf("Redact = %q", got)
	}
}

func TestRegisterWithRedactorIncludesReresolvedValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rotating")
	if err := os.WriteFile(path, []byte("old-token-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := secret.NewStore(nil)
	got, err := s.Resolve("cmd:cat " + shellPath(path))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := os.WriteFile(path, []byte("new-token-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := got.Reresolve(); err != nil {
		t.Fatalf("Reresolve: %v", err)
	}
	r := event.NewRedactor()
	s.RegisterWithRedactor(r.Register)
	out := r.Redact("old-token-value and new-token-value")
	if strings.Contains(out, "token-value") {
		t.Errorf("both the old and rotated values must be redacted, got %q", out)
	}
}

func TestRegisterWithRedactorNilFunc(t *testing.T) {
	secret.NewStore(nil).RegisterWithRedactor(nil) // must not panic
}

func TestLooksLikeLiteralSecret(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"", false},
		{"short", false},
		{"env:GITHUB_TOKEN", false},
		{"keychain:github/token", false},
		{"file:~/.config/montitaur/token", false},
		{"https://example.com/webhooks/abc", false},
		{"the quick brown fox jumped over it", false},
		{"MONTITAUR_GITHUB_TOKEN", false},
		{"ghp_16CharactersOK", true},
		{"github_pat_11ABCDEFG0abcdefg", true},
		{"xoxb-notarealtoken-abcdefghijkl", true},
		{"sk-aBcDeFgHiJkLmNoPqRsT", true},
		{"AKIAIOSFODNN7EXAMPLE", true},
		{"glpat-xxxxxxxxxxxxxxxxxxxx", true},
		{"deadbeefdeadbeefdeadbeefdeadbeef", true},
		{"aB3dE5fG7hJ9kL1mN3pQ5rS7tU9v", true},
		{"all-lowercase-words-no-digits-here", false},
		{"2026-12-10T00:00:00Z", false},
	}
	for _, tt := range tests {
		if got := secret.LooksLikeLiteralSecret(tt.in); got != tt.want {
			t.Errorf("LooksLikeLiteralSecret(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestWarningIsAnError(t *testing.T) {
	var err error = &secret.Warning{Ref: "file:/x", Detail: "too loose"}
	if err.Error() != "file:/x: too loose" {
		t.Errorf("Error = %q", err.Error())
	}
}
