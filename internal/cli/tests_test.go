package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/release/common"
	rspb "helm.sh/helm/v4/pkg/release/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"

	"github.com/aakuz/helm-debug/internal/helm"
)

// Issue #67: `helm-debug tests RELEASE` lists the helm.sh/hook: test Pods and Jobs of a revision.

// testsHook is a hook of kind Pod or Job (or any other kind, to check it is ignored) with the given
// events, test by default. An empty phase means the hook has never run.
func testsHook(name, kind string, phase rspb.HookPhase, events ...rspb.HookEvent) *rspb.Hook {
	if len(events) == 0 {
		events = []rspb.HookEvent{rspb.HookTest}
	}
	apiVersion := "v1"
	if kind == "Job" {
		apiVersion = "batch/v1"
	}
	h := &rspb.Hook{
		Name: name, Kind: kind, Events: events,
		Manifest: fmt.Sprintf("apiVersion: %s\nkind: %s\nmetadata:\n  name: %s\n", apiVersion, kind, name),
	}
	if phase != "" {
		h.LastRun = rspb.HookExecution{Phase: phase, StartedAt: now.Add(-2 * time.Minute)}
		if phase == rspb.HookPhaseSucceeded || phase == rspb.HookPhaseFailed {
			h.LastRun.CompletedAt = now.Add(-time.Minute)
		}
	}
	return h
}

// testsCluster has release prod/web revision 3 with the given hooks; Pods are served by the fake API.
func testsCluster(t *testing.T, hooks ...*rspb.Hook) *cluster {
	c := newCluster(t)
	c.extraKinds = []kindInfo{podKind}
	c.release("web", "prod", 3, common.StatusDeployed, "", hooks...)
	return c
}

// testPodDoc is a live pod labelled app: app. created and start are RFC 3339 times (empty for none);
// statuses are YAML flow mappings of its containers, initStatuses of its init containers.
func testPodDoc(name, app, created, phase, start string, initStatuses []string, statuses ...string) string {
	md := fmt.Sprintf("name: %s, namespace: prod, labels: {app: %s}", name, app)
	if created != "" {
		md += fmt.Sprintf(", creationTimestamp: %q", created)
	}
	doc := fmt.Sprintf("apiVersion: v1\nkind: Pod\nmetadata: {%s}\nstatus:\n  phase: %s\n", md, phase)
	if start != "" {
		doc += fmt.Sprintf("  startTime: %q\n", start)
	}
	if len(initStatuses) > 0 {
		doc += "  initContainerStatuses:\n"
		for _, s := range initStatuses {
			doc += "  - " + s + "\n"
		}
	}
	if len(statuses) > 0 {
		doc += "  containerStatuses:\n"
		for _, s := range statuses {
			doc += "  - " + s + "\n"
		}
	}
	return doc
}

// terminatedCS is a container that exited with code at finished.
func terminatedCS(name string, code int, started, finished string) string {
	reason := "Completed"
	if code != 0 {
		reason = "Error"
	}
	return fmt.Sprintf("{name: %s, ready: false, restartCount: 0, state: {terminated: {exitCode: %d, reason: %s, startedAt: %q, finishedAt: %q}}}",
		name, code, reason, started, finished)
}

// runningCS is a container running since started.
func runningCS(name, started string) string {
	return fmt.Sprintf("{name: %s, ready: true, restartCount: 0, state: {running: {startedAt: %q}}}", name, started)
}

// waitingCS is a container that has not started.
func waitingCS(name, reason string) string {
	return fmt.Sprintf("{name: %s, ready: false, restartCount: 0, state: {waiting: {reason: %s}}}", name, reason)
}

// withLastTerminated adds to the container status cs a previous run that exited with code, as the
// kubelet reports a restarted container (lastState); restartCount stays as cs has it.
func withLastTerminated(cs string, code int) string {
	return strings.TrimSuffix(cs, "}") + fmt.Sprintf(
		", lastState: {terminated: {exitCode: %d, reason: Error, startedAt: \"2026-10-18T11:59:01Z\", finishedAt: \"2026-10-18T11:59:05Z\"}}}", code)
}

type testsLogJSON struct {
	Pod       string   `json:"pod"`
	Container string   `json:"container"`
	Previous  bool     `json:"previous"`
	Lines     []string `json:"lines"`
	Error     string   `json:"error"`
}

type testRowJSON struct {
	Name            string         `json:"name"`
	Kind            string         `json:"kind"`
	Namespace       string         `json:"namespace"`
	Result          string         `json:"result"`
	Phase           string         `json:"phase"`
	Status          string         `json:"status"`
	DurationSeconds int            `json:"durationSeconds"`
	ExitCode        *int           `json:"exitCode"`
	Active          int            `json:"active"`
	Failed          int            `json:"failed"`
	Error           string         `json:"error"`
	Logs            []testsLogJSON `json:"logs"`
}

