package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// faillogMatch mirrors one entry of the logMatches array of health -o json.
type faillogMatch struct {
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Line      string `json:"line"`
}

// decodeLogMatches returns the logMatches array of a health -o json document and whether the key is present.
func decodeLogMatches(t *testing.T, out string) ([]faillogMatch, bool) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatalf("output is not a single JSON document: %v\n%s", err, out)
	}
	field, ok := raw["logMatches"]
	if !ok {
		return nil, false
	}
	var matches []faillogMatch
	if err := json.Unmarshal(field, &matches); err != nil {
		t.Fatalf("logMatches is not an array of {pod, container, line}: %v\n%s", err, field)
	}
	return matches, true
}

// logMatchesSection returns the "Log matches:" section of table output up to the next blank line, or "".
func logMatchesSection(out string) string {
	i := strings.Index(out, "\nLog matches:\n")
	if i < 0 {
		return ""
	}
	rest := out[i+1:]
	if j := strings.Index(rest, "\n\n"); j >= 0 {
		return rest[:j+1]
	}
	return rest
}

// faillogCluster is a healthy release whose only pod web-1 runs the containers app and sidecar.
func faillogCluster(t *testing.T, appLog, sidecarLog string) *cluster {
	c := healthCluster(t)
	c.deployment("web", 1, 1, 1, 1, 1, 1)
	c.statefulSet("db", 1, 1, 1)
	c.containers("web-1", "web", "app", "sidecar")
	c.setLog("web-1/app", appLog)
	c.setLog("web-1/sidecar", sidecarLog)
	return c
}

func TestHealthFailOnLogHealthyRelease(t *testing.T) {
	t.Parallel()
	const appLog = "starting\nFATAL: migration failed\n"
	const sidecarLog = "proxy ready\n"
	const matchTable = "\nLog matches:\nPOD    CONTAINER  LINE\nweb-1  app        FATAL: migration failed\n"
	tests := []struct {
		name      string
		args      []string
		problems  bool
		wantReads int // log requests expected
	}{
		{"all-logs with a matching line", []string{"--all-logs", "5", "--fail-on-log", "FATAL"}, true, 2},
		{"all-logs without a matching line", []string{"--all-logs", "5", "--fail-on-log", "^panic"}, false, 2},
		{"only the second pattern matches", []string{"--all-logs", "5", "--fail-on-log", "^panic", "--fail-on-log", "migration failed$"}, true, 2},
		{"logs alone does not read healthy pods", []string{"--logs", "5", "--fail-on-log", "FATAL"}, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := faillogCluster(t, appLog, sidecarLog)
			out, err := run(t, c, "prod", append([]string{"health", "web"}, tt.args...)...)
			wantProblems(t, err, tt.problems)
			if len(c.logCalls) != tt.wantReads {
				t.Errorf("log requests = %v, want %d", c.logCalls, tt.wantReads)
			}
			if tt.problems {
				if !strings.Contains(out, matchTable) {
					t.Fatalf("want the matching line under Log matches with pod and container:\n%s", out)
				}
				if !strings.Contains(out, "web   1/1    healthy") {
					t.Errorf("the workload itself stays healthy:\n%s", out)
				}
				if strings.Contains(logMatchesSection(out), "proxy ready") || strings.Contains(logMatchesSection(out), "starting") {
					t.Errorf("only matching lines belong under Log matches:\n%s", out)
				}
				return
			}
			if strings.Contains(out, "Log matches") {
				t.Fatalf("no match, no Log matches section:\n%s", out)
			}
		})
	}
}

func TestHealthFailOnLogValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		args  []string
		exact string   // exact error text, if set
		parts []string // substrings the error must contain otherwise
	}{
		{"without a logs flag", []string{"--fail-on-log", "FATAL"}, "--fail-on-log requires --logs or --all-logs", nil},
		{"without a logs flag under wait", []string{"--wait", "--fail-on-log", "FATAL"}, "--fail-on-log requires --logs or --all-logs", nil},
		{"invalid regexp", []string{"--logs", "3", "--fail-on-log", "("}, "", []string{"--fail-on-log", "invalid", `"("`}},
		{"second pattern invalid", []string{"--all-logs", "3", "--fail-on-log", "ok", "--fail-on-log", "a[b"}, "", []string{"--fail-on-log", "invalid", `"a[b"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := logsCluster(t)
			clientsCalls := 0
			var out bytes.Buffer
			o := NewOptions()
			o.Out, o.ErrOut, o.Now = &out, &bytes.Buffer{}, func() time.Time { return now }
			o.NewClients = func(*Options) (*Clients, error) {
				clientsCalls++
				return c.clients("prod"), nil
			}
			o.Sleep = func(context.Context, time.Duration) error {
				t.Error("slept despite invalid flags")
				return nil
			}
			cmd := NewRootCommand(o)
			cmd.SetArgs(append([]string{"health", "web"}, tt.args...))
			err := cmd.ExecuteContext(context.Background())
			if err == nil || errors.Is(err, ErrProblems) {
				t.Fatalf("want a validation error, got %v", err)
			}
			if tt.exact != "" && err.Error() != tt.exact {
				t.Errorf("error = %q, want %q", err.Error(), tt.exact)
			}
			for _, p := range tt.parts {
				if !strings.Contains(err.Error(), p) {
					t.Errorf("error %q does not contain %q", err.Error(), p)
				}
			}
			if clientsCalls != 0 || len(c.logCalls) != 0 {
				t.Errorf("validation must happen before cluster access: %d client builds, log requests %v", clientsCalls, c.logCalls)
			}
		})
	}
}

func TestHealthFailOnLogMatchesSanitizedLines(t *testing.T) {
	t.Parallel()
	c := healthCluster(t)
	c.deployment("web", 1, 1, 1, 1, 1, 1)
	c.statefulSet("db", 1, 1, 1)
	c.containers("web-1", "web", "app")
	c.setLog("web-1/app", "\x1b[31mERROR\x1b[0m boom\n")
	out, err := run(t, c, "prod", "health", "web", "--all-logs", "3", "--fail-on-log", "^ERROR boom$")
	wantProblems(t, err, true)
	if !strings.Contains(logMatchesSection(out), "web-1  app        ERROR boom\n") || strings.ContainsRune(out, '\x1b') {
		t.Fatalf("want the sanitised line matched and printed:\n%q", out)
	}
}

func TestHealthFailOnLogIgnoresLogReadErrors(t *testing.T) {
	t.Parallel()
	c := faillogCluster(t, "fine\n", "fine\n")
	c.logErrors = map[string]string{"web-1/app": "FATAL: cannot read log"}
	out, err := run(t, c, "prod", "health", "web", "--all-logs", "3", "--fail-on-log", "FATAL")
	wantProblems(t, err, false)
	if strings.Contains(out, "Log matches") {
		t.Fatalf("a log read error is not a log line:\n%s", out)
	}
}

func TestHealthFailOnLogDedupesRepeatedLines(t *testing.T) {
	t.Parallel()
	c := faillogCluster(t, "FATAL: x\nok\nFATAL: x\n", "fine\n")
	out, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--fail-on-log", "FATAL")
	wantProblems(t, err, true)
	if got := strings.Count(logMatchesSection(out), "FATAL: x"); got != 1 {
		t.Fatalf("the same line of the same container must be listed once, got %d:\n%s", got, out)
	}

	c = faillogCluster(t, "FATAL: x\nok\nFATAL: x\n", "fine\n")
	out, err = run(t, c, "prod", "health", "web", "--all-logs", "5", "--fail-on-log", "FATAL", "-o", "json")
	wantProblems(t, err, true)
	matches, _ := decodeLogMatches(t, out)
	if want := []faillogMatch{{"web-1", "app", "FATAL: x"}}; !slices.Equal(matches, want) {
		t.Fatalf("logMatches = %+v, want %+v", matches, want)
	}
}

func TestHealthFailOnLogJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		patterns []string
		want     []faillogMatch // nil: the key must be absent
	}{
		{"matches in log order", []string{"^E"}, []faillogMatch{{"web-1", "app", "E1 app failed"}, {"web-1", "sidecar", "E2 sidecar failed"}}},
		{"one container matches", []string{"sidecar"}, []faillogMatch{{"web-1", "sidecar", "E2 sidecar failed"}}},
		{"no match", []string{"^panic"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := faillogCluster(t, "boot\nE1 app failed\n", "E2 sidecar failed\n")
			args := []string{"health", "web", "--all-logs", "5", "-o", "json"}
			for _, p := range tt.patterns {
				args = append(args, "--fail-on-log", p)
			}
			out, err := run(t, c, "prod", args...)
			wantProblems(t, err, tt.want != nil)
			matches, present := decodeLogMatches(t, out)
			if tt.want == nil {
				if present {
					t.Fatalf("logMatches must be omitted without a match:\n%s", out)
				}
				return
			}
			if !present || !slices.Equal(matches, tt.want) {
				t.Fatalf("logMatches = %+v, want %+v:\n%s", matches, tt.want, out)
			}
		})
	}
}

func TestHealthFailOnLogSectionOrder(t *testing.T) {
	t.Parallel()
	c := logsCluster(t)
	c.event("e1", "Warning", "Pod", "web-aaa", "BackOff", "Back-off restarting failed container", "2026-10-18T11:55:00Z", 3)
	out, err := run(t, c, "prod", "health", "web", "--logs", "2", "--fail-on-log", "^panic")
	wantProblems(t, err, true)
	pods, matches, events := strings.Index(out, "Pods with problems:"), strings.Index(out, "Log matches:"), strings.Index(out, "Warning events")
	if pods < 0 || matches < 0 || events < 0 || pods > matches || matches > events {
		t.Fatalf("want Log matches after Pods with problems and before warning events:\n%s", out)
	}
	if !strings.Contains(logMatchesSection(out), "web-aaa  main       panic: no database\n") {
		t.Fatalf("want the match from the previous run of web-aaa/main:\n%s", out)
	}
}

var faillogFinalLine = regexp.MustCompile(`\[\d{2}:\d{2}:\d{2} \+\S+\] a log line matched --fail-on-log\n$`)

func TestHealthWaitFailOnLogStopsAtFirstMatch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{"logs", []string{"--logs", "5"}},
		{"logs with tail", []string{"--logs", "5", "--tail"}},
		{"all-logs with tail", []string{"--all-logs", "5", "--tail"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := recoveringCluster(t)
			args := append([]string{"health", "web", "--wait", "--fail-on-log", "FATAL"}, tt.args...)
			r := runWait(t, c, func(n int, _ *Clients) {
				if n == 1 {
					c.setLog("web-aaa/main!previous", "starting\npanic: no database\nFATAL: migration failed\n")
				}
			}, args...)
			wantProblems(t, r.err, true)
			if len(r.sleeps) != 1 {
				t.Errorf("want to stop at the poll that saw the match (1 pause), got %d pauses", len(r.sleeps))
			}
			if !faillogFinalLine.MatchString(r.out) || strings.Contains(r.out, "timed out") {
				t.Fatalf("want the final 'a log line matched --fail-on-log' line instead of a timeout:\n%s", r.out)
			}
			if !strings.Contains(logMatchesSection(r.out), "web-aaa  main       FATAL: migration failed\n") {
				t.Fatalf("want the matching line in the printed state:\n%s", r.out)
			}
		})
	}
}

func TestHealthWaitFailOnLogMatchOnFirstPoll(t *testing.T) {
	t.Parallel()
	c := recoveringCluster(t)
	r := runWait(t, c, nil, "health", "web", "--wait", "--logs", "5", "--fail-on-log", "^panic")
	wantProblems(t, r.err, true)
	if len(r.sleeps) != 0 || !faillogFinalLine.MatchString(r.out) || strings.Contains(r.out, "timed out") {
		t.Fatalf("a match on the first poll must stop at once, got %d pauses:\n%s", len(r.sleeps), r.out)
	}
}

func TestHealthWaitFailOnLogJSON(t *testing.T) {
	t.Parallel()
	c := recoveringCluster(t)
	r := runWait(t, c, func(n int, _ *Clients) {
		if n == 1 {
			c.setLog("web-aaa/main!previous", "starting\nFATAL: migration failed\n")
		}
	}, "health", "web", "--wait", "--logs", "5", "--fail-on-log", "FATAL", "-o", "json")
	wantProblems(t, r.err, true)
	if len(r.sleeps) != 1 {
		t.Errorf("want to stop at the poll that saw the match (1 pause), got %d pauses", len(r.sleeps))
	}
	matches, _ := decodeLogMatches(t, r.out)
	if want := []faillogMatch{{"web-aaa", "main", "FATAL: migration failed"}}; !slices.Equal(matches, want) {
		t.Fatalf("logMatches = %+v, want %+v:\n%s", matches, want, r.out)
	}
}

func TestHealthWaitFailOnLogHealthyWithoutMatch(t *testing.T) {
	t.Parallel()
	c := recoveringCluster(t)
	r := runWait(t, c, func(n int, cl *Clients) {
		if n == 1 {
			setDeployment(t, cl, deploymentDoc("web", 3, 3, 3, 3, 3, 3))
			deletePod(t, cl, "web-aaa")
		}
	}, "health", "web", "--wait", "--logs", "5", "--fail-on-log", "FATAL")
	wantProblems(t, r.err, false)
	if len(r.sleeps) != 1 || !strings.Contains(r.out, "] healthy") || strings.Contains(r.out, "matched") || strings.Contains(r.out, "Log matches") {
		t.Fatalf("a release that heals without a match exits 0, got %d pauses:\n%s", len(r.sleeps), r.out)
	}
}
