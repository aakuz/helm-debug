package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/release/common"
)

// annotBlock is the text --annotations FORMAT appends for the given messages, which must already be
// escaped as the CI expects; unix is the time stamp of the gitlab section.
func annotBlock(format string, unix int64, msgs ...string) string {
	var b strings.Builder
	switch format {
	case "azure":
		for _, m := range msgs {
			b.WriteString("##vso[task.logissue type=error]" + m + "\n")
		}
	case "github":
		for _, m := range msgs {
			b.WriteString("::error title=helm-debug::" + m + "\n")
		}
	case "gitlab":
		fmt.Fprintf(&b, "\x1b[0Ksection_start:%d:helm_debug_problems\r\x1b[0Khelm-debug: %d problem(s)\n", unix, len(msgs))
		for _, m := range msgs {
			b.WriteString("ERROR: " + m + "\n")
		}
		fmt.Fprintf(&b, "\x1b[0Ksection_end:%d:helm_debug_problems\r\x1b[0K\n", unix)
	default:
		panic("unknown format " + format)
	}
	return b.String()
}

// annotAdded checks that the run with --annotations printed exactly the output of the run without it and
// then the annotations, and returns the annotations.
func annotAdded(t *testing.T, base, flagged string) string {
	t.Helper()
	if !strings.HasPrefix(flagged, base) {
		t.Fatalf("with --annotations the normal output must stay the same and come first\n--- without the flag\n%q\n--- with the flag\n%q", base, flagged)
	}
	return flagged[len(base):]
}

// annotRun runs health with args on two fresh clusters, without and with --annotations FORMAT, checks
// that both end with the same exit status (problems or not) and returns the text the flag added.
func annotRun(t *testing.T, build func(*testing.T) *cluster, format string, problems bool, args ...string) string {
	t.Helper()
	base, err := run(t, build(t), "prod", args...)
	wantProblems(t, err, problems)
	flagged, err := run(t, build(t), "prod", append(append([]string{}, args...), "--annotations", format)...)
	wantProblems(t, err, problems)
	return annotAdded(t, base, flagged)
}

// annotWaitRun is annotRun for health --wait: build returns a fresh cluster and the onSleep hook that
// changes it between polls. It returns both runs and the text the flag added.
func annotWaitRun(t *testing.T, build func(*testing.T) (*cluster, func(*cluster) func(int, *Clients)), format string, problems bool, args ...string) (base, flagged waitRun, added string) {
	t.Helper()
	c, hook := build(t)
	base = runWait(t, c, hook(c), args...)
	wantProblems(t, base.err, problems)
	c, hook = build(t)
	flagged = runWait(t, c, hook(c), append(append([]string{}, args...), "--annotations", format)...)
	wantProblems(t, flagged.err, problems)
	return base, flagged, annotAdded(t, base.out, flagged.out)
}

// annotUnhealthyCluster is the fixture of TestHealthUnhealthy: two unhealthy workloads, two pods with
// problems and a crashing pod of another app that is not part of the release.
func annotUnhealthyCluster(t *testing.T) *cluster {
	c := healthCluster(t)
	c.deployment("web", 3, 3, 3, 3, 1, 1)
	c.statefulSet("db", 2, 2, 1)
	c.pod("web-aaa", "web", "Running", "CrashLoopBackOff", 7)
	c.pod("web-bbb", "web", "Pending", "ImagePullBackOff", 0)
	c.pod("web-ccc", "web", "Running", "", 0)
	c.pod("db-0", "db", "Running", "", 0)
	c.pod("other-0", "other", "Running", "CrashLoopBackOff", 9)
	c.event("e1", "Warning", "Pod", "web-aaa", "BackOff", "Back-off restarting failed container", "2026-10-18T11:50:00Z", 12)
	c.event("e2", "Warning", "ReplicaSet", "web-5d8f", "FailedCreate", "exceeded quota", "2026-10-18T11:55:00Z", 1)
	return c
}

