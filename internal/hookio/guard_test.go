package hookio_test

import (
	"strings"
	"testing"

	"github.com/peter-trerotola/montitaur/internal/hookio"
)

func TestGuardBashDeniesPollingLoops(t *testing.T) {
	denied := []struct {
		name string
		cmd  string
	}{
		{"while true with a sleep and a probe", "while true; do sleep 5; curl x; done"},
		{"until with a sleep", "until gh pr checks; do sleep 10; done"},
		{"until on several lines", "until curl -sf http://localhost:8080/ready\ndo\n  sleep 2\ndone"},
		{"while with a test condition", `while [ ! -f /tmp/ready ]; do sleep 1; done`},
		{"for loop over a range", "for i in $(seq 1 60); do curl -s x; sleep 10; done"},
		{"for loop with a counter", "for ((i=0;i<30;i++)); do sleep 5; kubectl get pods; done"},
		{"a longhand chain of sleep and probe", "sleep 10 && gh pr checks; sleep 10 && gh pr checks"},
		{"a longhand chain on separate lines", "sleep 5 && curl -s x\nsleep 5 && curl -s x\n"},
		{"a loop whose sleep comes first", "while :; do sleep 30; kubectl rollout status deploy/api; done"},
	}
	for _, tc := range denied {
		t.Run(tc.name, func(t *testing.T) {
			reason, deny := hookio.GuardBash(tc.cmd)
			if !deny {
				t.Fatalf("GuardBash(%q) allowed, want a deny", tc.cmd)
			}
			for _, want := range []string{"montitaur wait", "montitaur wait http --url"} {
				if !strings.Contains(reason, want) {
					t.Errorf("reason %q does not contain %q", reason, want)
				}
			}
			if !strings.Contains(reason, "background") {
				t.Errorf("reason %q does not explain the background-Bash pattern", reason)
			}
			// A refusal is the moment the agent is most willing to read
			// the guide, so every deny has to point at it.
			if !strings.Contains(reason, "montitaur skill") {
				t.Errorf("reason %q does not point at `montitaur skill`", reason)
			}
		})
	}
}

func TestGuardBashAllowsEverythingElse(t *testing.T) {
	allowed := []struct {
		name string
		cmd  string
	}{
		{"empty", ""},
		{"a bare sleep", "sleep 5"},
		{"a sleep before one command", "sleep 2 && curl -s http://localhost:8080/"},
		{"a test run", "go test ./..."},
		{"a build", "go build ./... && go vet ./..."},
		{"montitaur itself", "montitaur wait http --url http://x --status 200 --timeout 5m"},
		{"a montitaur wait in the background", "montitaur wait exec --cmd 'gh pr checks' --regex pass &"},
		{"a loop that does not sleep", "while read -r line; do echo \"$line\"; done < f"},
		{"a for loop over files", "for f in *.go; do gofmt -l \"$f\"; done"},
		{"a path that merely contains the word", "mv report.txt /var/log/sleepless/"},
		{"a message that mentions sleeping", `echo "the worker will sleep 5 seconds between batches"`},
		{"a single gh poll", "gh pr checks --watch"},
		{"a kubectl wait", "kubectl wait --for=condition=ready pod/api --timeout=300s"},
		{"a git log", "git log --oneline -5"},
		{"a loop with a sleep-named helper", "while read -r f; do ./sleepy_task \"$f\"; done < list"},
	}
	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			reason, deny := hookio.GuardBash(tc.cmd)
			if deny {
				t.Errorf("GuardBash(%q) denied with %q, want an allow", tc.cmd, reason)
			}
			if reason != "" {
				t.Errorf("an allow must carry no reason, got %q", reason)
			}
		})
	}
}
