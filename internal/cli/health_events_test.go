package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

var eventsGVR = schema.GroupVersionResource{Version: "v1", Resource: "events"}

// eventObj builds an Event as an unstructured object, so that any text (escape sequences, control
// characters) reaches the fake API server as it is, without going through YAML.
func eventObj(name, typ, kind, object, reason, message, last string, count int) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion":     "v1",
		"kind":           "Event",
		"metadata":       map[string]any{"name": name, "namespace": "prod"},
		"type":           typ,
		"involvedObject": map[string]any{"kind": kind, "name": object, "namespace": "prod"},
		"reason":         reason,
		"message":        message,
		"count":          int64(count),
		"lastTimestamp":  last,
	}}
}

// rawEvent adds an event built by eventObj to the fake cluster before it starts.
func (c *cluster) rawEvent(name, typ, kind, object, reason, message, last string, count int) {
	c.live = append(c.live, eventObj(name, typ, kind, object, reason, message, last, count))
}

// createEvent adds an event to a running fake cluster, e.g. between two polls of --wait.
func createEvent(t *testing.T, cl *Clients, name, typ, kind, object, reason, message, last string, count int) {
	t.Helper()
	u := eventObj(name, typ, kind, object, reason, message, last, count)
	if _, err := cl.Cluster.Dynamic.Resource(eventsGVR).Namespace("prod").Create(context.Background(), u, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// updateEvent replaces an existing event of a running fake cluster, as the API server does when it
// happens again.
func updateEvent(t *testing.T, cl *Clients, name, typ, kind, object, reason, message, last string, count int) {
	t.Helper()
	u := eventObj(name, typ, kind, object, reason, message, last, count)
	if _, err := cl.Cluster.Dynamic.Resource(eventsGVR).Namespace("prod").Update(context.Background(), u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// tableText renders rows the way the CLI tables do: columns padded to the widest cell plus two spaces,
// the last column unpadded.
func tableText(rows ...[]string) string {
	var widths []int
	for _, r := range rows {
		for i, c := range r {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], utf8.RuneCountInString(c))
		}
	}
	var b strings.Builder
	for _, r := range rows {
		for i, c := range r {
			b.WriteString(c)
			if i < len(r)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c)+2))
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// eventsBlocks returns the text of every "Events:" block of --tail output, from its header row up
// to the blank line that ends it (or the end of the output).
func eventsBlocks(out string) []string {
	var blocks []string
	for {
		i := strings.Index(out, "\nEvents:\n")
		if i < 0 {
			return blocks
		}
		out = out[i+len("\nEvents:\n"):]
		end := strings.Index(out, "\n\n")
		if end < 0 {
			blocks = append(blocks, out)
			return blocks
		}
		blocks = append(blocks, out[:end+1])
		out = out[end+1:]
	}
}

// eventsCluster is web 1/3 with a crash-looping pod web-aaa, one recent warning, three related Normal
// events of different objects and Normal events that must never be shown.
func eventsCluster(t *testing.T) *cluster {
	c := recoveringCluster(t)
	c.rawEvent("w1", "Warning", "Pod", "web-aaa", "BackOff", "Back-off restarting failed container", "2026-10-18T11:55:00Z", 3)
	c.rawEvent("n1", "Normal", "Pod", "web-aaa", "Pulled", `Successfully pulled image "nginx"`, "2026-10-18T11:58:00Z", 2)
	c.rawEvent("n2", "Normal", "ReplicaSet", "web-5d8f", "SuccessfulCreate", "Created pod: web-aaa", "2026-10-18T11:50:00Z", 1)
	c.rawEvent("n3", "Normal", "Deployment", "web", "ScalingReplicaSet", "Scaled up replica set web-5d8f to 3", "2026-10-18T11:40:00Z", 1)
	// never shown: older than the window, an unrelated pod, a ReplicaSet of another Deployment
	c.rawEvent("x1", "Normal", "Pod", "web-aaa", "Pulled", "older than the window", "2026-10-18T10:30:00Z", 1)
	c.rawEvent("x2", "Normal", "Pod", "other-0", "Pulled", "unrelated pod", "2026-10-18T11:59:00Z", 1)
	c.rawEvent("x3", "Normal", "ReplicaSet", "web-extra-5d8f", "SuccessfulCreate", "belongs to deployment web-extra", "2026-10-18T11:59:00Z", 1)
	return c
}

type eventsJSON struct {
	Object   string    `json:"object"`
	Reason   string    `json:"reason"`
	Message  string    `json:"message"`
	Count    int32     `json:"count"`
	LastSeen time.Time `json:"lastSeen"`
}

type healthEventsJSON struct {
	Events       []eventsJSON `json:"events"`
	NormalEvents []eventsJSON `json:"normalEvents"`
}

func decodeHealthEvents(t *testing.T, out string) (healthEventsJSON, map[string]json.RawMessage) {
	t.Helper()
	var doc healthEventsJSON
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	return doc, raw
}

func TestHealthEventsInvalidValue(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"normal", "Warning", "warnings", "ALL", ""} {
		t.Run(v, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			o := NewOptions()
			o.Out, o.ErrOut, o.Now = &out, &bytes.Buffer{}, func() time.Time { return now }
			calls := 0
			o.NewClients = func(*Options) (*Clients, error) {
				calls++
				return nil, errors.New("cluster accessed")
			}
			cmd := NewRootCommand(o)
			cmd.SetArgs([]string{"health", "web", "--events", v})
			err := cmd.ExecuteContext(context.Background())
			if err == nil || err.Error() != "--events must be warning or all" {
				t.Fatalf("want error %q, got %v", "--events must be warning or all", err)
			}
			if calls != 0 {
				t.Fatalf("the value must be checked before the cluster is accessed")
			}
		})
	}
}

