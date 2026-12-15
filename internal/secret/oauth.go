package secret

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zalando/go-keyring"
)

// OAuthService is the keyring service the OAuth grants are stored under. It is
// separate from [Service], which holds the named secrets a person chose to
// store: a grant is written by `monitaur auth login`, never by hand.
const OAuthService = "monitaur-credentials"

// oauthKey is the top-level key of the stored JSON document. The shape mirrors
// how Claude Code keeps its own credentials: one JSON document per user in the
// OS keychain, with the per-server OAuth grants under a single key, so that a
// person who knows one layout can read the other.
const oauthKey = "mcpOAuth"

// OAuthToken is the part of a grant that changes: the access token, and the
// refresh token that mints the next one. The refresh token can rotate on every
// refresh, which is why a refreshed token has to be written back.
type OAuthToken struct {
	AccessToken  string    `json:"accessToken"`
	TokenType    string    `json:"tokenType,omitempty"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	Expiry       time.Time `json:"expiresAt,omitzero"`
}

// OAuthGrant is everything needed to use, and to refresh, one server's login
// without a browser: the client that was registered, the endpoints, and the
// tokens. It never describes how to obtain a *first* token; that takes a
// person.
type OAuthGrant struct {
	// ServerURL is the normalized MCP endpoint the grant belongs to; see
	// [NormalizeServerURL].
	ServerURL    string `json:"serverUrl"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret,omitempty"`
	AuthURL      string `json:"authUrl,omitempty"`
	TokenURL     string `json:"tokenUrl"`
	// AuthStyle is the oauth2.AuthStyle the token endpoint expects the
	// client credentials in (0 auto-detect, 1 in params, 2 basic auth).
	AuthStyle int        `json:"authStyle,omitempty"`
	Scopes    []string   `json:"scopes,omitempty"`
	Token     OAuthToken `json:"token"`
	UpdatedAt time.Time  `json:"updatedAt"`
}

// NormalizeServerURL reduces an MCP endpoint to the form grants are keyed by:
// lower-case scheme and host, no fragment, no query, no trailing slash. Two
// spellings of one endpoint must find the same grant, and a grant must never
// be offered to a different server.
func NormalizeServerURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("server url %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", fmt.Errorf("server url %q is not an http or https endpoint", raw)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment, u.RawQuery, u.User = "", "", nil
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String(), nil
}

// BlobBackend stores the one JSON document. The OS keychain is the real
// backend; a 0600 file is the fallback where no keychain is reachable (a
// headless Linux box without a secret service); tests supply a memory one.
type BlobBackend interface {
	// Name says where the document lives, for messages a person reads.
	Name() string
	// Get returns the stored document, or [ErrNotFound] when there is none.
	Get() (string, error)
	Set(doc string) error
	// Delete removes the document. A missing one is not an error.
	Delete() error
}

// OAuthVault reads and writes grants. It is safe for concurrent use within one
// process; two processes refreshing one grant at the same instant can lose a
// write, which costs one extra refresh and never a wrong credential.
type OAuthVault struct {
	mu       sync.Mutex
	backends []BlobBackend
}

// NewOAuthVault returns the vault monitaur uses: the OS keychain, falling back
// to a private file when the keychain cannot be reached.
func NewOAuthVault() *OAuthVault {
	return NewOAuthVaultWith(newKeyringBackend(), newFileBackend())
}

// NewOAuthVaultWith returns a vault over the given backends, tried in order.
// Reads use the first backend that has a document; a write goes to the first
// backend that accepts it.
func NewOAuthVaultWith(backends ...BlobBackend) *OAuthVault {
	return &OAuthVault{backends: backends}
}

type document struct {
	// Other keys are preserved untouched, so a future field or another
	// tool's entry in the same document is not dropped on rewrite.
	rest map[string]json.RawMessage
	// grants is the mcpOAuth map.
	grants map[string]OAuthGrant
}

func parseDocument(doc string) (document, error) {
	d := document{rest: map[string]json.RawMessage{}, grants: map[string]OAuthGrant{}}
	if strings.TrimSpace(doc) == "" {
		return d, nil
	}
	if err := json.Unmarshal([]byte(doc), &d.rest); err != nil {
		return document{}, fmt.Errorf("stored credentials are not valid JSON: %w", err)
	}
	if raw, ok := d.rest[oauthKey]; ok {
		if err := json.Unmarshal(raw, &d.grants); err != nil {
			return document{}, fmt.Errorf("stored %s entry is not valid: %w", oauthKey, err)
		}
		delete(d.rest, oauthKey)
	}
	return d, nil
}

