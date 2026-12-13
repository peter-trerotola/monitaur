package control

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSocketRoundTrip(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets in a temp dir are not reliable on windows CI")
	}
	dir := shortTempDir(t)

	srv, err := Listen(dir, "rt", func(req Request) Response {
		if req.Op != OpStatus {
			t.Errorf("op = %q, want status", req.Op)
		}
		return Response{OK: true, Message: "hello", Data: map[string]any{"state": "waiting"}}
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer srv.Close()

	resp, err := Poke(dir, "rt", Request{Op: OpStatus})
	if err != nil {
		t.Fatalf("Poke: %v", err)
	}
	if !resp.OK || resp.Message != "hello" || resp.Data["state"] != "waiting" {
		t.Errorf("response = %+v", resp)
	}

	if _, ok := Alive(dir, "rt"); !ok {
		t.Error("Alive reported a listening run as dead")
	}
	srv.Close()
	if _, ok := Alive(dir, "rt"); ok {
		t.Error("Alive reported a closed run as live")
	}
	if _, err := os.Lstat(SocketPath(dir, "rt")); err == nil {
		t.Error("Close left the socket file behind")
	}
}

func TestListenRefusesALiveDuplicate(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets in a temp dir are not reliable on windows CI")
	}
	dir := shortTempDir(t)
	srv, err := Listen(dir, "dup", func(Request) Response { return Response{OK: true} })
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer srv.Close()

	if _, err := Listen(dir, "dup", func(Request) Response { return Response{OK: true} }); err == nil {
		t.Fatal("a second listener on a live run id must be refused")
	} else if !strings.Contains(err.Error(), "already live") {
		t.Errorf("error = %v, want it to say the run is already live", err)
	}
}

func TestListenReplacesAStaleSocket(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets in a temp dir are not reliable on windows CI")
	}
	dir := shortTempDir(t)
	srv, err := Listen(dir, "stale", func(Request) Response { return Response{OK: true} })
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	// A crash leaves the file with nobody behind it.
	_ = srv.ln.Close()

	again, err := Listen(dir, "stale", func(Request) Response { return Response{OK: true} })
	if err != nil {
		t.Fatalf("Listen over a stale socket: %v", err)
	}
	again.Close()
}

func TestPokeRefusesAWideOpenSocket(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions do not apply on windows")
	}
	dir := shortTempDir(t)
	srv, err := Listen(dir, "wide", func(Request) Response { return Response{OK: true} })
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer srv.Close()
	if err := os.Chmod(SocketPath(dir, "wide"), 0o666); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := Poke(dir, "wide", Request{Op: OpStatus}); err == nil {
		t.Fatal("a socket reachable by others must be refused, not spoken to")
	} else if !strings.Contains(err.Error(), "wider than 0600") {
		t.Errorf("error = %v, want the permission refusal", err)
	}
}