func TestHealthEventsDefaultIsWarning(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"default", nil},
		{"explicit warning", []string{"--events", "warning"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := eventsCluster(t)
			out, err := run(t, c, "prod", append([]string{"health", "web"}, tt.args...)...)
			wantProblems(t, err, true)
			if strings.Contains(out, "Normal events") || strings.Contains(out, "Pulled") || strings.Contains(out, "ScalingReplicaSet") {
				t.Fatalf("Normal events must not be shown with --events warning:\n%s", out)
			}
			if !strings.Contains(out, "Warning events (last hour):") || !strings.Contains(out, "Back-off restarting failed container") {
				t.Fatalf("warnings are still shown:\n%s", out)
			}

			out, err = run(t, c, "prod", append([]string{"health", "web", "-o", "json"}, tt.args...)...)
			wantProblems(t, err, true)
			doc, raw := decodeHealthEvents(t, out)
			if _, ok := raw["normalEvents"]; ok {
				t.Fatalf("normalEvents must be absent with --events warning:\n%s", out)
			}
			if len(doc.Events) != 1 || doc.Events[0].Reason != "BackOff" {
				t.Fatalf("events = %+v, want only the warning", doc.Events)
			}
		})
	}
}

func TestHealthEventsAllTable(t *testing.T) {
	t.Parallel()
	c := eventsCluster(t)
	out, err := run(t, c, "prod", "health", "web", "--events", "all")
	wantProblems(t, err, true)
	warnings := "\nWarning events (last hour):\n" + tableText(
		[]string{"LAST SEEN", "OBJECT", "REASON", "COUNT", "MESSAGE"},
		[]string{"5m", "Pod/web-aaa", "BackOff", "3", "Back-off restarting failed container"},
	)
	normal := "\nNormal events (last hour):\n" + tableText(
		[]string{"LAST SEEN", "OBJECT", "REASON", "COUNT", "MESSAGE"},
		[]string{"2m", "Pod/web-aaa", "Pulled", "2", `Successfully pulled image "nginx"`},
		[]string{"10m", "ReplicaSet/web-5d8f", "SuccessfulCreate", "1", "Created pod: web-aaa"},
		[]string{"20m", "Deployment/web", "ScalingReplicaSet", "1", "Scaled up replica set web-5d8f to 3"},
	)
	if !strings.Contains(out, warnings) {
		t.Fatalf("the warning section must be unchanged, want:\n%s\ngot:\n%s", warnings, out)
	}
	if !strings.Contains(out, normal) {
		t.Fatalf("want the Normal events section, newest first:\n%s\ngot:\n%s", normal, out)
	}
	if strings.Index(out, warnings) > strings.Index(out, normal) {
		t.Fatalf("the Normal section comes after the warning section:\n%s", out)
	}
	for _, s := range []string{"older than the window", "unrelated pod", "belongs to deployment web-extra"} {
		if strings.Contains(out, s) {
			t.Errorf("event %q must not be shown:\n%s", s, out)
		}
	}
}