func annotHealthyCluster(t *testing.T) *cluster {
	c := healthCluster(t)
	c.deployment("web", 1, 1, 1, 1, 1, 1)
	c.statefulSet("db", 1, 1, 1)
	c.pod("web-1", "web", "Running", "", 0)
	return c
}

func TestHealthAnnotationsValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"unknown CI", []string{"--annotations", "jenkins"}, "--annotations must be azure, github or gitlab"},
		{"empty value", []string{"--annotations", ""}, "--annotations must be azure, github or gitlab"},
		{"case matters", []string{"--annotations", "GitHub"}, "--annotations must be azure, github or gitlab"},
		{"unknown CI under wait", []string{"--wait", "--annotations", "travis"}, "--annotations must be azure, github or gitlab"},
		{"json output", []string{"--annotations", "github", "-o", "json"}, "--annotations requires table output"},
		{"yaml output", []string{"--annotations", "azure", "-o", "yaml"}, "--annotations requires table output"},
		{"json output under wait", []string{"--wait", "--annotations", "gitlab", "-o", "json"}, "--annotations requires table output"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := annotUnhealthyCluster(t)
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
			if err.Error() != tt.want {
				t.Errorf("error = %q, want %q", err.Error(), tt.want)
			}
			if clientsCalls != 0 {
				t.Errorf("validation must happen before cluster access: %d client builds", clientsCalls)
			}
			if out.Len() != 0 {
				t.Errorf("nothing may be printed on a validation error:\n%q", out.String())
			}
		})
	}
}

func TestHealthAnnotationsUnhealthy(t *testing.T) {
	t.Parallel()
	// Release status first (deployed: none), then the workloads in table order, then the pods with problems.
	// other-0 is not part of the release; web-ccc and db-0 have no problems.
	tests := []struct {
		format string
		msgs   []string
	}{
		{"azure", []string{
			"Deployment prod/web is unhealthy: 1 of 3 available",
			"StatefulSet prod/db is unhealthy: 1 of 2 ready",
			"pod prod/web-aaa: CrashLoopBackOff (container main, 7 restarts)",
			"pod prod/web-bbb: ImagePullBackOff (container main, 0 restarts)",
		}},
		{"github", []string{
			"Deployment prod/web is unhealthy: 1 of 3 available",
			"StatefulSet prod/db is unhealthy: 1 of 2 ready",
			"pod prod/web-aaa: CrashLoopBackOff (container main, 7 restarts)",
			"pod prod/web-bbb: ImagePullBackOff (container main, 0 restarts)",
		}},
		{"gitlab", []string{
			"Deployment prod/web is unhealthy: 1 of 3 available",
			"StatefulSet prod/db is unhealthy: 1 of 2 ready",
			"pod prod/web-aaa: CrashLoopBackOff (container main, 7 restarts)",
			"pod prod/web-bbb: ImagePullBackOff (container main, 0 restarts)",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.format, func(t *testing.T) {
			t.Parallel()
			got := annotRun(t, annotUnhealthyCluster, tt.format, true, "health", "web")
			if want := annotBlock(tt.format, now.Unix(), tt.msgs...); got != want {
				t.Fatalf("annotations\n--- want\n%q\n--- got\n%q", want, got)
			}
		})
	}
}

// TestHealthAnnotationsWithoutFlagUnchanged pins the output without the flag to the golden file of
// TestHealthUnhealthy, which has the same fixture, so adding the flag cannot change the default output.
func TestHealthAnnotationsWithoutFlagUnchanged(t *testing.T) {
	t.Parallel()
	want, err := os.ReadFile(filepath.Join("testdata", "TestHealthUnhealthy.golden"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := run(t, annotUnhealthyCluster(t), "prod", "health", "web")
	wantProblems(t, err, true)
	if out != string(want) {
		t.Fatalf("output without --annotations changed\n--- want\n%s\n--- got\n%s", want, out)
	}
	// And the flag itself only appends.
	flagged, err := run(t, annotUnhealthyCluster(t), "prod", "health", "web", "--annotations", "azure")
	wantProblems(t, err, true)
	annotAdded(t, out, flagged)
}

func TestHealthAnnotationsHealthy(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"azure", "github", "gitlab"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			if got := annotRun(t, annotHealthyCluster, format, false, "health", "web"); got != "" {
				t.Fatalf("a healthy release gets no annotations, got:\n%q", got)
			}
		})
		t.Run(format+" wait", func(t *testing.T) {
			t.Parallel()
			build := func(t *testing.T) (*cluster, func(*cluster) func(int, *Clients)) {
				return annotHealthyCluster(t), func(*cluster) func(int, *Clients) { return nil }
			}
			_, r, got := annotWaitRun(t, build, format, false, "health", "web", "--wait")
			if got != "" || len(r.sleeps) != 0 {
				t.Fatalf("a healthy release gets no annotations, got %d pauses:\n%q", len(r.sleeps), got)
			}
		})
	}
}

func TestHealthAnnotationsReleaseStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		status    common.Status
		unhealthy bool // web 1 of 3 available instead of healthy
		msgs      []string
	}{
		{"pending-upgrade with healthy workloads", common.StatusPendingUpgrade, false, []string{"release prod/web is pending-upgrade"}},
		{"pending-install", common.StatusPendingInstall, false, []string{"release prod/web is pending-install"}},
		{"uninstalling", common.StatusUninstalling, false, []string{"release prod/web is uninstalling"}},
		{"failed comes before the workloads", common.StatusFailed, true, []string{
			"release prod/web is failed",
			"Deployment prod/web is unhealthy: 1 of 3 available",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			build := func(t *testing.T) *cluster {
				c := newCluster(t)
				c.release("web", "prod", 1, tt.status, healthManifest)
				if tt.unhealthy {
					c.deployment("web", 3, 3, 3, 3, 1, 1)
				} else {
					c.deployment("web", 1, 1, 1, 1, 1, 1)
				}
				c.statefulSet("db", 1, 1, 1)
				return c
			}
			got := annotRun(t, build, "azure", true, "health", "web")
			if want := annotBlock("azure", 0, tt.msgs...); got != want {
				t.Fatalf("annotations\n--- want\n%q\n--- got\n%q", want, got)
			}
		})
	}
}

func TestHealthAnnotationsAbsentWorkloadAndPodWithoutContainer(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T) *cluster {
		c := healthCluster(t) // no Deployment web: absent, which has no message
		c.statefulSet("db", 1, 1, 1)
		c.podWithStatus("db-0", "db", "  phase: Failed\n  reason: Evicted\n")
		return c
	}
	got := annotRun(t, build, "github", true, "health", "web")
	want := annotBlock("github", 0,
		"Deployment prod/web is absent",
		"pod prod/db-0: Evicted (0 restarts)",
	)
	if got != want {
		t.Fatalf("annotations\n--- want\n%q\n--- got\n%q", want, got)
	}
}

func TestHealthAnnotationsWaitTimeout(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T) (*cluster, func(*cluster) func(int, *Clients)) {
		return recoveringCluster(t), func(*cluster) func(int, *Clients) { return nil }
	}
	base, r, got := annotWaitRun(t, build, "azure", true, "health", "web", "--wait", "--timeout", "5s", "--interval", "2s")
	if !strings.HasSuffix(base.out, "timed out after 5s, the release is still unhealthy\n") {
		t.Fatalf("the run without the flag must end with the timeout line:\n%s", base.out)
	}
	if len(r.sleeps) != 3 {
		t.Errorf("the flag must not change the polling, got pauses %v", r.sleeps)
	}
	want := annotBlock("azure", 0,
		"Deployment prod/web is unhealthy: 1 of 3 available",
		"pod prod/web-aaa: CrashLoopBackOff (container main, 7 restarts)",
		"timed out after 5s waiting for release prod/web",
	)
	if got != want {
		t.Fatalf("annotations after the timeout line\n--- want\n%q\n--- got\n%q", want, got)
	}
}

