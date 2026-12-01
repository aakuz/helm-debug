package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"

	"github.com/aakuz/helm-debug/internal/helm"
	"github.com/aakuz/helm-debug/internal/kube"
)

// Results of a test. A test that has not been run yet is not a problem, but --wait keeps waiting for it.
const (
	testSucceeded = "succeeded"
	testFailed    = "failed"
	testRunning   = "running"
	testNotRun    = "not run"
	testError     = "error"
)

type testRow struct {
	Name            string   `json:"name"`
	Kind            string   `json:"kind"`
	Namespace       string   `json:"namespace"`
	Result          string   `json:"result"`
	Phase           string   `json:"phase,omitempty"` // recorded in the release by the last helm test
	Status          string   `json:"status,omitempty"`
	DurationSeconds int      `json:"durationSeconds,omitempty"`
	ExitCode        *int     `json:"exitCode,omitempty"`
	Active          int      `json:"active,omitempty"`
	Failed          int      `json:"failed,omitempty"`
	Error           string   `json:"error,omitempty"`
	Logs            []podLog `json:"logs,omitempty"`
}

type testsResult struct {
	Release   string    `json:"release"`
	Namespace string    `json:"namespace"`
	Revision  int       `json:"revision"`
	Tests     []testRow `json:"tests"`

	Events      []healthEvent `json:"events,omitempty"`
	EventsError string        `json:"eventsError,omitempty"`
}

// problems reports whether a test failed, is still running or could not be looked up.
func (r *testsResult) problems() bool {
	return slices.ContainsFunc(r.Tests, func(t testRow) bool {
		return t.Result == testFailed || t.Result == testRunning || t.Result == testError
	})
}

// unfinished counts the tests --wait still waits for.
func (r *testsResult) unfinished() int {
	n := 0
	for _, t := range r.Tests {
		if t.Result == testRunning || t.Result == testNotRun {
			n++
		}
	}
	return n
}

type testsOptions struct {
	revision, logLines int
	tail               bool
	timeout, interval  time.Duration
}