func TestHealthEventsAllWithoutNormalEventsPrintsNoSection(t *testing.T) {
	t.Parallel()
	c := recoveringCluster(t)
	c.rawEvent("w1", "Warning", "Pod", "web-aaa", "BackOff", "Back-off restarting failed container", "2026-10-18T11:55:00Z", 3)
	out, err := run(t, c, "prod", "health", "web", "--events", "all")
	wantProblems(t, err, true)
	if strings.Contains(out, "Normal events") || !strings.Contains(out, "Warning events (last hour):") {
		t.Fatalf("no Normal section without Normal events:\n%s", out)
	}
	out, err = run(t, c, "prod", "health", "web", "--events", "all", "-o", "json")
	wantProblems(t, err, true)
	if _, raw := decodeHealthEvents(t, out); raw["normalEvents"] != nil {
		t.Fatalf("normalEvents is omitted when empty:\n%s", out)
	}
}

func TestHealthEventsAllJSON(t *testing.T) {
	t.Parallel()
	c := eventsCluster(t)
	out, err := run(t, c, "prod", "health", "web", "--events", "all", "-o", "json")
	wantProblems(t, err, true)
	doc, _ := decodeHealthEvents(t, out)
	at := func(h, m int) time.Time { return time.Date(2026, 10, 18, h, m, 0, 0, time.UTC) }
	wantWarnings := []eventsJSON{{"Pod/web-aaa", "BackOff", "Back-off restarting failed container", 3, at(11, 55)}}
	wantNormal := []eventsJSON{
		{"Pod/web-aaa", "Pulled", `Successfully pulled image "nginx"`, 2, at(11, 58)},
		{"ReplicaSet/web-5d8f", "SuccessfulCreate", "Created pod: web-aaa", 1, at(11, 50)},
		{"Deployment/web", "ScalingReplicaSet", "Scaled up replica set web-5d8f to 3", 1, at(11, 40)},
	}
	equal := func(a, b []eventsJSON) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i].Object != b[i].Object || a[i].Reason != b[i].Reason || a[i].Message != b[i].Message ||
				a[i].Count != b[i].Count || !a[i].LastSeen.Equal(b[i].LastSeen) {
				return false
			}
		}
		return true
	}
	if !equal(doc.Events, wantWarnings) {
		t.Errorf("events = %+v, want the warnings only %+v", doc.Events, wantWarnings)
	}
	if !equal(doc.NormalEvents, wantNormal) {
		t.Errorf("normalEvents = %+v, want %+v", doc.NormalEvents, wantNormal)
	}

	out, err = run(t, c, "prod", "health", "web", "--events", "all", "-o", "yaml")
	wantProblems(t, err, true)
	if !strings.Contains(out, "normalEvents:") || !strings.Contains(out, "ScalingReplicaSet") {
		t.Errorf("yaml carries normalEvents too:\n%s", out)
	}
}