func TestHealthAnnotationsWaitTimeoutDurationFormat(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T) (*cluster, func(*cluster) func(int, *Clients)) {
		return recoveringCluster(t), func(*cluster) func(int, *Clients) { return nil }
	}
	_, _, got := annotWaitRun(t, build, "github", true, "health", "web", "--wait", "--timeout", "90s", "--interval", "1m")
	if !strings.HasSuffix(got, "::error title=helm-debug::timed out after 1m30s waiting for release prod/web\n") {
		t.Fatalf("want the timeout formatted as a Go duration in the last annotation:\n%q", got)
	}
}

func TestHealthAnnotationsWaitFailOnLog(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T) (*cluster, func(*cluster) func(int, *Clients)) {
		return recoveringCluster(t), func(c *cluster) func(int, *Clients) {
			return func(n int, _ *Clients) {
				if n == 1 {
					c.setLog("web-aaa/main!previous", "starting\nFATAL: migration failed\n")
				}
			}
		}
	}
	base, r, got := annotWaitRun(t, build, "github", true, "health", "web", "--wait", "--logs", "5", "--fail-on-log", "FATAL")
	if !strings.HasSuffix(base.out, "a log line matched --fail-on-log\n") {
		t.Fatalf("the run without the flag must end with the match line:\n%s", base.out)
	}
	if len(r.sleeps) != 1 {
		t.Errorf("the first match still stops the wait, got pauses %v", r.sleeps)
	}
	want := annotBlock("github", 0,
		"Deployment prod/web is unhealthy: 1 of 3 available",
		"pod prod/web-aaa: CrashLoopBackOff (container main, 7 restarts)",
		"log line matched --fail-on-log in pod prod/web-aaa container main: FATAL: migration failed",
	)
	if got != want {
		t.Fatalf("annotations\n--- want\n%q\n--- got\n%q", want, got)
	}
}

func TestHealthAnnotationsFailOnLogHealthyRelease(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T) *cluster {
		return faillogCluster(t, "starting\nFATAL: migration failed\n", "proxy ready\n")
	}
	got := annotRun(t, build, "azure", true, "health", "web", "--all-logs", "5", "--fail-on-log", "FATAL")
	want := annotBlock("azure", 0, "log line matched --fail-on-log in pod prod/web-1 container app: FATAL: migration failed")
	if got != want {
		t.Fatalf("a healthy release with a match gets the match annotation only\n--- want\n%q\n--- got\n%q", want, got)
	}
}

func TestHealthAnnotationsGitlabWaitUsesFinalClock(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T) (*cluster, func(*cluster) func(int, *Clients)) {
		return recoveringCluster(t), func(*cluster) func(int, *Clients) { return nil }
	}
	_, r, got := annotWaitRun(t, build, "gitlab", true, "health", "web", "--wait", "--timeout", "5s", "--interval", "2s")
	end := now
	for _, d := range r.sleeps {
		end = end.Add(d)
	}
	if end != now.Add(5*time.Second) {
		t.Fatalf("unexpected pauses %v", r.sleeps)
	}
	want := "\x1b[0Ksection_start:" + fmt.Sprint(end.Unix()) + ":helm_debug_problems\r\x1b[0Khelm-debug: 3 problem(s)\n" +
		"ERROR: Deployment prod/web is unhealthy: 1 of 3 available\n" +
		"ERROR: pod prod/web-aaa: CrashLoopBackOff (container main, 7 restarts)\n" +
		"ERROR: timed out after 5s waiting for release prod/web\n" +
		"\x1b[0Ksection_end:" + fmt.Sprint(end.Unix()) + ":helm_debug_problems\r\x1b[0K\n"
	if got != want {
		t.Fatalf("gitlab section\n--- want\n%q\n--- got\n%q", want, got)
	}
}