type testsJSON struct {
	Release   string        `json:"release"`
	Namespace string        `json:"namespace"`
	Revision  int           `json:"revision"`
	Tests     []testRowJSON `json:"tests"`
	Events    []struct {
		Object  string `json:"object"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"events"`
	EventsError string `json:"eventsError"`
}

// testsJSONRun runs `tests -o json ARGS` and decodes the result twice: typed, and as raw maps of the
// test rows so omitted fields can be told from zero ones.
func testsJSONRun(t *testing.T, c *cluster, args ...string) (testsJSON, []map[string]any, error) {
	t.Helper()
	out, err := run(t, c, "prod", append([]string{"tests", "-o", "json"}, args...)...)
	return decodeTests(t, out), rawTests(t, out), err
}

func decodeTests(t *testing.T, out string) testsJSON {
	t.Helper()
	var res testsJSON
	if jerr := json.Unmarshal([]byte(out), &res); jerr != nil {
		t.Fatalf("bad json: %v\n%s", jerr, out)
	}
	return res
}

func rawTests(t *testing.T, out string) []map[string]any {
	t.Helper()
	var raw struct {
		Tests []map[string]any `json:"tests"`
	}
	if jerr := json.Unmarshal([]byte(out), &raw); jerr != nil {
		t.Fatalf("bad json: %v\n%s", jerr, out)
	}
	return raw.Tests
}

// testCell returns the trimmed cell of column col in the table row of the test named name; columns are
// cut at the offsets of the header line, which starts with NAME.
func testCell(t *testing.T, out, name, col string) string {
	t.Helper()
	header := hookLine(t, out, "NAME")
	row := hookLine(t, out, name)
	cols := []string{"NAME", "KIND", "RESULT", "DURATION", "EXIT", "DETAILS"}
	i := slices.Index(cols, col)
	start := strings.Index(header, col)
	if i < 0 || start < 0 {
		t.Fatalf("no column %q in header %q", col, header)
	}
	end := len(row)
	if i+1 < len(cols) {
		if next := strings.Index(header, cols[i+1]); next >= 0 {
			end = min(next, len(row))
		}
	}
	if start >= len(row) {
		return ""
	}
	// table.add prints an empty cell as "-"; a blank cell and "-" both count as empty.
	if cell := strings.TrimSpace(row[start:end]); cell != "-" {
		return cell
	}
	return ""
}

func intp(n int) *int { return &n }

func exitString(p *int) string {
	if p == nil {
		return "<omitted>"
	}
	return fmt.Sprint(*p)
}

func TestTestsNoTestHooks(t *testing.T) {
	t.Parallel()
	c := testsCluster(t, jobHook("migrate", rspb.HookPhaseSucceeded, 0))
	c.yaml(jobDoc("migrate", "", `succeeded: 1, conditions: [{type: Complete, status: "True"}]`))
	out, err := run(t, c, "prod", "tests", "web")
	wantProblems(t, err, false)
	if !strings.Contains(out, "Release prod/web revision 3") || !strings.Contains(out, "This revision has no test hooks") {
		t.Fatalf("out:\n%s", out)
	}
	res, _, err := testsJSONRun(t, c, "web")
	wantProblems(t, err, false)
	if res.Release != "web" || res.Namespace != "prod" || res.Revision != 3 || len(res.Tests) != 0 {
		t.Fatalf("res = %+v", res)
	}
}

func TestTestsUnknownRelease(t *testing.T) {
	t.Parallel()
	_, err := run(t, newCluster(t), "prod", "tests", "nope")
	if !errors.Is(err, helm.ErrReleaseNotFound) {
		t.Fatalf("want ErrReleaseNotFound, got %v", err)
	}
}

func TestTestsSelectionAndOrder(t *testing.T) {
	t.Parallel()
	bPod := testsHook("b-pod", "Pod", "")
	bPod.Weight = -1
	c := testsCluster(t,
		testsHook("a-pod", "Pod", ""),
		jobHook("migrate", rspb.HookPhaseSucceeded, -5), // pre/post-upgrade: not a test
		testsHook("a-job", "Job", ""),
		testsHook("web-test-config", "ConfigMap", ""),                                     // a test ConfigMap is not a test
		testsHook("legacy", "Pod", "", rspb.HookEvent("test-success")),                    // Helm 2 event name
		testsHook("both", "Pod", "", rspb.HookPostInstall, rspb.HookTest),                 // test among other events
		testsHook("install-check", "Pod", "", rspb.HookPostInstall, rspb.HookPostUpgrade), // not a test
		bPod,
	)
	res, _, err := testsJSONRun(t, c, "web")
	wantProblems(t, err, false) // never-run tests are not problems
	var got []string
	for _, r := range res.Tests {
		got = append(got, r.Kind+"/"+r.Name)
	}
	want := []string{"Pod/b-pod", "Job/a-job", "Pod/a-pod", "Pod/both", "Pod/legacy"}
	if !slices.Equal(got, want) {
		t.Fatalf("tests = %v, want %v (weight, then kind, then name; Pods and Jobs with a test event only)", got, want)
	}
	out, err := run(t, c, "prod", "tests", "web")
	wantProblems(t, err, false)
	for _, s := range []string{"migrate", "web-test-config", "install-check"} {
		if strings.Contains(out, s) {
			t.Errorf("non-test hook %q listed:\n%s", s, out)
		}
	}
}

func TestTestsPod(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		pod          string
		wantResult   string
		wantStatus   string
		wantDuration int
		wantExit     *int
		wantProblems bool
		wantCells    map[string]string
	}{
		{
			name: "succeeded",
			pod: testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Succeeded", "2026-10-18T11:59:00Z", nil,
				terminatedCS("main", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:30Z")),
			wantResult: "succeeded", wantStatus: "present", wantDuration: 30, wantExit: intp(0),
			wantCells: map[string]string{"KIND": "Pod", "RESULT": "succeeded", "DURATION": "30s", "EXIT": "0", "DETAILS": ""},
		},
		{
			name: "failed",
			pod: testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Failed", "2026-10-18T11:59:00Z", nil,
				terminatedCS("main", 1, "2026-10-18T11:59:01Z", "2026-10-18T11:59:12Z")),
			wantResult: "failed", wantStatus: "present", wantDuration: 12, wantExit: intp(1), wantProblems: true,
			wantCells: map[string]string{"RESULT": "failed", "DURATION": "12s", "EXIT": "1"},
		},
		{
			name: "running: duration up to now, no exit code",
			pod: testPodDoc("web-test", "web-test", "2026-10-18T11:59:50Z", "Running", "2026-10-18T11:59:55Z", nil,
				runningCS("main", "2026-10-18T11:59:56Z")),
			wantResult: "running", wantStatus: "running", wantDuration: 5, wantProblems: true,
			wantCells: map[string]string{"RESULT": "running", "DURATION": "5s", "EXIT": ""},
		},
		{
			name: "pending pod is running",
			pod: testPodDoc("web-test", "web-test", "2026-10-18T11:59:50Z", "Pending", "", nil,
				waitingCS("main", "ContainerCreating")),
			wantResult: "running", wantStatus: "running", wantProblems: true,
			wantCells: map[string]string{"RESULT": "running", "DURATION": "", "EXIT": ""},
		},
		{
			name: "first non-zero exit code of the regular containers",
			pod: testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Failed", "2026-10-18T11:59:00Z", nil,
				terminatedCS("main", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:10Z"),
				terminatedCS("sidecar", 2, "2026-10-18T11:59:01Z", "2026-10-18T11:59:40Z")),
			wantResult: "failed", wantStatus: "present", wantDuration: 40, wantExit: intp(2), wantProblems: true,
			wantCells: map[string]string{"DURATION": "40s", "EXIT": "2"},
		},
		{
			name: "init container exit code is not the test's",
			pod: testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Failed", "", // no start time: duration omitted, so the case is only about the exit code
				[]string{terminatedCS("init", 3, "2026-10-18T11:59:01Z", "2026-10-18T11:59:05Z")},
				waitingCS("main", "PodInitializing")),
			wantResult: "failed", wantStatus: "present", wantProblems: true,
			wantCells: map[string]string{"RESULT": "failed", "EXIT": ""},
		},
		{
			name: "restarted container: exit code of its last run",
			pod: testPodDoc("web-test", "web-test", "2026-10-18T11:59:50Z", "Running", "2026-10-18T11:59:55Z", nil,
				withLastTerminated(runningCS("main", "2026-10-18T11:59:56Z"), 137)),
			wantResult: "running", wantStatus: "running", wantDuration: 5, wantExit: intp(137), wantProblems: true,
			wantCells: map[string]string{"RESULT": "running", "EXIT": "137"},
		},
		{
			name: "current terminated state wins over the last run",
			pod: testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Succeeded", "2026-10-18T11:59:00Z", nil,
				withLastTerminated(terminatedCS("main", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:30Z"), 1)),
			wantResult: "succeeded", wantStatus: "present", wantDuration: 30, wantExit: intp(0),
			wantCells: map[string]string{"RESULT": "succeeded", "EXIT": "0"},
		},
		{
			name: "first non-zero over current and last-run codes in container order",
			pod: testPodDoc("web-test", "web-test", "2026-10-18T11:59:50Z", "Running", "2026-10-18T11:59:55Z", nil,
				terminatedCS("main", 0, "2026-10-18T11:59:56Z", "2026-10-18T11:59:58Z"),
				withLastTerminated(waitingCS("sidecar", "CrashLoopBackOff"), 3)),
			wantResult: "running", wantStatus: "running", wantDuration: 5, wantExit: intp(3), wantProblems: true,
			wantCells: map[string]string{"EXIT": "3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := testsCluster(t, testsHook("web-test", "Pod", rspb.HookPhaseRunning))
			c.yaml(tt.pod)

			res, raw, err := testsJSONRun(t, c, "web")
			wantProblems(t, err, tt.wantProblems)
			if len(res.Tests) != 1 {
				t.Fatalf("tests = %+v", res.Tests)
			}
			r := res.Tests[0]
			if r.Name != "web-test" || r.Kind != "Pod" || r.Namespace != "prod" || r.Result != tt.wantResult || r.Status != tt.wantStatus ||
				r.Phase != "Running" || r.DurationSeconds != tt.wantDuration || exitString(r.ExitCode) != exitString(tt.wantExit) {
				t.Errorf("row = %+v exitCode %s, want result %q status %q phase Running duration %d exitCode %s",
					r, exitString(r.ExitCode), tt.wantResult, tt.wantStatus, tt.wantDuration, exitString(tt.wantExit))
			}
			if _, ok := raw[0]["exitCode"]; ok != (tt.wantExit != nil) {
				t.Errorf("exitCode present = %t, want %t: %v", ok, tt.wantExit != nil, raw[0])
			}
			if _, ok := raw[0]["durationSeconds"]; ok != (tt.wantDuration != 0) {
				t.Errorf("durationSeconds present = %t, want %t: %v", ok, tt.wantDuration != 0, raw[0])
			}

			out, err := run(t, c, "prod", "tests", "web")
			wantProblems(t, err, tt.wantProblems)
			for col, want := range tt.wantCells {
				if got := testCell(t, out, "web-test", col); got != want {
					t.Errorf("%s = %q, want %q:\n%s", col, got, want, out)
				}
			}
		})
	}
}

func TestTestsTableHeader(t *testing.T) {
	t.Parallel()
	c := testsCluster(t, testsHook("web-test", "Pod", rspb.HookPhaseSucceeded))
	c.yaml(testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Succeeded", "2026-10-18T11:59:00Z", nil,
		terminatedCS("main", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:30Z")))
	out, err := run(t, c, "prod", "tests", "web")
	wantProblems(t, err, false)
	if !strings.HasPrefix(out, "Release prod/web revision 3\n\n") {
		t.Errorf("want the release line first:\n%s", out)
	}
	if got := strings.Fields(hookLine(t, out, "NAME")); !slices.Equal(got, []string{"NAME", "KIND", "RESULT", "DURATION", "EXIT", "DETAILS"}) {
		t.Errorf("header = %q", got)
	}
}

// jobTestCluster has test Job web-job with the given status and pods.
func jobTestCluster(t *testing.T, status string, pods ...string) *cluster {
	c := testsCluster(t, testsHook("web-job", "Job", rspb.HookPhaseRunning))
	c.yaml(jobDoc("web-job", "backoffLimit: 2", status))
	for _, p := range pods {
		c.yaml(p)
	}
	c.pod("other-0", "other", "Failed", "", 0) // not a pod of the Job
	return c
}

func TestTestsJob(t *testing.T) {
	t.Parallel()
	// The older pod web-job-aaa failed; the newest one, created later, decides the exit code.
	failedOld := testPodDoc("web-job-aaa", "web-job", "2026-10-18T11:58:00Z", "Failed", "2026-10-18T11:58:00Z", nil,
		terminatedCS("main", 1, "2026-10-18T11:58:01Z", "2026-10-18T11:58:10Z"))
	tests := []struct {
		name         string
		status       string
		pods         []string
		wantResult   string
		wantStatus   string
		wantDuration int
		wantExit     *int
		wantActive   int
		wantFailed   int
		wantProblems bool
		wantCells    map[string]string
	}{
		{
			name:   "succeeded after a retry",
			status: `succeeded: 1, failed: 1, conditions: [{type: Complete, status: "True"}]`,
			// listed newest first to make sure the order of the list does not decide
			pods: []string{
				testPodDoc("web-job-bbb", "web-job", "2026-10-18T11:59:00Z", "Succeeded", "2026-10-18T11:59:00Z", nil,
					terminatedCS("main", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:20Z")),
				failedOld,
			},
			wantResult: "succeeded", wantStatus: "present", wantDuration: 80, wantExit: intp(0), wantFailed: 1,
			wantCells: map[string]string{"KIND": "Job", "RESULT": "succeeded", "DURATION": "1m", "EXIT": "0", "DETAILS": "active 0, failed 1"},
		},
		{
			name:   "failed",
			status: `failed: 2, conditions: [{type: Failed, status: "True"}]`,
			pods: []string{
				failedOld,
				testPodDoc("web-job-bbb", "web-job", "2026-10-18T11:59:00Z", "Failed", "2026-10-18T11:59:00Z", nil,
					terminatedCS("main", 2, "2026-10-18T11:59:01Z", "2026-10-18T11:59:30Z")),
			},
			wantResult: "failed", wantStatus: "present", wantDuration: 90, wantExit: intp(2), wantFailed: 2, wantProblems: true,
			wantCells: map[string]string{"RESULT": "failed", "DURATION": "1m", "EXIT": "2", "DETAILS": "active 0, failed 2"},
		},
		{
			name:   "running: newest pod not finished",
			status: "active: 1, failed: 1",
			pods: []string{
				failedOld,
				testPodDoc("web-job-bbb", "web-job", "2026-10-18T11:59:50Z", "Running", "2026-10-18T11:59:55Z", nil,
					runningCS("main", "2026-10-18T11:59:56Z")),
			},
			wantResult: "running", wantStatus: "running", wantDuration: 120, wantActive: 1, wantFailed: 1, wantProblems: true,
			wantCells: map[string]string{"RESULT": "running", "DURATION": "2m", "EXIT": "", "DETAILS": "active 1, failed 1"},
		},
		{
			name:   "running: crash-looping pod reports the exit code of its last run",
			status: "active: 1",
			pods: []string{
				testPodDoc("web-job-bbb", "web-job", "2026-10-18T11:59:00Z", "Running", "2026-10-18T11:59:00Z", nil,
					withLastTerminated(waitingCS("main", "CrashLoopBackOff"), 3)),
			},
			wantResult: "running", wantStatus: "running", wantDuration: 60, wantExit: intp(3), wantActive: 1, wantProblems: true,
			wantCells: map[string]string{"RESULT": "running", "EXIT": "3", "DETAILS": "active 1, failed 0"},
		},
		{
			name:   "running: waiting pod without a last run has no exit code",
			status: "active: 1",
			pods: []string{
				testPodDoc("web-job-bbb", "web-job", "2026-10-18T11:59:00Z", "Running", "2026-10-18T11:59:00Z", nil,
					waitingCS("main", "CrashLoopBackOff")),
			},
			wantResult: "running", wantStatus: "running", wantDuration: 60, wantActive: 1, wantProblems: true,
			wantCells: map[string]string{"RESULT": "running", "EXIT": "", "DETAILS": "active 1, failed 0"},
		},
		{
			name:       "complete condition false is running",
			status:     `active: 1, conditions: [{type: Complete, status: "False"}]`,
			wantResult: "running", wantStatus: "running", wantActive: 1, wantProblems: true,
			wantCells: map[string]string{"RESULT": "running", "DETAILS": "active 1, failed 0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := jobTestCluster(t, tt.status, tt.pods...)

			res, raw, err := testsJSONRun(t, c, "web")
			wantProblems(t, err, tt.wantProblems)
			if len(res.Tests) != 1 {
				t.Fatalf("tests = %+v", res.Tests)
			}
			r := res.Tests[0]
			if r.Name != "web-job" || r.Kind != "Job" || r.Result != tt.wantResult || r.Status != tt.wantStatus || r.DurationSeconds != tt.wantDuration ||
				exitString(r.ExitCode) != exitString(tt.wantExit) || r.Active != tt.wantActive || r.Failed != tt.wantFailed {
				t.Errorf("row = %+v exitCode %s, want result %q status %q duration %d exitCode %s active %d failed %d",
					r, exitString(r.ExitCode), tt.wantResult, tt.wantStatus, tt.wantDuration, exitString(tt.wantExit), tt.wantActive, tt.wantFailed)
			}
			if _, ok := raw[0]["exitCode"]; ok != (tt.wantExit != nil) {
				t.Errorf("exitCode present = %t, want %t: %v", ok, tt.wantExit != nil, raw[0])
			}

			out, err := run(t, c, "prod", "tests", "web")
			wantProblems(t, err, tt.wantProblems)
			for col, want := range tt.wantCells {
				if got := testCell(t, out, "web-job", col); got != want {
					t.Errorf("%s = %q, want %q:\n%s", col, got, want, out)
				}
			}
		})
	}
}

func TestTestsAbsent(t *testing.T) {
	t.Parallel()
	const (
		fromRecord = "deleted; result from the release record"
		notCreated = "not created"
	)
	tests := []struct {
		name         string
		kind         string
		phase        rspb.HookPhase
		wantResult   string
		wantDetails  string
		wantProblems bool
	}{
		{"pod deleted after it succeeded", "Pod", rspb.HookPhaseSucceeded, "succeeded", fromRecord, false},
		{"pod deleted after it failed", "Pod", rspb.HookPhaseFailed, "failed", fromRecord, true},
		{"job deleted after it succeeded", "Job", rspb.HookPhaseSucceeded, "succeeded", fromRecord, false},
		{"job deleted after it failed", "Job", rspb.HookPhaseFailed, "failed", fromRecord, true},
		{"pod never run", "Pod", "", "not run", notCreated, false},
		{"job never run", "Job", "", "not run", notCreated, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := testsCluster(t, testsHook("web-test", tt.kind, tt.phase))

			res, raw, err := testsJSONRun(t, c, "web")
			wantProblems(t, err, tt.wantProblems)
			if len(res.Tests) != 1 {
				t.Fatalf("tests = %+v", res.Tests)
			}
			r := res.Tests[0]
			if r.Result != tt.wantResult || r.Status != "absent" || r.Phase != string(tt.phase) || r.ExitCode != nil || r.Error != "" {
				t.Errorf("row = %+v, want result %q status absent phase %q and no exit code", r, tt.wantResult, tt.phase)
			}
			if _, ok := raw[0]["exitCode"]; ok {
				t.Errorf("exitCode of an absent test: %v", raw[0])
			}
			if _, ok := raw[0]["phase"]; ok != (tt.phase != "") {
				t.Errorf("phase present = %t, want %t: %v", ok, tt.phase != "", raw[0])
			}

			out, err := run(t, c, "prod", "tests", "web")
			wantProblems(t, err, tt.wantProblems)
			if got := testCell(t, out, "web-test", "RESULT"); got != tt.wantResult {
				t.Errorf("RESULT = %q, want %q:\n%s", got, tt.wantResult, out)
			}
			if got := testCell(t, out, "web-test", "DETAILS"); got != tt.wantDetails {
				t.Errorf("DETAILS = %q, want %q:\n%s", got, tt.wantDetails, out)
			}
		})
	}
}

func TestTestsLookupError(t *testing.T) {
	t.Parallel()
	c := newCluster(t) // Pods are not served, so looking up the test Pod fails
	c.release("web", "prod", 3, common.StatusDeployed, "", testsHook("web-test", "Pod", rspb.HookPhaseSucceeded))
	res, _, err := testsJSONRun(t, c, "web")
	wantProblems(t, err, true)
	if len(res.Tests) != 1 || res.Tests[0].Result != "error" || res.Tests[0].Error == "" {
		t.Fatalf("tests = %+v, want result error with a message", res.Tests)
	}
	out, err := run(t, c, "prod", "tests", "web")
	wantProblems(t, err, true)
	if got := testCell(t, out, "web-test", "RESULT"); got != "error" {
		t.Errorf("RESULT = %q, want error:\n%s", got, out)
	}
	if got := testCell(t, out, "web-test", "DETAILS"); got == "" {
		t.Errorf("DETAILS must hold the error:\n%s", out)
	}
}

func TestTestsLegacyTestSuccessEvent(t *testing.T) {
	t.Parallel()
	c := testsCluster(t, testsHook("web-test", "Pod", rspb.HookPhaseSucceeded, rspb.HookEvent("test-success")))
	c.yaml(testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Succeeded", "2026-10-18T11:59:00Z", nil,
		terminatedCS("main", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:30Z")))
	res, _, err := testsJSONRun(t, c, "web")
	wantProblems(t, err, false)
	if len(res.Tests) != 1 || res.Tests[0].Name != "web-test" || res.Tests[0].Result != "succeeded" {
		t.Fatalf("tests = %+v", res.Tests)
	}
}

func TestTestsRevision(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.extraKinds = []kindInfo{podKind}
	c.release("web", "prod", 1, common.StatusSuperseded, "", testsHook("old-test", "Pod", rspb.HookPhaseFailed))
	c.release("web", "prod", 2, common.StatusDeployed, "", testsHook("new-test", "Pod", rspb.HookPhaseSucceeded))

	res, _, err := testsJSONRun(t, c, "web")
	wantProblems(t, err, false)
	if res.Revision != 2 || len(res.Tests) != 1 || res.Tests[0].Name != "new-test" {
		t.Fatalf("latest: %+v", res)
	}
	res, _, err = testsJSONRun(t, c, "web", "--revision", "1")
	wantProblems(t, err, true) // old-test failed
	if res.Revision != 1 || len(res.Tests) != 1 || res.Tests[0].Name != "old-test" {
		t.Fatalf("rev 1: %+v", res)
	}
	out, _ := run(t, c, "prod", "tests", "web", "-r", "1")
	if !strings.Contains(out, "Release prod/web revision 1") || !strings.Contains(out, "old-test") || strings.Contains(out, "new-test") {
		t.Fatalf("-r 1:\n%s", out)
	}
}

func TestTestsMixedExitCode(t *testing.T) {
	t.Parallel()
	succeededPod := testPodDoc("ok-test", "ok-test", "2026-10-18T11:58:55Z", "Succeeded", "2026-10-18T11:59:00Z", nil,
		terminatedCS("main", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:30Z"))
	tests := []struct {
		name         string
		extra        *rspb.Hook
		wantProblems bool
	}{
		{"succeeded and not run", testsHook("later-test", "Pod", ""), false},
		{"succeeded and deleted after success", testsHook("gone-test", "Pod", rspb.HookPhaseSucceeded), false},
		{"succeeded and deleted after failure", testsHook("gone-test", "Pod", rspb.HookPhaseFailed), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := testsCluster(t, testsHook("ok-test", "Pod", rspb.HookPhaseSucceeded), tt.extra)
			c.yaml(succeededPod)
			_, err := run(t, c, "prod", "tests", "web")
			wantProblems(t, err, tt.wantProblems)
		})
	}
}

// testEventsCluster has failed test Pod web-test, running test Job web-job with pod web-job-aaa, and
// warning, normal, stale and unrelated events.
func testEventsCluster(t *testing.T) *cluster {
	c := testsCluster(t, testsHook("web-test", "Pod", rspb.HookPhaseFailed), testsHook("web-job", "Job", rspb.HookPhaseRunning))
	c.yaml(testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Failed", "2026-10-18T11:59:00Z", nil,
		terminatedCS("main", 1, "2026-10-18T11:59:01Z", "2026-10-18T11:59:12Z")))
	c.yaml(jobDoc("web-job", "backoffLimit: 2", "active: 1, failed: 1"))
	c.yaml(testPodDoc("web-job-aaa", "web-job", "2026-10-18T11:58:00Z", "Running", "2026-10-18T11:58:00Z", nil,
		runningCS("main", "2026-10-18T11:58:01Z")))
	c.pod("other-0", "other", "Running", "CrashLoopBackOff", 4)
	c.event("e1", "Warning", "Pod", "web-test", "Failed", "test container exited with 1", "2026-10-18T11:59:13Z", 1)
	c.event("e2", "Warning", "Job", "web-job", "BackoffLimitExceeded", "test job retried", "2026-10-18T11:58:00Z", 1)
	c.event("e3", "Warning", "Pod", "web-job-aaa", "BackOff", "test job pod backing off", "2026-10-18T11:55:00Z", 2)
	c.event("e4", "Normal", "Pod", "web-test", "Pulled", "not a warning", "2026-10-18T11:59:00Z", 1)
	c.event("e5", "Warning", "Pod", "other-0", "BackOff", "unrelated pod", "2026-10-18T11:59:00Z", 1)
	c.event("e6", "Warning", "Pod", "web-test", "Failed", "older than the window", "2026-10-18T10:30:00Z", 1)
	return c
}

func TestTestsWarningEvents(t *testing.T) {
	t.Parallel()
	c := testEventsCluster(t)
	res, _, err := testsJSONRun(t, c, "web")
	wantProblems(t, err, true)
	var got []string
	for _, e := range res.Events {
		got = append(got, e.Object+" "+e.Reason)
	}
	slices.Sort(got)
	want := []string{"Job/web-job BackoffLimitExceeded", "Pod/web-job-aaa BackOff", "Pod/web-test Failed"}
	if !slices.Equal(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
	if res.EventsError != "" {
		t.Errorf("eventsError = %q", res.EventsError)
	}

	out, err := run(t, c, "prod", "tests", "web")
	wantProblems(t, err, true)
	for _, s := range []string{"Warning events (last hour):", "test container exited with 1", "test job retried", "test job pod backing off"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	for _, s := range []string{"not a warning", "unrelated pod", "older than the window"} {
		if strings.Contains(out, s) {
			t.Errorf("unexpected %q:\n%s", s, out)
		}
	}
	if len(c.logCalls) != 0 || strings.Contains(out, "Logs of") {
		t.Errorf("logs read without --logs: %v", c.logCalls)
	}
}

func TestTestsWarningEventsOfDeletedTest(t *testing.T) {
	t.Parallel()
	c := testsCluster(t, testsHook("web-test", "Pod", rspb.HookPhaseFailed))
	c.event("e1", "Warning", "Pod", "web-test", "Failed", "deleted test pod failed", "2026-10-18T11:59:00Z", 1)
	res, _, err := testsJSONRun(t, c, "web")
	wantProblems(t, err, true)
	if len(res.Events) != 1 || res.Events[0].Object != "Pod/web-test" {
		t.Fatalf("events = %+v, want the warning event of the deleted test pod", res.Events)
	}
}

// testLogsCluster has succeeded test Pod web-test with two containers, and running test Job web-job with
// a finished pod, a running pod and a pod whose container never started; plus an unrelated pod.
func testLogsCluster(t *testing.T) *cluster {
	c := testsCluster(t, testsHook("web-test", "Pod", rspb.HookPhaseSucceeded), testsHook("web-job", "Job", rspb.HookPhaseRunning))
	c.yaml(testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Succeeded", "2026-10-18T11:59:00Z", nil,
		terminatedCS("main", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:30Z"),
		terminatedCS("sidecar", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:31Z")))
	c.yaml(jobDoc("web-job", "backoffLimit: 6", "active: 2, failed: 1"))
	c.yaml(testPodDoc("web-job-aaa", "web-job", "2026-10-18T11:57:00Z", "Failed", "2026-10-18T11:57:00Z", nil,
		terminatedCS("main", 1, "2026-10-18T11:57:01Z", "2026-10-18T11:57:10Z")))
	c.yaml(testPodDoc("web-job-bbb", "web-job", "2026-10-18T11:58:00Z", "Running", "2026-10-18T11:58:00Z", nil,
		runningCS("main", "2026-10-18T11:58:01Z")))
	c.yaml(testPodDoc("web-job-ccc", "web-job", "2026-10-18T11:59:00Z", "Pending", "", nil,
		waitingCS("main", "ContainerCreating")))
	c.pod("other-0", "other", "Running", "", 0)
	c.setLog("web-test/main", "GET /healthz 200\nPASS\n")
	c.setLog("web-test/sidecar", "proxy done\n")
	c.setLog("web-job-aaa/main", "connection refused\n")
	c.setLog("web-job-bbb/main", "retrying\n")
	c.setLog("other-0/main", "unrelated\n")
	return c
}

func TestTestsLogs(t *testing.T) {
	t.Parallel()
	c := testLogsCluster(t)
	res, _, err := testsJSONRun(t, c, "web", "--logs", "3")
	wantProblems(t, err, true) // web-job is running

	wantTails := map[string]int64{"web-test/main": 3, "web-test/sidecar": 3, "web-job-aaa/main": 3, "web-job-bbb/main": 3}
	if len(c.logTails) != len(wantTails) {
		t.Errorf("log requests = %v, want %v", c.logCalls, wantTails)
	}
	for key, n := range wantTails {
		if got, ok := c.logTails[key]; !ok || got != n {
			t.Errorf("log %s: tail %d (requested %t), want %d", key, got, ok, n)
		}
	}
	for _, call := range c.logCalls {
		if !strings.HasPrefix(call, "prod/") {
			t.Errorf("log request %q outside the test namespace", call)
		}
	}

	logs := map[string][]string{}
	for _, r := range res.Tests {
		for _, l := range r.Logs {
			logs[r.Name] = append(logs[r.Name], l.Pod+"/"+l.Container+"="+strings.Join(l.Lines, ";"))
		}
		slices.Sort(logs[r.Name])
	}
	if got, want := strings.Join(logs["web-test"], "|"), "web-test/main=GET /healthz 200;PASS|web-test/sidecar=proxy done"; got != want {
		t.Errorf("web-test logs = %q, want %q", got, want)
	}
	if got, want := strings.Join(logs["web-job"], "|"), "web-job-aaa/main=connection refused|web-job-bbb/main=retrying"; got != want {
		t.Errorf("web-job logs = %q, want %q", got, want)
	}

	out, err := run(t, c, "prod", "tests", "web", "--logs", "3")
	wantProblems(t, err, true)
	for _, s := range []string{
		"Logs of web-test (container main):", "PASS",
		"Logs of web-test (container sidecar):", "proxy done",
		"Logs of web-job-aaa (container main):", "connection refused",
		"Logs of web-job-bbb (container main):", "retrying",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "web-job-ccc") || strings.Contains(out, "unrelated") {
		t.Errorf("logs of a container that never started or of an unrelated pod:\n%s", out)
	}
}

func TestTestsLogsAreSanitized(t *testing.T) {
	t.Parallel()
	c := testsCluster(t, testsHook("web-test", "Pod", rspb.HookPhaseSucceeded))
	c.yaml(testPodDoc("web-test", "web-test", "2026-10-18T11:58:55Z", "Succeeded", "2026-10-18T11:59:00Z", nil,
		terminatedCS("main", 0, "2026-10-18T11:59:01Z", "2026-10-18T11:59:30Z")))
	c.setLog("web-test/main", "\x1b]0;pwned\x07ok \u202edone\n")
	out, err := run(t, c, "prod", "tests", "web", "--logs", "5")
	wantProblems(t, err, false)
	if strings.ContainsRune(out, '\x1b') || strings.ContainsRune(out, '\u202e') || !strings.Contains(out, "ok done") {
		t.Fatalf("log lines must be sanitized:\n%q", out)
	}
}

func TestTestsLogsOutOfRange(t *testing.T) {
	t.Parallel()
	for _, n := range []string{"-1", "1001"} {
		t.Run(n, func(t *testing.T) {
			t.Parallel()
			c := testLogsCluster(t)
			_, err := run(t, c, "prod", "tests", "web", "--logs", n)
			if err == nil || errors.Is(err, ErrProblems) || !strings.Contains(err.Error(), "--logs must be between 0 and 1000") {
				t.Fatalf("want a --logs range error, got %v", err)
			}
			if len(c.logCalls) != 0 {
				t.Errorf("logs read despite the invalid flag: %v", c.logCalls)
			}
		})
	}
	if _, err := run(t, testLogsCluster(t), "prod", "tests", "web", "--logs", "1000"); !errors.Is(err, ErrProblems) {
		t.Fatalf("1000 lines must be accepted, got %v", err)
	}
}

func TestTestsFlagsValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"tail without wait", []string{"--logs", "3", "--tail"}, "--tail requires --wait"},
		{"tail without logs", []string{"--wait", "--tail"}, "--tail requires --logs"},
		{"timeout without wait", []string{"--timeout", "1m"}, "--timeout requires --wait"},
		{"interval without wait", []string{"--interval", "1s"}, "--interval requires --wait"},
		{"zero timeout", []string{"--wait", "--timeout", "0s"}, "--timeout must be positive"},
		{"negative timeout", []string{"--wait", "--timeout", "-1s"}, "--timeout must be positive"},
		{"zero interval", []string{"--wait", "--interval", "0s"}, "--interval must be positive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := testsCluster(t, testsHook("web-test", "Pod", ""))
			r := runWait(t, c, nil, append([]string{"tests", "web"}, tt.args...)...)
			if r.err == nil || errors.Is(r.err, ErrProblems) || !strings.Contains(r.err.Error(), tt.want) {
				t.Fatalf("want an error containing %q, got %v", tt.want, r.err)
			}
			if len(r.sleeps) != 0 {
				t.Errorf("waited despite invalid flags")
			}
		})
	}
}

func TestTestsReadOnly(t *testing.T) {
	t.Parallel()
	c := testLogsCluster(t)
	var dyn *dynamicfake.FakeDynamicClient
	var out bytes.Buffer
	o := NewOptions()
	o.Out, o.ErrOut, o.Now = &out, &bytes.Buffer{}, func() time.Time { return now }
	o.NewClients = func(*Options) (*Clients, error) {
		cl := c.clients("prod")
		dyn = cl.Cluster.Dynamic.(*dynamicfake.FakeDynamicClient)
		c.kube.ClearActions() // forget the setup writes of the release records
		return cl, nil
	}
	cmd := NewRootCommand(o)
	cmd.SetArgs([]string{"tests", "web", "--logs", "3"})
	err := cmd.ExecuteContext(context.Background())
	wantProblems(t, err, true)
	if dyn == nil {
		t.Fatal("the fake dynamic client was never built")
	}
	for _, a := range dyn.Actions() {
		switch a.GetVerb() {
		case "get", "list", "watch":
		default:
			t.Errorf("dynamic client called %s on %v", a.GetVerb(), a.GetResource())
		}
	}
	for _, a := range c.kube.Actions() {
		switch a.GetVerb() {
		case "get", "list", "watch":
		default:
			t.Errorf("kube client called %s on %v", a.GetVerb(), a.GetResource())
		}
	}
}

// --wait

func createPod(t *testing.T, cl *Clients, doc string) {
	t.Helper()
	u := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(doc), &u.Object); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Cluster.Dynamic.Resource(podsGVR).Namespace("prod").Create(context.Background(), u, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

var (
	runningTestPod = testPodDoc("web-test", "web-test", "2026-10-18T11:59:50Z", "Running", "2026-10-18T11:59:55Z", nil,
		runningCS("main", "2026-10-18T11:59:56Z"))
	succeededTestPod = testPodDoc("web-test", "web-test", "2026-10-18T11:59:50Z", "Succeeded", "2026-10-18T11:59:55Z", nil,
		terminatedCS("main", 0, "2026-10-18T11:59:56Z", "2026-10-18T12:00:01Z"))
	failedTestPod = testPodDoc("web-test", "web-test", "2026-10-18T11:59:50Z", "Failed", "2026-10-18T11:59:55Z", nil,
		terminatedCS("main", 1, "2026-10-18T11:59:56Z", "2026-10-18T12:00:01Z"))
)

func runningTestCluster(t *testing.T) *cluster {
	c := testsCluster(t, testsHook("web-test", "Pod", rspb.HookPhaseRunning))
	c.yaml(runningTestPod)
	return c
}

func TestTestsWaitRunningThenSucceeded(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"--wait", "-w"} {
		t.Run(flag, func(t *testing.T) {
			t.Parallel()
			c := runningTestCluster(t)
			r := runWait(t, c, func(n int, cl *Clients) {
				if n == 1 {
					setPod(t, cl, succeededTestPod)
				}
			}, "tests", "web", flag)
			wantProblems(t, r.err, false)
			if want := []time.Duration{2 * time.Second}; !equalDurations(r.sleeps, want) {
				t.Errorf("pauses = %v, want %v", r.sleeps, want)
			}
			for _, s := range []string{"[12:00:00 +0s] running", "[12:00:02 +2s] finished"} {
				if !strings.Contains(r.out, s) {
					t.Errorf("missing %q:\n%s", s, r.out)
				}
			}
			if strings.Count(r.out, "Release prod/web revision 3") != 2 || strings.Contains(r.out, "timed out") {
				t.Errorf("want two snapshots (running, finished) and no timeout:\n%s", r.out)
			}
			// the last snapshot shows the result
			last := r.out[strings.LastIndex(r.out, "Release prod/web"):]
			if got := testCell(t, last, "web-test", "RESULT"); got != "succeeded" {
				t.Errorf("final RESULT = %q:\n%s", got, r.out)
			}
		})
	}
}

func TestTestsWaitFinishedWithFailure(t *testing.T) {
	t.Parallel()
	c := runningTestCluster(t)
	r := runWait(t, c, func(n int, cl *Clients) {
		if n == 1 {
			setPod(t, cl, failedTestPod)
		}
	}, "tests", "web", "--wait")
	wantProblems(t, r.err, true)
	if len(r.sleeps) != 1 || !strings.Contains(r.out, "] finished") || strings.Contains(r.out, "timed out") {
		t.Fatalf("want to stop once the test failed, got %v pauses:\n%s", r.sleeps, r.out)
	}
}

func TestTestsWaitAlreadyFinished(t *testing.T) {
	t.Parallel()
	c := testsCluster(t, testsHook("web-test", "Pod", rspb.HookPhaseSucceeded))
	c.yaml(succeededTestPod)
	r := runWait(t, c, nil, "tests", "web", "--wait")
	wantProblems(t, r.err, false)
	if len(r.sleeps) != 0 || !strings.Contains(r.out, "[12:00:00 +0s] finished") || strings.Count(r.out, "Release prod/web") != 1 {
		t.Fatalf("want one finished snapshot and no pauses, got %v:\n%s", r.sleeps, r.out)
	}
}

func TestTestsWaitTimeout(t *testing.T) {
	t.Parallel()
	c := runningTestCluster(t)
	r := runWait(t, c, nil, "tests", "web", "--wait", "--timeout", "5s", "--interval", "2s")
	wantProblems(t, r.err, true)
	// polls at 0s, 2s, 4s and 5s: the last pause is cut to the time left
	if want := []time.Duration{2 * time.Second, 2 * time.Second, time.Second}; !equalDurations(r.sleeps, want) {
		t.Errorf("pauses = %v, want %v", r.sleeps, want)
	}
	if !strings.Contains(r.out, "[12:00:05 +5s] timed out after 5s, 1 test(s) not finished") {
		t.Errorf("want a timeout line:\n%s", r.out)
	}
	// The running pod's duration grows at every poll; that alone is not a change of state worth printing.
	if strings.Count(r.out, "Release prod/web") != 1 {
		t.Errorf("an unchanged state must be printed once:\n%s", r.out)
	}
}

func TestTestsWaitForTestNotRunYet(t *testing.T) {
	t.Parallel()
	c := testsCluster(t, testsHook("web-test", "Pod", "")) // `helm test` has not created the pod yet
	r := runWait(t, c, func(n int, cl *Clients) {
		if n == 1 {
			createPod(t, cl, succeededTestPod)
		}
	}, "tests", "web", "--wait")
	wantProblems(t, r.err, false)
	if len(r.sleeps) != 1 {
		t.Errorf("want to wait for the test pod to appear, got pauses %v", r.sleeps)
	}
	for _, s := range []string{"[12:00:00 +0s] running", "not run", "[12:00:02 +2s] finished", "succeeded"} {
		if !strings.Contains(r.out, s) {
			t.Errorf("missing %q:\n%s", s, r.out)
		}
	}
}

func TestTestsWaitJSONPrintsFinalStateOnly(t *testing.T) {
	t.Parallel()
	c := runningTestCluster(t)
	r := runWait(t, c, func(n int, cl *Clients) {
		if n == 1 {
			setPod(t, cl, succeededTestPod)
		}
	}, "tests", "web", "--wait", "-o", "json")
	wantProblems(t, r.err, false)
	res := decodeTests(t, r.out) // fails unless the output is a single JSON document
	if len(res.Tests) != 1 || res.Tests[0].Result != "succeeded" || strings.Count(r.out, `"release"`) != 1 {
		t.Fatalf("want only the final state:\n%s", r.out)
	}
	if strings.Contains(r.out, "] running") || strings.Contains(r.out, "] finished") {
		t.Errorf("no progress lines in json mode:\n%s", r.out)
	}
}

func TestTestsWaitJSONTimeout(t *testing.T) {
	t.Parallel()
	c := runningTestCluster(t)
	r := runWait(t, c, nil, "tests", "web", "--wait", "--timeout", "2s", "-o", "json")
	wantProblems(t, r.err, true)
	res := decodeTests(t, r.out)
	if len(res.Tests) != 1 || res.Tests[0].Result != "running" {
		t.Fatalf("want the state at the timeout:\n%s", r.out)
	}
}

func TestTestsWaitTail(t *testing.T) {
	t.Parallel()
	c := runningTestCluster(t)
	c.setLog("web-test/main", "line A\nline B\n")
	r := runWait(t, c, func(n int, cl *Clients) {
		switch n {
		case 1: // only the log grows: print just the new line
			c.setLog("web-test/main", "line A\nline B\nline C\n")
		case 2: // the test finishes with the same log
			setPod(t, cl, testPodDoc("web-test", "web-test", "2026-10-18T11:59:50Z", "Succeeded", "2026-10-18T11:59:55Z", nil,
				terminatedCS("main", 0, "2026-10-18T11:59:56Z", "2026-10-18T12:00:03Z")))
		}
	}, "tests", "web", "--wait", "--logs", "10", "--tail")
	wantProblems(t, r.err, false)
	if len(r.sleeps) != 2 {
		t.Errorf("pauses = %v, want 2", r.sleeps)
	}
	for _, s := range []string{"line A", "line B", "line C"} {
		if got := strings.Count(r.out, s); got != 1 {
			t.Errorf("%q printed %d times, want once:\n%s", s, got, r.out)
		}
	}
	for _, s := range []string{"Logs of web-test (container main):", "Logs of web-test (container main, new lines):", "] finished"} {
		if !strings.Contains(r.out, s) {
			t.Errorf("missing %q:\n%s", s, r.out)
		}
	}
	if i, j := strings.Index(r.out, "line B"), strings.Index(r.out, "new lines"); i < 0 || j < i || !strings.Contains(r.out[j:], "line C") {
		t.Errorf("want line C under a new lines block after the first log:\n%s", r.out)
	}
}
