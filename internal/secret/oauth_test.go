package secret_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaur/internal/secret"
)

func TestNormalizeServerURL(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"https://MCP.Slack.com/mcp", "https://mcp.slack.com/mcp"},
		{"https://mcp.slack.com/mcp/", "https://mcp.slack.com/mcp"},
		{"https://mcp.slack.com/mcp?x=1#frag", "https://mcp.slack.com/mcp"},
		{"https://user:pw@mcp.slack.com/mcp", "https://mcp.slack.com/mcp"},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080"},
	}
	for _, c := range cases {
		got, err := secret.NormalizeServerURL(c.in)
		if err != nil || got != c.want {
			t.Errorf("NormalizeServerURL(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "ftp://x/y", "mcp.slack.com/mcp", "https://"} {
		if _, err := secret.NormalizeServerURL(bad); err == nil {
			t.Errorf("NormalizeServerURL(%q) accepted a bad URL", bad)
		}
	}
}

func grant(url string) secret.OAuthGrant {
	return secret.OAuthGrant{
		ServerURL: url,
		ClientID:  "client-1",
		TokenURL:  "https://auth.example/token",
		Token: secret.OAuthToken{
			AccessToken:  "access-1",
			RefreshToken: "refresh-1",
			Expiry:       time.Now().Add(time.Hour).UTC(),
		},
	}
}

func TestVaultRoundTrip(t *testing.T) {
	t.Parallel()
	v := secret.NewOAuthVaultWith(&secret.MemoryBlobBackend{})

	if _, err := v.Load("https://a.example/mcp"); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("Load on an empty vault = %v, want ErrNotFound", err)
	}
	if _, err := v.Save(grant("https://A.example/mcp/")); err != nil {
		t.Fatal(err)
	}
	// A different spelling of the same endpoint finds the grant.
	got, err := v.Load("https://a.example/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if got.Token.RefreshToken != "refresh-1" || got.ServerURL != "https://a.example/mcp" {
		t.Errorf("round trip lost data: %+v", got)
	}
	// A different server does not.
	if _, err := v.Load("https://b.example/mcp"); !errors.Is(err, secret.ErrNotFound) {
		t.Errorf("a grant was offered to a different server: %v", err)
	}
}

func TestVaultSaveReplacesAndListsInOrder(t *testing.T) {
	t.Parallel()
	v := secret.NewOAuthVaultWith(&secret.MemoryBlobBackend{})
	for _, u := range []string{"https://b.example/mcp", "https://a.example/mcp"} {
		if _, err := v.Save(grant(u)); err != nil {
			t.Fatal(err)
		}
	}
	g := grant("https://a.example/mcp")
	g.Token.AccessToken = "access-2"
	if _, err := v.Save(g); err != nil {
		t.Fatal(err)
	}
	all, err := v.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].ServerURL != "https://a.example/mcp" || all[0].Token.AccessToken != "access-2" {
		t.Errorf("List = %+v", all)
	}
}

func TestVaultDelete(t *testing.T) {
	t.Parallel()
	mem := &secret.MemoryBlobBackend{}
	v := secret.NewOAuthVaultWith(mem)
	if _, err := v.Save(grant("https://a.example/mcp")); err != nil {
		t.Fatal(err)
	}
	if existed, err := v.Delete("https://nope.example/mcp"); err != nil || existed {
		t.Errorf("Delete of an absent grant = %v, %v", existed, err)
	}
	if existed, err := v.Delete("https://a.example/mcp"); err != nil || !existed {
		t.Errorf("Delete = %v, %v", existed, err)
	}
	// With nothing left the document itself is removed, not left empty.
	if _, err := mem.Get(); !errors.Is(err, secret.ErrNotFound) {
		t.Errorf("an empty document was left behind: %v", err)
	}
}

func TestVaultPreservesOtherKeys(t *testing.T) {
	t.Parallel()
	mem := &secret.MemoryBlobBackend{}
	if err := mem.Set(`{"somethingElse":{"keep":"me"}}`); err != nil {
		t.Fatal(err)
	}
	v := secret.NewOAuthVaultWith(mem)
	if _, err := v.Save(grant("https://a.example/mcp")); err != nil {
		t.Fatal(err)
	}
	doc, _ := mem.Get()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatal(err)
	}
	if string(m["somethingElse"]) != `{"keep":"me"}` {
		t.Errorf("another key in the document was dropped: %s", doc)
	}
	if _, ok := m["mcpOAuth"]; !ok {
		t.Errorf("the grant was not written under mcpOAuth: %s", doc)
	}
}

func TestVaultFallsBackWhenTheFirstBackendRefuses(t *testing.T) {
	t.Parallel()
	first := &secret.MemoryBlobBackend{FailSet: true}
	second := &secret.MemoryBlobBackend{}
	v := secret.NewOAuthVaultWith(first, second)
	where, err := v.Save(grant("https://a.example/mcp"))
	if err != nil {
		t.Fatal(err)
	}
	if where != "memory" {
		t.Errorf("where = %q", where)
	}
	if _, err := second.Get(); err != nil {
		t.Errorf("the fallback backend was not written: %v", err)
	}
	if _, err := v.Load("https://a.example/mcp"); err != nil {
		t.Errorf("a grant held only by the fallback is unreadable: %v", err)
	}
}

func TestFileBackendIsPrivate(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not meaningful on windows")
	}
	path := filepath.Join(t.TempDir(), "sub", "credentials.json")
	v := secret.NewOAuthVaultWith(secret.NewFileBlobBackend(path))
	if _, err := v.Save(grant("https://a.example/mcp")); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := st.Mode().Perm(); mode != 0o600 {
		t.Errorf("credentials file mode = %o, want 600", mode)
	}
	dst, _ := os.Stat(filepath.Dir(path))
	if mode := dst.Mode().Perm(); mode != 0o700 {
		t.Errorf("credentials directory mode = %o, want 700", mode)
	}
}