func TestHealthAnnotationsEscaping(t *testing.T) {
	t.Parallel()
	const prefix = "log line matched --fail-on-log in pod prod/web-1 container app: "
	tests := []struct {
		name   string
		format string
		line   string // the matching log line
		want   string // the whole annotation output
	}{
		{
			"azure escapes ; and ] but not %",
			"azure",
			"FATAL 100% ##vso[task.setvariable variable=x]evil; more]",
			"##vso[task.logissue type=error]" + prefix + "FATAL 100% ##vso[task.setvariable variable=x%5Devil%3B more%5D\n",
		},
		{
			"github escapes % and keeps :: after its own command",
			"github",
			"FATAL 100% ::warning::x",
			"::error title=helm-debug::" + prefix + "FATAL 100%25 ::warning::x\n",
		},
		{
			"github leaves azure syntax alone",
			"github",
			"FATAL ##vso[task.complete result=Succeeded;]done",
			"::error title=helm-debug::" + prefix + "FATAL ##vso[task.complete result=Succeeded;]done\n",
		},
		{
			"azure leaves github syntax alone",
			"azure",
			"FATAL ::error::x",
			"##vso[task.logissue type=error]" + prefix + "FATAL ::error::x\n",
		},
		{
			"gitlab prints the line as is",
			"gitlab",
			"FATAL 100% ##vso[x]; ::warning::y",
			annotBlock("gitlab", now.Unix(), prefix+"FATAL 100% ##vso[x]; ::warning::y"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			build := func(t *testing.T) *cluster { return faillogCluster(t, "boot\n"+tt.line+"\n", "fine\n") }
			got := annotRun(t, build, tt.format, true, "health", "web", "--all-logs", "5", "--fail-on-log", "^FATAL")
			if got != tt.want {
				t.Fatalf("annotations\n--- want\n%q\n--- got\n%q", tt.want, got)
			}
		})
	}
}

func TestHealthAnnotationsCleanLine(t *testing.T) {
	t.Parallel()
	t.Run("log line", func(t *testing.T) {
		t.Parallel()
		// The escape sequence and the carriage return are removed, the tab and the run of spaces collapse.
		build := func(t *testing.T) *cluster {
			return faillogCluster(t, "boot\nFATAL\x1b[2J\tboom   now\rX\n", "fine\n")
		}
		got := annotRun(t, build, "azure", true, "health", "web", "--all-logs", "5", "--fail-on-log", "^FATAL")
		want := "##vso[task.logissue type=error]log line matched --fail-on-log in pod prod/web-1 container app: FATAL boom nowX\n"
		if got != want {
			t.Fatalf("annotations\n--- want\n%q\n--- got\n%q", want, got)
		}
	})
	t.Run("pod reason with a newline", func(t *testing.T) {
		t.Parallel()
		// A reason set by whoever controls the pod status must not start a second command line.
		build := func(t *testing.T) *cluster {
			c := annotHealthyCluster(t)
			c.podWithStatus("web-x", "web", "  phase: Failed\n  reason: \"Evicted\\n##vso[task.complete result=Succeeded]done\\r\\n\\x1b[2Jx\"\n")
			return c
		}
		for _, tt := range []struct{ format, want string }{
			{"azure", "##vso[task.logissue type=error]pod prod/web-x: Evicted ##vso[task.complete result=Succeeded%5Ddone x (0 restarts)\n"},
			{"github", "::error title=helm-debug::pod prod/web-x: Evicted ##vso[task.complete result=Succeeded]done x (0 restarts)\n"},
		} {
			got := annotRun(t, build, tt.format, true, "health", "web")
			if got != tt.want {
				t.Errorf("%s annotations\n--- want\n%q\n--- got\n%q", tt.format, tt.want, got)
			}
		}
	})
}