func TestHealthEventsAllSanitised(t *testing.T) {
	t.Parallel()
	c := recoveringCluster(t)
	long := "long " + strings.Repeat("x", 600)
	c.rawEvent("n1", "Normal", "Pod", "web-aaa", "Pul\x07led\x1b[2J", "\x1b[31mimage\x1b[0m\t  pulled\r\nagain\u202e", "2026-10-18T11:58:00Z", 1)
	c.rawEvent("n2", "Normal", "Pod", "web-aaa", "Started", long, "2026-10-18T11:57:00Z", 1)
	wantLong := "long " + strings.Repeat("x", 495) + "…"

	out, err := run(t, c, "prod", "health", "web", "--events", "all", "-o", "json")
	wantProblems(t, err, true)
	doc, _ := decodeHealthEvents(t, out)
	if len(doc.NormalEvents) != 2 {
		t.Fatalf("normalEvents = %+v, want 2", doc.NormalEvents)
	}
	if got := doc.NormalEvents[0]; got.Reason != "Pulled" || got.Message != "image pulled again" {
		t.Errorf("want escape sequences and control characters removed and whitespace collapsed, got reason %q message %q", got.Reason, got.Message)
	}
	if got := doc.NormalEvents[1].Message; got != wantLong {
		t.Errorf("want the message cut to 500 runes plus …, got %d runes: %q", utf8.RuneCountInString(got), got)
	}

	out, err = run(t, c, "prod", "health", "web", "--events", "all")
	wantProblems(t, err, true)
	if strings.ContainsAny(out, "\x1b\x07\r\u202e") || strings.Contains(out, strings.Repeat("x", 496)) {
		t.Errorf("the table must show sanitised Normal events:\n%q", out)
	}
	if !strings.Contains(out, "image pulled again") || !strings.Contains(out, wantLong+"\n") {
		t.Errorf("want the cleaned messages in the table:\n%s", out)
	}
}

func TestHealthEventsAllDoNotChangeExitCode(t *testing.T) {
	t.Parallel()
	healthyCluster := func(t *testing.T) *cluster {
		c := healthCluster(t)
		c.deployment("web", 1, 1, 1, 1, 1, 1)
		c.statefulSet("db", 1, 1, 1)
		c.readyPod("web-1", "web")
		c.rawEvent("n1", "Normal", "Pod", "web-1", "Pulled", `Successfully pulled image "nginx"`, "2026-10-18T11:58:00Z", 1)
		c.rawEvent("n2", "Normal", "Deployment", "web", "ScalingReplicaSet", "Scaled up replica set web-5d8f to 1", "2026-10-18T11:57:00Z", 1)
		return c
	}
	t.Run("table", func(t *testing.T) {
		t.Parallel()
		out, err := run(t, healthyCluster(t), "prod", "health", "web", "--events", "all")
		wantProblems(t, err, false)
		if !strings.Contains(out, "Normal events (last hour):") {
			t.Fatalf("want the Normal events shown:\n%s", out)
		}
	})
	t.Run("json", func(t *testing.T) {
		t.Parallel()
		out, err := run(t, healthyCluster(t), "prod", "health", "web", "--events", "all", "-o", "json")
		wantProblems(t, err, false)
		if doc, _ := decodeHealthEvents(t, out); len(doc.NormalEvents) != 2 {
			t.Fatalf("want 2 normalEvents:\n%s", out)
		}
	})
	t.Run("wait", func(t *testing.T) {
		t.Parallel()
		r := runWait(t, healthyCluster(t), nil, "health", "web", "--wait", "--events", "all")
		wantProblems(t, r.err, false)
		if len(r.sleeps) != 0 {
			t.Fatalf("Normal events must not keep the wait going, got %d pauses:\n%s", len(r.sleeps), r.out)
		}
	})
}

func TestHealthEventsWaitNewNormalEventDoesNotReprint(t *testing.T) {
	t.Parallel()
	c := eventsCluster(t)
	r := runWait(t, c, func(n int, cl *Clients) {
		if n == 1 {
			createEvent(t, cl, "n4", "Normal", "Pod", "web-aaa", "Pulling", `Pulling image "nginx"`, "2026-10-18T12:00:01Z", 1)
		}
	}, "health", "web", "--wait", "--events", "all", "--timeout", "4s", "--interval", "2s")
	wantProblems(t, r.err, true)
	if got := strings.Count(r.out, "Release prod/web"); got != 1 {
		t.Fatalf("a new Normal event is not a change of state: want 1 snapshot, got %d:\n%s", got, r.out)
	}
	if got := strings.Count(r.out, "Normal events (last hour):"); got != 1 {
		t.Fatalf("want the Normal section in the first snapshot, got %d:\n%s", got, r.out)
	}
}

