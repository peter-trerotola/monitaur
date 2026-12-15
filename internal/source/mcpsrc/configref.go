package mcpsrc

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ServerSpec is one MCP server as some other tool's configuration file
// describes it: either a command to start over stdio, or an HTTP endpoint.
//
// It is the output of [LoadConfigRef] and the input to the transport fields of
// [Config], which is the whole point: the servers an agent already has
// configured become waitable without being described a second time.
type ServerSpec struct {
	// Name is the key the entry was found under.
	Name string
	// Command and Argv are the stdio server's executable and arguments.
	Command string
	Argv    []string
	// Env is the environment the file says to start the server with. These
	// values come from somebody else's config file and may well be literal
	// secrets, which is why the caller registers them for redaction rather
	// than printing them.
	Env map[string]string
	// URL is the endpoint of an HTTP server.
	URL string
	// Headers are the headers the file says to send.
	Headers map[string]string
	// OAuthClientID and OAuthCallbackPort are the entry's pre-registered
	// OAuth client and the loopback port its redirect URI uses, when the
	// file names them. Neither is a secret.
	OAuthClientID     string
	OAuthCallbackPort int
}

// Stdio reports whether the spec describes a local command rather than an
// endpoint.
func (s ServerSpec) Stdio() bool { return s.Command != "" }

// serverEntry is the union of the entry shapes the supported files use. Claude
// Code and Cursor write the same `mcpServers` map; a stdio entry carries
// command/args/env and an HTTP one carries url/headers, with `type` naming
// which, where it is written at all.
type serverEntry struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	// OAuth is Claude Code's block for a server whose authorization server
	// does not register clients automatically: the client id of an app that
	// was registered by hand, and the loopback port its redirect URI names.
	OAuth *struct {
		ClientID     string `json:"clientId"`
		CallbackPort int    `json:"callbackPort"`
	} `json:"oauth"`
}

// configDoc is as much of the file as matters here. Claude Code's
// ~/.claude.json keeps a global `mcpServers` map and a per-project one under
// `projects.<path>.mcpServers`; a project's .mcp.json and Cursor's
// ~/.cursor/mcp.json carry the global map alone. Decoding is lax on purpose:
// these are other tools' files, they carry many keys monitaur has no opinion
// about, and a new key upstream must not break a wait.
type configDoc struct {
	MCPServers map[string]serverEntry `json:"mcpServers"`
	Projects   map[string]struct {
		MCPServers map[string]serverEntry `json:"mcpServers"`
	} `json:"projects"`
}

// ParseRef splits a `<file>#<server>` reference into its halves. The file name
// may itself contain a '#', so the last one wins.
func ParseRef(ref string) (path, server string, err error) {
	ref = strings.TrimSpace(ref)
	i := strings.LastIndex(ref, "#")
	if i < 0 {
		return "", "", fmt.Errorf("mcpsrc: config reference %q needs a server name: write it as <file>#<server>", ref)
	}
	path = strings.TrimSpace(ref[:i])
	server = strings.TrimSpace(ref[i+1:])
	if path == "" {
		return "", "", fmt.Errorf("mcpsrc: config reference %q names no file", ref)
	}
	if server == "" {
		return "", "", fmt.Errorf("mcpsrc: config reference %q names no server: write it as <file>#<server>", ref)
	}
	return path, server, nil
}

// LoadConfigRef reads one server out of an agent's MCP configuration file,
// given a `<file>#<server>` reference.
//
// Both supported shapes are read: the `mcpServers` map that Claude Code's
// ~/.claude.json, a project's .mcp.json and Cursor's ~/.cursor/mcp.json all
// write, and the per-project `projects.<path>.mcpServers` map that
// ~/.claude.json additionally keeps. A name defined in both scopes is taken
// from the global map; a name defined in several projects and nowhere global
// is an error that names the projects, because guessing which one was meant
// would silently wait on the wrong server.
//
// A claude.ai remote connector is refused rather than attempted: those entries
// authenticate with an interactive OAuth 2.1 flow that this version does not
// implement, and failing at connect time with a transport error would hide
// why.
func LoadConfigRef(ref string) (ServerSpec, error) {
	path, server, err := ParseRef(ref)
	if err != nil {
		return ServerSpec{}, err
	}
	expanded, err := expandTilde(path)
	if err != nil {
		return ServerSpec{}, fmt.Errorf("mcpsrc: config reference %q: %w", ref, err)
	}
	raw, err := os.ReadFile(expanded) //nolint:gosec // reading the file the user named is the point
	if err != nil {
		return ServerSpec{}, fmt.Errorf("mcpsrc: read %s: %w", path, err)
	}
	return parseConfigRef(path, server, raw)
}