func newTestsCommand(o *Options) *cobra.Command {
	var (
		wait bool
		opts testsOptions
	)
	cmd := &cobra.Command{
		Use:   "tests RELEASE",
		Short: "Show the result of the helm test hooks of a release revision",
		Long: `Show the result of the test hooks (helm.sh/hook: test) of a release revision: the Pods and
Jobs that "helm test" runs. For each test the result (succeeded, failed, running, not run), how long it
ran, the exit code of its container (of the newest pod, for a Job) and, for a Job, its active and failed
pod counts. A test whose object is gone is shown with the result Helm recorded in the release. The warning
events of the last hour about the test objects and their pods are listed, and with --logs N the last N
lines of every started container of their pods. This command only reads; it never runs a test.

It cannot tell an earlier run from a new one: a test that finished before counts as finished until
"helm test" replaces its pod.

With --wait (-w) it polls until no test is running or waiting to be run, printing the state again
whenever it changes, and exits with code 2 if --timeout passes first. Add --tail (needs --logs) to print
only the log lines that were not shown before. With -o json or -o yaml only the final state is printed.

Exits with code 2 when a test failed, is still running or cannot be looked up. A test that has not
been run yet is not a problem.`,
		Example: `  helm-debug tests backend
  helm-debug tests backend --logs 30
  helm-debug tests backend -w --logs 20 --tail
  helm-debug tests backend --revision 3 -o json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.logLines < 0 || opts.logLines > maxLogs {
				return fmt.Errorf("--logs must be between 0 and %d", maxLogs)
			}
			if opts.tail && !wait {
				return fmt.Errorf("--tail requires --wait")
			}
			if opts.tail && opts.logLines == 0 {
				return fmt.Errorf("--tail requires --logs")
			}
			for _, f := range []string{"timeout", "interval"} {
				if !wait && cmd.Flags().Changed(f) {
					return fmt.Errorf("--%s requires --wait", f)
				}
			}
			if wait && opts.timeout <= 0 {
				return fmt.Errorf("--timeout must be positive")
			}
			if wait && opts.interval <= 0 {
				return fmt.Errorf("--interval must be positive")
			}
			c, err := o.NewClients(o)
			if err != nil {
				return err
			}
			if wait {
				return waitTests(cmd, o, c, args[0], opts)
			}
			res, err := runTests(cmd, o, c, args[0], opts)
			if err != nil {
				return err
			}
			if err := o.print(res, func(w io.Writer) { printTests(o, w, res) }); err != nil {
				return err
			}
			if res.problems() {
				return ErrProblems
			}
			return nil
		},
	}
	cmd.Flags().IntVarP(&opts.revision, "revision", "r", 0, "Release revision to inspect (default: latest)")
	cmd.Flags().BoolVarP(&wait, "wait", "w", false, "Poll until no test is running or waiting to be run, printing every change of state")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", 5*time.Minute, "With --wait: give up after this long and exit with code 2")
	cmd.Flags().DurationVar(&opts.interval, "interval", 2*time.Second, "With --wait: time between polls")
	cmd.Flags().IntVar(&opts.logLines, "logs", 0, "Show the last N log lines of every started container of the test pods (0 = off)")
	cmd.Flags().BoolVar(&opts.tail, "tail", false, "With --wait and --logs: print only log lines not shown before")
	return cmd
}

func runTests(cmd *cobra.Command, o *Options, c *Clients, name string, opts testsOptions) (*testsResult, error) {
	rel, err := c.Store.Revision(name, c.Namespace, opts.revision)
	if err != nil {
		return nil, err
	}
	var hooks []helm.Hook
	for _, h := range helm.Hooks(rel) {
		// Helm 2 called the event test-success. Other kinds (a ConfigMap, say) are not run by helm test.
		isTest := slices.Contains(h.Hook, "test") || slices.Contains(h.Hook, "test-success")
		if isTest && (h.Kind == "Pod" || h.Kind == "Job") {
			hooks = append(hooks, h)
		}
	}
	rows := make([]hookRow, len(hooks))
	pods := make([][]corev1.Pod, len(hooks))
	parallel(len(hooks), o.Concurrency, func(i int) {
		rows[i], pods[i] = inspectHook(cmd, c, rel, hooks[i], opts.logLines)
	})
	now := o.Now()
	res := &testsResult{Release: rel.Name, Namespace: rel.Namespace, Revision: rel.Version, Tests: make([]testRow, len(rows))}
	var live []workloadHealth
	var livePods [][]corev1.Pod
	for i, r := range rows {
		res.Tests[i] = testRowOf(r, pods[i], now)
		// Events outlive a deleted test object and explain why it failed, so absent tests are included.
		if r.Status == kube.StatusPresent || r.Status == statusRunning || r.Status == kube.StatusAbsent {
			live = append(live, workloadHealth{Kind: r.Kind, Namespace: r.Namespace, Name: r.Name})
			livePods = append(livePods, pods[i])
		}
	}
	if len(live) > 0 {
		res.Events, res.EventsError = warningEvents(cmd, c, live, livePods, now)
	}
	return res, nil
}

func testRowOf(h hookRow, pods []corev1.Pod, now time.Time) testRow {
	t := testRow{
		Name: h.Name, Kind: h.Kind, Namespace: h.Namespace, Phase: h.Phase, Status: h.Status,
		Active: h.Active, Failed: h.Failed, Error: h.Error, Logs: h.Logs,
	}
	recorded := recordedResult(h.Phase)
	switch {
	case h.Error != "":
		t.Result = testError
	case h.Status == kube.StatusAbsent:
		// Helm's record is all that is left of a deleted test; a run that never finished proves nothing.
		t.Result = testNotRun
		if recorded != "" {
			t.Result = recorded
		}
	case h.Status == statusRunning:
		t.Result = testRunning
	default:
		t.Result = h.outcome
	}
	if h.Status != kube.StatusPresent && h.Status != statusRunning {
		return t
	}
	t.DurationSeconds = testDuration(pods, h.Status == statusRunning, now)
	t.ExitCode = testExitCode(pods)
	return t
}

// recordedResult maps the phase Helm recorded for the last run to a test result, or "" for any other.
func recordedResult(phase string) string {
	switch phase {
	case "Succeeded":
		return testSucceeded
	case "Failed":
		return testFailed
	}
	return ""
}

// testExitCode is the first non-zero exit code of the regular containers of the newest pod, else the first
// zero one. A container's code is that of its current terminated state or, when it was restarted, of its
// last one: a crash-looping container's failed run is only in its last state. Init containers are left
// out: their exit code is not the test's.
func testExitCode(pods []corev1.Pod) *int {
	if len(pods) == 0 {
		return nil
	}
	// A Job retries with new pods, so only the newest one tells how the test ended.
	newest := slices.MaxFunc(pods, func(a, b corev1.Pod) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	var zero *int
	for _, cs := range newest.Status.ContainerStatuses {
		term := cs.State.Terminated
		if term == nil {
			term = cs.LastTerminationState.Terminated
		}
		if term == nil {
			continue
		}
		code := int(term.ExitCode)
		if code != 0 {
			return &code
		}
		if zero == nil {
			zero = &code
		}
	}
	return zero
}

// testDuration is the time from the first pod start to the last container end, or to now while the test
// runs. It is 0 (omitted) when no pod has started.
func testDuration(pods []corev1.Pod, running bool, now time.Time) int {
	var start, end time.Time
	for _, p := range pods {
		if p.Status.StartTime != nil && (start.IsZero() || p.Status.StartTime.Time.Before(start)) {
			start = p.Status.StartTime.Time
		}
		for _, cs := range p.Status.ContainerStatuses {
			if term := cs.State.Terminated; term != nil && term.FinishedAt.After(end) {
				end = term.FinishedAt.Time
			}
		}
	}
	if running {
		end = now
	}
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return 0
	}
	return int(end.Sub(start).Seconds())
}

func printTests(o *Options, w io.Writer, res *testsResult) {
	printTestsState(o, w, res)
	printTestLogs(o, w, res)
}

// printTestsState prints the release, the tests and the warning events.
func printTestsState(o *Options, w io.Writer, res *testsResult) {
	fmt.Fprintf(w, "Release %s/%s revision %d\n\n", res.Namespace, res.Release, res.Revision)
	if len(res.Tests) == 0 {
		fmt.Fprintln(w, "This revision has no test hooks")
		return
	}
	t := newTable(w)
	t.add("NAME", "KIND", "RESULT", "DURATION", "EXIT", "DETAILS")
	for _, r := range res.Tests {
		duration, exit := "", ""
		if r.DurationSeconds > 0 {
			duration = formatAge(time.Duration(r.DurationSeconds) * time.Second)
		}
		if r.ExitCode != nil {
			exit = fmt.Sprint(*r.ExitCode)
		}
		color := ""
		switch r.Result {
		case testFailed, testError:
			color = red
		case testRunning:
			color = yellow
		case testSucceeded:
			color = green
		}
		t.add(r.Name, r.Kind, o.paint(r.Result, color), duration, exit, testDetails(r))
	}
	t.flush()
	printWarningEvents(o, w, res.Events, res.EventsError)
}

func printTestLogs(o *Options, w io.Writer, res *testsResult) {
	for _, r := range res.Tests {
		printPodLogs(o, w, r.Logs)
	}
}

func testDetails(r testRow) string {
	switch {
	case r.Error != "":
		return r.Error
	case r.Status == kube.StatusAbsent && recordedResult(r.Phase) != "":
		return "deleted; result from the release record"
	case r.Status == kube.StatusAbsent:
		return "not created"
	case r.Kind == "Job":
		return fmt.Sprintf("active %d, failed %d", r.Active, r.Failed)
	}
	return ""
}

// waitTests polls until no test is running or waiting to be run, printing the state at the first poll
// and whenever it changes; in json or yaml mode only the final state. With opts.tail, log lines that
// were already shown are not printed again, and a poll where only the logs changed prints just the new
// lines.
func waitTests(cmd *cobra.Command, o *Options, c *Clients, name string, opts testsOptions) error {
	start := o.Now()
	deadline := start.Add(opts.timeout)
	table := o.Output == "" || o.Output == "table"
	var seen *logMemory
	if opts.tail {
		seen = newLogMemory()
	}
	var last []byte
	for {
		res, err := runTests(cmd, o, c, name, opts)
		if err != nil {
			return err
		}
		done := res.unfinished() == 0
		now := o.Now()
		if table {
			sig, fresh := testsSignature(res, seen == nil), res
			if seen != nil {
				fresh = seen.newsOfTests(res)
			}
			changed := !bytes.Equal(sig, last)
			if changed || seen != nil && hasTestLogs(fresh) {
				if last != nil {
					fmt.Fprintln(o.Out)
				}
				state := o.paint(testRunning, yellow)
				if done {
					state = o.paint("finished", green)
				}
				fmt.Fprintf(o.Out, "[%s +%s] %s\n", now.Format("15:04:05"), formatAge(now.Sub(start)), state)
				if seen == nil {
					printTests(o, o.Out, res)
				} else {
					if changed {
						printTestsState(o, o.Out, fresh)
					}
					printTestLogs(o, o.Out, fresh)
				}
				last = sig
			}
		}
		if done || !now.Before(deadline) {
			if table && !done {
				fmt.Fprintf(o.Out, "\n[%s +%s] timed out after %s, %d test(s) not finished\n", now.Format("15:04:05"), formatAge(now.Sub(start)), opts.timeout, res.unfinished())
			} else if !table {
				if err := o.print(res, nil); err != nil {
					return err
				}
			}
			if done && !res.problems() {
				return nil
			}
			return ErrProblems
		}
		if err := o.Sleep(cmd.Context(), min(opts.interval, deadline.Sub(now))); err != nil {
			return err
		}
	}
}

// testsSignature identifies the state worth printing again. The duration of a running test grows at
// every poll and a repeated warning only bumps the event's count and time, so neither counts as a change.
func testsSignature(res *testsResult, withLogs bool) []byte {
	rows := slices.Clone(res.Tests)
	for i := range rows {
		rows[i].DurationSeconds = 0
		if !withLogs {
			rows[i].Logs = nil
		}
	}
	sig, _ := json.Marshal(struct {
		Tests       []testRow
		Events      []string
		EventsError string
	}{rows, eventKeys(res.Events), res.EventsError})
	return sig
}

func hasTestLogs(res *testsResult) bool {
	return slices.ContainsFunc(res.Tests, func(t testRow) bool { return len(t.Logs) > 0 })
}

// newsOfTests is news for a testsResult: its logs hold only what was not printed before.
func (m *logMemory) newsOfTests(res *testsResult) *testsResult {
	out := *res
	out.Tests = slices.Clone(res.Tests)
	present := map[logKey]bool{}
	for i, t := range out.Tests {
		out.Tests[i].Logs = m.newsOf(t.Namespace, t.Logs, present)
	}
	m.forgetAbsent(present)
	return &out
}