func TestHealthEventsWaitTailAll(t *testing.T) {
	t.Parallel()
	c := recoveringCluster(t)
	c.rawEvent("w1", "Warning", "Pod", "web-aaa", "BackOff", "Back-off restarting failed container", "2026-10-18T11:55:00Z", 3)
	c.rawEvent("n1", "Normal", "Deployment", "web", "ScalingReplicaSet", "Scaled up replica set web-5d8f to 3", "2026-10-18T11:50:00Z", 1)
	c.rawEvent("n2", "Normal", "Pod", "web-aaa", "Pulled", `Container image "nginx" already present on machine`, "2026-10-18T11:58:30Z", 1)
	c.rawEvent("x1", "Normal", "Pod", "other-0", "Pulled", "unrelated pod", "2026-10-18T11:59:00Z", 1)
	r := runWait(t, c, func(n int, cl *Clients) {
		switch n {
		case 1: // a new Normal event only
			createEvent(t, cl, "n3", "Normal", "Pod", "web-aaa", "Pulling", `Pulling image "nginx"`, "2026-10-18T12:00:01Z", 1)
		case 2: // n2 happens again later: new; w1's count changes but not its time: not new
			updateEvent(t, cl, "n2", "Normal", "Pod", "web-aaa", "Pulled", `Container image "nginx" already present on machine`, "2026-10-18T12:00:03Z", 2)
			updateEvent(t, cl, "w1", "Warning", "Pod", "web-aaa", "BackOff", "Back-off restarting failed container", "2026-10-18T11:55:00Z", 4)
		}
	}, "health", "web", "--wait", "--tail", "--logs", "5", "--events", "all", "--timeout", "4s", "--interval", "2s")
	wantProblems(t, r.err, true)

	header := []string{"TIME", "TYPE", "OBJECT", "REASON", "MESSAGE"}
	first := tableText(header,
		[]string{"11:50:00", "Normal", "Deployment/web", "ScalingReplicaSet", "Scaled up replica set web-5d8f to 3"},
		[]string{"11:55:00", "Warning", "Pod/web-aaa", "BackOff", "Back-off restarting failed container"},
		[]string{"11:58:30", "Normal", "Pod/web-aaa", "Pulled", `Container image "nginx" already present on machine`},
	)
	second := tableText(header, []string{"12:00:01", "Normal", "Pod/web-aaa", "Pulling", `Pulling image "nginx"`})
	third := tableText(header, []string{"12:00:03", "Normal", "Pod/web-aaa", "Pulled", `Container image "nginx" already present on machine`})

	blocks := eventsBlocks(r.out)
	if len(blocks) != 3 {
		t.Fatalf("want an Events block at each of the 3 polls, got %d:\n%s", len(blocks), r.out)
	}
	for i, want := range []string{first, second, third} {
		if blocks[i] != want {
			t.Errorf("Events block of poll %d:\nwant:\n%s\ngot:\n%s", i+1, want, blocks[i])
		}
	}
	if got := strings.Count(r.out, "Release prod/web"); got != 1 {
		t.Errorf("new events alone must not reprint the table: want 1 snapshot, got %d:\n%s", got, r.out)
	}
	// polls with only new events print the header line and the Events block, nothing else
	for _, p := range []struct{ from, to, block string }{
		{"[12:00:02 +2s] unhealthy\n", "\n[12:00:04 +4s] unhealthy\n", second},
		{"[12:00:04 +4s] unhealthy\n", "\n[12:00:04 +4s] timed out", third},
	} {
		i, j := strings.Index(r.out, p.from), strings.Index(r.out, p.to)
		if i < 0 || j < i {
			t.Errorf("want %q followed by %q:\n%s", p.from, p.to, r.out)
			continue
		}
		if got, want := r.out[i+len(p.from):j], "\nEvents:\n"+p.block; got != want {
			t.Errorf("after %q:\nwant:\n%q\ngot:\n%q", p.from, want, got)
		}
	}
	if strings.Contains(r.out, "unrelated pod") {
		t.Errorf("unrelated events must not be printed:\n%s", r.out)
	}
}