// shortTempDir returns a temp dir with a path short enough for a unix socket:
// macOS caps sun_path around 104 bytes, and t.TempDir can exceed it.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mtc")
	if err != nil {
		t.Fatalf("mktemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestSocketPathFallsBackWhenTooLong(t *testing.T) {
	t.Parallel()
	long := "/" + strings.Repeat("d", 200)
	p := SocketPath(long, "run")
	if len(p) > maxSocketPath+32 { // os.TempDir may itself be longish; the name must not add to the problem
		t.Errorf("fallback path is still long: %q", p)
	}
	if p == filepath.Join(long, "run.sock") {
		t.Error("an overlong primary path was not replaced")
	}
	if again := SocketPath(long, "run"); again != p {
		t.Errorf("the fallback is not deterministic: %q vs %q", p, again)
	}
	if other := SocketPath(long, "other"); other == p {
		t.Error("two run ids map to one fallback socket")
	}

	// A long state dir must still round-trip: the server and the client
	// derive the same fallback.
	if runtime.GOOS != "windows" {
		dir := filepath.Join(shortTempDir(t), strings.Repeat("deep", 30))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		srv, err := Listen(dir, "deep-run", func(Request) Response { return Response{OK: true} })
		if err != nil {
			t.Fatalf("Listen under a deep dir: %v", err)
		}
		defer srv.Close()
		if _, ok := Alive(dir, "deep-run"); !ok {
			t.Error("the client could not reach the fallback socket")
		}
	}
}

func TestRunFileRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rf := RunFile{
		RunID:     "demo",
		Argv:      []string{"monitaurus", "wait", "file", "--path", "x.log", "--run-id", "demo"},
		Dir:       "/tmp",
		Source:    "file",
		Target:    "file:x.log",
		StartedAt: time.Now().UTC(),
		PID:       os.Getpid(),
	}
	if err := WriteRunFile(dir, rf); err != nil {
		t.Fatalf("WriteRunFile: %v", err)
	}
	fi, err := os.Stat(RunFilePath(dir, "demo"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("run record mode = %04o, want 0600", fi.Mode().Perm())
	}

	got, err := ReadRunFile(dir, "demo")
	if err != nil {
		t.Fatalf("ReadRunFile: %v", err)
	}
	if got.RunID != "demo" || len(got.Argv) != len(rf.Argv) || got.Source != "file" {
		t.Errorf("round trip = %+v", got)
	}

	ids, err := List(dir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(ids) != 1 || ids[0] != "demo" {
		t.Errorf("List = %v, want [demo]", ids)
	}

	if err := RemoveRunFile(dir, "demo"); err != nil {
		t.Fatalf("RemoveRunFile: %v", err)
	}
	if ids, _ := List(dir); len(ids) != 0 {
		t.Errorf("List after remove = %v, want empty", ids)
	}
}

func TestReadRunFileRefusesWidePermissions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions do not apply on windows")
	}
	dir := t.TempDir()
	if err := WriteRunFile(dir, RunFile{RunID: "open", Argv: []string{"monitaurus", "wait"}}); err != nil {
		t.Fatalf("WriteRunFile: %v", err)
	}
	if err := os.Chmod(RunFilePath(dir, "open"), 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := ReadRunFile(dir, "open"); err == nil {
		t.Fatal("a group/other-readable run record must be refused")
	} else if !strings.Contains(err.Error(), "wider than 0600") {
		t.Errorf("error = %v, want the permission refusal", err)
	}
}

func TestLiteralSecretIn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		argv   []string
		refuse bool
	}{
		{"clean env ref token", []string{"monitaurus", "wait", "http", "--token", "env:GITHUB_TOKEN"}, false},
		{"clean cmd ref token inline", []string{"monitaurus", "wait", "http", "--token=cmd:gh auth token"}, false},
		{"keychain and keyring refs", []string{"m", "wait", "http", "--token", "keyring:svc"}, false},
		{"stdin ref", []string{"m", "wait", "http", "--token", "stdin:"}, false},
		{"literal token", []string{"m", "wait", "http", "--token", "ghp_abc123"}, true},
		{"literal: scheme is still a literal", []string{"m", "wait", "pg", "--dsn", "literal:postgres://u:pw@h/db"}, true},
		{"literal dsn", []string{"m", "wait", "pg", "--dsn", "postgres://u:pw@h/db"}, true},
		{"env with a referenced secret", []string{"m", "wait", "mcp", "--env", "SLACK_TOKEN=env:SLACK_TOKEN"}, false},
		{"env with a literal secret", []string{"m", "wait", "mcp", "--env", "SLACK_TOKEN=xoxb-123"}, true},
		{"env with a plain non-secret value", []string{"m", "wait", "mcp", "--env", "REGION=us-east-1"}, false},
		{"authorization header literal", []string{"m", "wait", "http", "--header", "Authorization: Bearer abc"}, true},
		{"authorization header template", []string{"m", "wait", "http", "--header", "Authorization: Bearer {{env:TOKEN}}"}, false},
		{"authorization header placeholder", []string{"m", "wait", "http", "--header", "Authorization: Bearer {token}"}, false},
		{"ordinary header", []string{"m", "wait", "http", "--header", "Accept: application/json"}, false},
		{"hmac secret by reference", []string{"m", "wait", "webhook", "--hmac-secret", "env:HOOK_SECRET"}, false},
		{"hmac secret literal", []string{"m", "wait", "webhook", "--hmac-secret", "s3cret"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg := LiteralSecretIn(tc.argv)
			if tc.refuse && msg == "" {
				t.Errorf("LiteralSecretIn(%v) found nothing, want a refusal", tc.argv)
			}
			if !tc.refuse && msg != "" {
				t.Errorf("LiteralSecretIn(%v) = %q, want clean", tc.argv, msg)
			}
		})
	}
}