// parseConfigRef is [LoadConfigRef] with the file already read, which is what
// the tests exercise.
func parseConfigRef(path, server string, raw []byte) (ServerSpec, error) {
	var doc configDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ServerSpec{}, fmt.Errorf("mcpsrc: parse %s: %w", path, err)
	}

	if entry, ok := doc.MCPServers[server]; ok {
		return entry.spec(path, server)
	}

	// Per-project scopes, which only ~/.claude.json has.
	var scopes []string
	for project, p := range doc.Projects {
		if _, ok := p.MCPServers[server]; ok {
			scopes = append(scopes, project)
		}
	}
	sort.Strings(scopes)
	switch len(scopes) {
	case 0:
		return ServerSpec{}, fmt.Errorf("mcpsrc: %s has no MCP server named %q;%s",
			path, server, availableServers(doc))
	case 1:
		return doc.Projects[scopes[0]].MCPServers[server].spec(path, server)
	}
	if cwd, err := os.Getwd(); err == nil {
		for _, scope := range scopes {
			if scope == cwd {
				return doc.Projects[scope].MCPServers[server].spec(path, server)
			}
		}
	}
	return ServerSpec{}, fmt.Errorf(
		"mcpsrc: %s defines %q in %d projects (%s) and none is the working directory; "+
			"run from one of them, or describe the server with --server-cmd or --url",
		path, server, len(scopes), strings.Join(scopes, ", "))
}

// availableServers lists the names the file does define, so a typo is one
// round trip rather than two.
func availableServers(doc configDoc) string {
	seen := map[string]bool{}
	for name := range doc.MCPServers {
		seen[name] = true
	}
	for _, p := range doc.Projects {
		for name := range p.MCPServers {
			seen[name] = true
		}
	}
	if len(seen) == 0 {
		return " it declares no MCP servers at all"
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return " it declares " + strings.Join(names, ", ")
}

// spec validates one entry and converts it.
func (e serverEntry) spec(path, name string) (ServerSpec, error) {
	where := fmt.Sprintf("mcpsrc: %s: server %q", path, name)

	hasCmd := strings.TrimSpace(e.Command) != ""
	hasURL := strings.TrimSpace(e.URL) != ""
	switch {
	case hasCmd && hasURL:
		return ServerSpec{}, fmt.Errorf("%s names both a command and a url; monitaur cannot tell which transport you meant", where)
	case !hasCmd && !hasURL:
		return ServerSpec{}, fmt.Errorf("%s names neither a command nor a url, so there is nothing to connect to", where)
	}

	if hasURL {
		if err := refuseRemoteConnector(where, e.URL); err != nil {
			return ServerSpec{}, err
		}
		u, err := url.Parse(e.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return ServerSpec{}, fmt.Errorf("%s has url %q, which is not an http or https endpoint", where, e.URL)
		}
		if t := strings.ToLower(strings.TrimSpace(e.Type)); t == "sse" {
			return ServerSpec{}, fmt.Errorf(
				"%s is an sse-transport server, which this version does not speak; "+
					"monitaur speaks the streamable-http transport that replaced it", where)
		}
		sp := ServerSpec{
			Name:    name,
			URL:     e.URL,
			Headers: e.Headers,
		}
		if e.OAuth != nil {
			sp.OAuthClientID = strings.TrimSpace(e.OAuth.ClientID)
			sp.OAuthCallbackPort = e.OAuth.CallbackPort
		}
		return sp, nil
	}

	return ServerSpec{
		Name:    name,
		Command: e.Command,
		Argv:    e.Args,
		Env:     e.Env,
	}, nil
}

// remoteConnectorHosts are the hosts whose MCP endpoints are claude.ai remote
// connectors: OAuth-only, and so out of scope for this version.
var remoteConnectorHosts = []string{"claude.ai", "anthropic.com"}

// refuseRemoteConnector rejects an entry monitaur cannot authenticate to,
// and says why in terms the reader can act on.
func refuseRemoteConnector(where, endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		// An unparseable endpoint is not this check's business: the
		// caller's own scheme check reports it with a better message.
		return nil //nolint:nilerr // deliberately deferred to the caller
	}
	host := strings.ToLower(u.Hostname())
	for _, suffix := range remoteConnectorHosts {
		if host != suffix && !strings.HasSuffix(host, "."+suffix) {
			continue
		}
		return fmt.Errorf(
			"%s is a claude.ai remote connector (%s). monitaur cannot wait on it: "+
				"those endpoints authenticate with the interactive OAuth 2.1 flow, which this version does not implement, "+
				"and the credential your agent holds for it is not a static token monitaur could be handed. "+
				"Wait on the underlying service instead — the same tools are usually available from a local server "+
				"(--server-cmd) or from a self-hosted endpoint with a token (--url --token env:NAME)",
			where, endpoint)
	}
	return nil
}

// expandTilde resolves a leading "~" against the user's home directory, which
// matters here because the two files people point at most live there.
func expandTilde(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~"+string(filepath.Separator)) && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("cannot expand \"~\": no home directory")
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}