func TestHealthEventsWaitTailWarningPrintsNoEventsBlock(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"default", nil},
		{"explicit warning", []string{"--events", "warning"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := eventsCluster(t)
			r := runWait(t, c, func(n int, cl *Clients) {
				if n == 1 {
					createEvent(t, cl, "n4", "Normal", "Pod", "web-aaa", "Pulling", `Pulling image "nginx"`, "2026-10-18T12:00:01Z", 1)
				}
			}, append([]string{"health", "web", "--wait", "--tail", "--logs", "5", "--timeout", "4s", "--interval", "2s"}, tt.args...)...)
			wantProblems(t, r.err, true)
			if strings.Contains(r.out, "\nEvents:\n") || strings.Contains(r.out, "Pulling") || strings.Contains(r.out, "Normal") {
				t.Fatalf("no Events block and no Normal events with --events warning:\n%s", r.out)
			}
			if strings.Count(r.out, "] unhealthy") != 1 {
				t.Fatalf("nothing new to print after the first poll:\n%s", r.out)
			}
		})
	}
}

// recordEventCalls records every call on events (verb and field selector of lists) and lets the fake
// serve it as usual.
func recordEventCalls(c *cluster) func() []string {
	var mu sync.Mutex
	var calls []string
	c.dynamicReactors = append(c.dynamicReactors, func(dyn *dynamicfake.FakeDynamicClient) {
		dyn.PrependReactor("*", "events", func(a clienttesting.Action) (bool, runtime.Object, error) {
			call := a.GetVerb()
			if l, ok := a.(clienttesting.ListAction); ok {
				call += " " + l.GetListRestrictions().Fields.String()
			}
			mu.Lock()
			calls = append(calls, call)
			mu.Unlock()
			return false, nil, nil
		})
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}
}

func TestHealthEventsListing(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"default", nil, "list type=Warning"},
		{"warning", []string{"--events", "warning"}, "list type=Warning"},
		{"all lists once without a type filter", []string{"--events", "all"}, "list "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := eventsCluster(t)
			calls := recordEventCalls(c)
			_, err := run(t, c, "prod", append([]string{"health", "web"}, tt.args...)...)
			wantProblems(t, err, true)
			if got := calls(); len(got) != 1 || got[0] != tt.want {
				t.Fatalf("calls on events = %q, want exactly [%q] (read-only, one list per namespace)", got, tt.want)
			}
		})
	}
}

func TestHealthEventsTailRequiresLogsOrEventsAll(t *testing.T) {
	t.Parallel()
	const want = "--tail requires --logs, --all-logs or --events all"
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"default events", []string{"--wait", "--tail"}},
		{"explicit warning", []string{"--wait", "--tail", "--events", "warning"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			o := NewOptions()
			o.Out, o.ErrOut, o.Now = &out, &bytes.Buffer{}, func() time.Time { return now }
			calls := 0
			o.NewClients = func(*Options) (*Clients, error) {
				calls++
				return nil, errors.New("cluster accessed")
			}
			cmd := NewRootCommand(o)
			cmd.SetArgs(append([]string{"health", "web"}, tt.args...))
			err := cmd.ExecuteContext(context.Background())
			if err == nil || err.Error() != want {
				t.Fatalf("want error %q, got %v", want, err)
			}
			if calls != 0 {
				t.Fatalf("the flags must be checked before the cluster is accessed")
			}
		})
	}
}