func (d document) encode() (string, error) {
	out := make(map[string]json.RawMessage, len(d.rest)+1)
	for k, v := range d.rest {
		out[k] = v
	}
	if len(d.grants) > 0 {
		raw, err := json.Marshal(d.grants)
		if err != nil {
			return "", err
		}
		out[oauthKey] = raw
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// read returns the document from the first backend that has one.
//
// A backend that errors is skipped rather than reported: on a machine with no
// reachable keychain every read would otherwise fail, including the lookup a
// wait makes to see whether a login exists, and a server that needs no login
// would stop working. The cost is that a locked keychain reads as "no login",
// which the next `auth login` or `auth status` surfaces when it tries a write.
func (v *OAuthVault) read() (document, error) {
	for _, b := range v.backends {
		doc, err := b.Get()
		if err != nil {
			continue
		}
		return parseDocument(doc)
	}
	return parseDocument("")
}

// write stores the document in the first backend that accepts it and reports
// which one, so the person is told where their credentials went.
func (v *OAuthVault) write(d document) (string, error) {
	doc, err := d.encode()
	if err != nil {
		return "", err
	}
	var errs []string
	for _, b := range v.backends {
		if err := b.Set(doc); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", b.Name(), err))
			continue
		}
		return b.Name(), nil
	}
	return "", fmt.Errorf("no credential store accepted the write (%s)", strings.Join(errs, "; "))
}

// Load returns the grant for serverURL, or an error wrapping [ErrNotFound].
func (v *OAuthVault) Load(serverURL string) (OAuthGrant, error) {
	key, err := NormalizeServerURL(serverURL)
	if err != nil {
		return OAuthGrant{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	d, err := v.read()
	if err != nil {
		return OAuthGrant{}, err
	}
	g, ok := d.grants[key]
	if !ok {
		return OAuthGrant{}, fmt.Errorf("no login for %s: %w", key, ErrNotFound)
	}
	return g, nil
}

// Save stores g, replacing any grant for the same server, and returns the name
// of the store it went to.
func (v *OAuthVault) Save(g OAuthGrant) (string, error) {
	key, err := NormalizeServerURL(g.ServerURL)
	if err != nil {
		return "", err
	}
	g.ServerURL = key
	g.UpdatedAt = time.Now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	d, err := v.read()
	if err != nil {
		return "", err
	}
	d.grants[key] = g
	return v.write(d)
}

// Delete removes the grant for serverURL. It reports whether there was one.
func (v *OAuthVault) Delete(serverURL string) (bool, error) {
	key, err := NormalizeServerURL(serverURL)
	if err != nil {
		return false, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	d, err := v.read()
	if err != nil {
		return false, err
	}
	if _, ok := d.grants[key]; !ok {
		return false, nil
	}
	delete(d.grants, key)
	if len(d.grants) == 0 && len(d.rest) == 0 {
		for _, b := range v.backends {
			if err := b.Delete(); err != nil {
				return true, fmt.Errorf("%s: %w", b.Name(), err)
			}
		}
		return true, nil
	}
	_, err = v.write(d)
	return true, err
}

// List returns every stored grant, ordered by server.
func (v *OAuthVault) List() ([]OAuthGrant, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	d, err := v.read()
	if err != nil {
		return nil, err
	}
	out := make([]OAuthGrant, 0, len(d.grants))
	for _, g := range d.grants {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ServerURL < out[j].ServerURL })
	return out, nil
}

// keyringBackend keeps the document in the OS keychain, as one generic
// password under the user's name — the way Claude Code keeps its own.
type keyringBackend struct{ user string }

func newKeyringBackend() keyringBackend {
	name := "monitaur"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return keyringBackend{user: name}
}

func (keyringBackend) Name() string { return "the OS keychain" }

func (k keyringBackend) Get() (string, error) {
	v, err := keyring.Get(OAuthService, k.user)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrNotFound
	}
	return v, err
}

func (k keyringBackend) Set(doc string) error { return keyring.Set(OAuthService, k.user, doc) }

func (k keyringBackend) Delete() error {
	err := keyring.Delete(OAuthService, k.user)
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return err
	}
	return nil
}

// fileBackend keeps the document in a file only its owner can read.
type fileBackend struct{ path string }

func newFileBackend() fileBackend {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.TempDir()
	}
	return fileBackend{path: filepath.Join(dir, "monitaur", "credentials.json")}
}

// NewFileBlobBackend returns the file backend for path, for tests and for a
// caller that wants the credentials somewhere specific.
func NewFileBlobBackend(path string) BlobBackend { return fileBackend{path: path} }

func (f fileBackend) Name() string { return f.path }

func (f fileBackend) Get() (string, error) {
	b, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNotFound
	}
	return string(b), err
}

func (f fileBackend) Set(doc string) error {
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return err
	}
	// Write to a sibling and rename, so a crash mid-write cannot leave a
	// half document where the only copy of a refresh token was.
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".credentials-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if _, err := tmp.WriteString(doc); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, f.path)
}

func (f fileBackend) Delete() error {
	if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// MemoryBlobBackend is an in-memory [BlobBackend] for tests.
type MemoryBlobBackend struct {
	mu  sync.Mutex
	doc string
	set bool
	// FailSet, when true, makes Set fail, to exercise the fallback.
	FailSet bool
}

// Name implements [BlobBackend].
func (*MemoryBlobBackend) Name() string { return "memory" }

// Get implements [BlobBackend].
func (m *MemoryBlobBackend) Get() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.set {
		return "", ErrNotFound
	}
	return m.doc, nil
}

// Set implements [BlobBackend].
func (m *MemoryBlobBackend) Set(doc string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailSet {
		return errors.New("memory backend refused the write")
	}
	m.doc, m.set = doc, true
	return nil
}

// Delete implements [BlobBackend].
func (m *MemoryBlobBackend) Delete() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.doc, m.set = "", false
	return nil
}