// The command of the issue: follow a rollout's events without any pod logs.
func TestHealthEventsWaitTailAllWithoutLogs(t *testing.T) {
	t.Parallel()
	c := recoveringCluster(t)
	c.rawEvent("w1", "Warning", "Pod", "web-aaa", "BackOff", "Back-off restarting failed container", "2026-10-18T11:55:00Z", 3)
	c.rawEvent("n1", "Normal", "Deployment", "web", "ScalingReplicaSet", "Scaled up replica set web-5d8f to 3", "2026-10-18T11:50:00Z", 1)
	r := runWait(t, c, func(n int, cl *Clients) {
		if n == 1 {
			createEvent(t, cl, "n2", "Normal", "Pod", "web-aaa", "Pulling", `Pulling image "nginx"`, "2026-10-18T12:00:01Z", 1)
		}
	}, "health", "web", "--wait", "--tail", "--events", "all", "--timeout", "4s", "--interval", "2s")
	wantProblems(t, r.err, true)

	header := []string{"TIME", "TYPE", "OBJECT", "REASON", "MESSAGE"}
	first := tableText(header,
		[]string{"11:50:00", "Normal", "Deployment/web", "ScalingReplicaSet", "Scaled up replica set web-5d8f to 3"},
		[]string{"11:55:00", "Warning", "Pod/web-aaa", "BackOff", "Back-off restarting failed container"},
	)
	second := tableText(header, []string{"12:00:01", "Normal", "Pod/web-aaa", "Pulling", `Pulling image "nginx"`})

	blocks := eventsBlocks(r.out)
	if len(blocks) != 2 {
		t.Fatalf("want an Events block at the first two polls, got %d:\n%s", len(blocks), r.out)
	}
	for i, want := range []string{first, second} {
		if blocks[i] != want {
			t.Errorf("Events block of poll %d:\nwant:\n%s\ngot:\n%s", i+1, want, blocks[i])
		}
	}
	// the first poll prints its header line, the state table, then the Events block
	poll := strings.Index(r.out, "] unhealthy\n")
	table := strings.Index(r.out, "Release prod/web")
	events := strings.Index(r.out, "\nEvents:\n")
	if poll < 0 || table < poll || events < table {
		t.Errorf("want the poll header, the state table and the Events block in that order:\n%s", r.out)
	}
	if got := strings.Count(r.out, "Release prod/web"); got != 1 {
		t.Errorf("new events alone must not reprint the table: want 1 snapshot, got %d:\n%s", got, r.out)
	}
	if len(c.logCalls) != 0 {
		t.Errorf("no pod logs are read without --logs or --all-logs, got requests %v", c.logCalls)
	}
}

// With --tail --events all the Events block is the only place events are shown: the state table
// carries neither event section, so a warning is not printed twice.
func TestHealthEventsWaitTailAllTableHasNoEventSections(t *testing.T) {
	t.Parallel()
	r := runWait(t, eventsCluster(t), nil,
		"health", "web", "--wait", "--tail", "--logs", "5", "--events", "all", "--timeout", "4s", "--interval", "2s")
	wantProblems(t, r.err, true)
	for _, s := range []string{"Warning events (last hour):", "Normal events (last hour):"} {
		if strings.Contains(r.out, s) {
			t.Errorf("the state table must not carry %q with --tail --events all:\n%s", s, r.out)
		}
	}
	if got := strings.Count(r.out, "Back-off restarting failed container"); got != 1 {
		t.Errorf("the warning must be printed exactly once (in the Events block), got %d:\n%s", got, r.out)
	}
	if blocks := eventsBlocks(r.out); len(blocks) == 0 || !strings.Contains(blocks[0], "Back-off restarting failed container") {
		t.Errorf("the warning belongs to the first Events block:\n%s", r.out)
	}
}

func TestHealthEventsWaitTailWarningKeepsWarningSection(t *testing.T) {
	t.Parallel()
	r := runWait(t, eventsCluster(t), nil,
		"health", "web", "--wait", "--tail", "--logs", "5", "--timeout", "4s", "--interval", "2s")
	wantProblems(t, r.err, true)
	if got := strings.Count(r.out, "Warning events (last hour):"); got != 1 {
		t.Errorf("want the Warning events section in the snapshot, got %d:\n%s", got, r.out)
	}
	if !strings.Contains(r.out, "Back-off restarting failed container") {
		t.Errorf("want the warning shown:\n%s", r.out)
	}
}
