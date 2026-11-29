package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/release/common"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

var statefulSetKind = kindInfo{schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}, "statefulsets", true}

// driftIgnoreJSON is the part of `drift -o json` the ignore tests look at.
type driftIgnoreJSON struct {
	Warnings  []string `json:"warnings"`
	Resources []struct {
		Kind      string   `json:"kind"`
		Namespace string   `json:"namespace"`
		Name      string   `json:"name"`
		Status    string   `json:"status"`
		Changes   []string `json:"changes"`
		Diff      string   `json:"diff"`
		Ignored   []struct {
			Path   string `json:"path"`
			Reason string `json:"reason"`
		} `json:"ignored"`
	} `json:"resources"`
}

func parseDriftIgnore(t *testing.T, out string) driftIgnoreJSON {
	t.Helper()
	var res driftIgnoreJSON
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	return res
}

// row returns the "Kind/name" row of the report.
func (r driftIgnoreJSON) row(t *testing.T, ref string) (status string, changes []string, ignored []string) {
	t.Helper()
	for _, row := range r.Resources {
		if row.Kind+"/"+row.Name == ref {
			for _, ig := range row.Ignored {
				ignored = append(ignored, ig.Path+" ("+ig.Reason+")")
			}
			return row.Status, row.Changes, ignored
		}
	}
	t.Fatalf("no row %s in %+v", ref, r.Resources)
	return "", nil, nil
}

func liveObject(apiVersion, kind, ns, name string, fields map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"name": name}
	if ns != "" {
		meta["namespace"] = ns
	}
	obj := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
	for k, v := range fields {
		obj[k] = v
	}
	return &unstructured.Unstructured{Object: obj}
}

func liveHPA(ns, name, targetAPIVersion, targetKind, target string) *unstructured.Unstructured {
	ref := map[string]any{"kind": targetKind, "name": target}
	if targetAPIVersion != "" {
		ref["apiVersion"] = targetAPIVersion
	}
	return liveObject("autoscaling/v2", "HorizontalPodAutoscaler", ns, name, map[string]any{
		"spec": map[string]any{"scaleTargetRef": ref, "minReplicas": int64(1), "maxReplicas": int64(10)},
	})
}

const ignoreManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 2
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cfg
data:
  k: declared-k
  other: declared-other
`

// ignoreCluster has a Deployment whose replicas drifted and a ConfigMap whose two keys drifted.
func ignoreCluster(t *testing.T) *cluster {
	t.Helper()
	c := newCluster(t)
	c.release("api", "prod", 1, common.StatusDeployed, ignoreManifest)
	c.live = append(c.live,
		liveObject("apps/v1", "Deployment", "prod", "web", map[string]any{"spec": map[string]any{"replicas": int64(5)}}),
		liveObject("v1", "ConfigMap", "prod", "cfg", map[string]any{"data": map[string]any{"k": "live-k", "other": "live-other"}}),
	)
	return c
}

func TestDriftIgnoreFlag(t *testing.T) {
	t.Parallel()
	type want struct {
		status  string
		changes []string
		ignored []string
	}
	tests := []struct {
		name     string
		args     []string
		problems bool
		rows     map[string]want
	}{
		{
			name:     "every change ignored is in-sync",
			args:     []string{"--ignore", "Deployment:/spec/replicas", "--ignore", "ConfigMap:/data/k", "--ignore", "ConfigMap:/data/other"},
			problems: false,
			rows: map[string]want{
				"Deployment/web": {"in-sync", nil, []string{"/spec/replicas (--ignore)"}},
				"ConfigMap/cfg":  {"in-sync", nil, []string{"/data/k (--ignore)", "/data/other (--ignore)"}},
			},
		},
		{
			name:     "whole subtree",
			args:     []string{"--ignore", "ConfigMap:/data", "--ignore", "Deployment:/spec"},
			problems: false,
			rows: map[string]want{
				"Deployment/web": {"in-sync", nil, []string{"/spec (--ignore)"}},
				"ConfigMap/cfg":  {"in-sync", nil, []string{"/data (--ignore)"}},
			},
		},
		{
			name:     "star matches any kind",
			args:     []string{"--ignore", "*:/spec/replicas"},
			problems: true,
			rows: map[string]want{
				"Deployment/web": {"in-sync", nil, []string{"/spec/replicas (--ignore)"}},
				"ConfigMap/cfg":  {"drifted", []string{"/data/k", "/data/other"}, nil},
			},
		},
		{
			name:     "one of two drifted fields keeps the other",
			args:     []string{"--ignore", "ConfigMap:/data/k"},
			problems: true,
			rows: map[string]want{
				"Deployment/web": {"drifted", []string{"/spec/replicas"}, nil},
				"ConfigMap/cfg":  {"drifted", []string{"/data/other"}, []string{"/data/k (--ignore)"}},
			},
		},
		{
			name:     "kind is case-sensitive",
			args:     []string{"--ignore", "deployment:/spec/replicas"},
			problems: true,
			rows: map[string]want{
				"Deployment/web": {"drifted", []string{"/spec/replicas"}, nil},
			},
		},
		{
			name:     "pointer present on neither side is not listed",
			args:     []string{"--ignore", "*:/data/missing", "--ignore", "Deployment:/spec/replicas"},
			problems: true,
			rows: map[string]want{
				"Deployment/web": {"in-sync", nil, []string{"/spec/replicas (--ignore)"}},
				"ConfigMap/cfg":  {"drifted", []string{"/data/k", "/data/other"}, nil},
			},
		},
		{
			name:     "no flag changes nothing",
			args:     nil,
			problems: true,
			rows: map[string]want{
				"Deployment/web": {"drifted", []string{"/spec/replicas"}, nil},
				"ConfigMap/cfg":  {"drifted", []string{"/data/k", "/data/other"}, nil},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"drift", "api", "-o", "json"}, tt.args...)
			out, err := run(t, ignoreCluster(t), "prod", args...)
			wantProblems(t, err, tt.problems)
			res := parseDriftIgnore(t, out)
			for ref, w := range tt.rows {
				status, changes, ignored := res.row(t, ref)
				if status != w.status || strings.Join(changes, ",") != strings.Join(w.changes, ",") || strings.Join(ignored, ",") != strings.Join(w.ignored, ",") {
					t.Errorf("%s: status %q changes %q ignored %q, want status %q changes %q ignored %q\n%s",
						ref, status, changes, ignored, w.status, w.changes, w.ignored, out)
				}
			}
			if len(res.Warnings) != 0 {
				t.Errorf("unexpected warnings %q", res.Warnings)
			}
		})
	}
}

func TestDriftIgnoredFieldLeavesDiffAndValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{"table", nil},
		{"values", []string{"--values"}},
		{"json", []string{"-o", "json"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"drift", "api", "--ignore", "ConfigMap:/data/k"}, tt.args...)
			out, err := run(t, ignoreCluster(t), "prod", args...)
			wantProblems(t, err, true)
			if !strings.Contains(out, "live-other") {
				t.Errorf("remaining drifted field missing:\n%s", out)
			}
			for _, unwanted := range []string{"live-k", "declared-k"} {
				if strings.Contains(out, unwanted) {
					t.Errorf("ignored field value %q shown:\n%s", unwanted, out)
				}
			}
			if tt.name == "values" && strings.Contains(out, "# removed: /data/k") {
				t.Errorf("ignored field listed as removed:\n%s", out)
			}
		})
	}
}

func TestDriftIgnoreInvalid(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		value string
	}{
		{"no colon", "Deployment/spec/replicas"},
		{"empty kind", ":/spec/replicas"},
		{"pointer without slash", "Deployment:spec/replicas"},
		{"empty pointer", "Deployment:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			o := NewOptions()
			o.Out, o.ErrOut, o.Now = &out, &bytes.Buffer{}, func() time.Time { return now }
			o.NewClients = func(*Options) (*Clients, error) { return nil, errors.New("cluster contacted") }
			cmd := NewRootCommand(o)
			cmd.SetArgs([]string{"drift", "api", "--ignore", "Deployment:/spec/replicas", "--ignore", tt.value})
			err := cmd.ExecuteContext(context.Background())
			want := `invalid --ignore "` + tt.value + `": want KIND:/json/pointer`
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want %q before any cluster call", err, want)
			}
		})
	}
}

// hpaManifest has a Deployment and a StatefulSet in prod whose live replicas were changed by autoscalers.
const hpaManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 2
---
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: db
spec:
  replicas: 1
`

func hpaCluster(t *testing.T, hpas ...*unstructured.Unstructured) *cluster {
	t.Helper()
	c := newCluster(t)
	c.extraKinds = []kindInfo{statefulSetKind}
	c.release("api", "prod", 1, common.StatusDeployed, hpaManifest)
	c.live = append(c.live,
		liveObject("apps/v1", "Deployment", "prod", "web", map[string]any{"spec": map[string]any{"replicas": int64(5)}}),
		liveObject("apps/v1", "StatefulSet", "prod", "db", map[string]any{"spec": map[string]any{"replicas": int64(3)}}),
	)
	for _, h := range hpas {
		c.live = append(c.live, h)
	}
	return c
}

func TestDriftHPAManagedReplicas(t *testing.T) {
	t.Parallel()
	type want struct {
		status  string
		ignored []string
	}
	tests := []struct {
		name     string
		hpas     []*unstructured.Unstructured
		problems bool
		rows     map[string]want
	}{
		{
			name:     "deployment and statefulset",
			hpas:     []*unstructured.Unstructured{liveHPA("prod", "web", "apps/v1", "Deployment", "web"), liveHPA("prod", "db-hpa", "apps/v1", "StatefulSet", "db")},
			problems: false,
			rows: map[string]want{
				"Deployment/web": {"in-sync", []string{"/spec/replicas (managed by HPA web)"}},
				"StatefulSet/db": {"in-sync", []string{"/spec/replicas (managed by HPA db-hpa)"}},
			},
		},
		{
			name:     "empty target apiVersion and other apps version",
			hpas:     []*unstructured.Unstructured{liveHPA("prod", "web", "", "Deployment", "web"), liveHPA("prod", "db", "apps/v1beta2", "StatefulSet", "db")},
			problems: false,
			rows: map[string]want{
				"Deployment/web": {"in-sync", []string{"/spec/replicas (managed by HPA web)"}},
				"StatefulSet/db": {"in-sync", []string{"/spec/replicas (managed by HPA db)"}},
			},
		},
		{
			name:     "only the targeted workload",
			hpas:     []*unstructured.Unstructured{liveHPA("prod", "web", "apps/v1", "Deployment", "web")},
			problems: true,
			rows: map[string]want{
				"Deployment/web": {"in-sync", []string{"/spec/replicas (managed by HPA web)"}},
				"StatefulSet/db": {"drifted", nil},
			},
		},
		{
			name: "HPA in another namespace, for another name, kind or group does not apply",
			hpas: []*unstructured.Unstructured{
				liveHPA("staging", "web", "apps/v1", "Deployment", "web"),
				liveHPA("prod", "web2", "apps/v1", "Deployment", "web2"),
				liveHPA("prod", "kind-mismatch", "apps/v1", "StatefulSet", "web"),
				liveHPA("prod", "rollout", "argoproj.io/v1alpha1", "Rollout", "db"),
				liveHPA("prod", "foreign", "example.com/v1", "StatefulSet", "db"),
			},
			problems: true,
			rows: map[string]want{
				"Deployment/web": {"drifted", nil},
				"StatefulSet/db": {"drifted", nil},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, err := run(t, hpaCluster(t, tt.hpas...), "prod", "drift", "api", "-o", "json")
			wantProblems(t, err, tt.problems)
			res := parseDriftIgnore(t, out)
			for ref, w := range tt.rows {
				status, changes, ignored := res.row(t, ref)
				if status != w.status || strings.Join(ignored, ",") != strings.Join(w.ignored, ",") {
					t.Errorf("%s: status %q changes %q ignored %q, want status %q ignored %q\n%s", ref, status, changes, ignored, w.status, w.ignored, out)
				}
				if w.status == "drifted" && strings.Join(changes, ",") != "/spec/replicas" {
					t.Errorf("%s: changes %q, want [/spec/replicas]", ref, changes)
				}
			}
			if len(res.Warnings) != 0 {
				t.Errorf("unexpected warnings %q", res.Warnings)
			}
		})
	}
}

func TestDriftHPAWithIgnoreFlag(t *testing.T) {
	t.Parallel()
	c := hpaCluster(t, liveHPA("prod", "web", "apps/v1", "Deployment", "web"))
	out, err := run(t, c, "prod", "drift", "api", "-o", "json", "--ignore", "StatefulSet:/spec/replicas")
	wantProblems(t, err, false)
	res := parseDriftIgnore(t, out)
	if _, _, ignored := res.row(t, "Deployment/web"); strings.Join(ignored, ",") != "/spec/replicas (managed by HPA web)" {
		t.Errorf("Deployment/web ignored = %q", ignored)
	}
	if _, _, ignored := res.row(t, "StatefulSet/db"); strings.Join(ignored, ",") != "/spec/replicas (--ignore)" {
		t.Errorf("StatefulSet/db ignored = %q", ignored)
	}
}

// hpaListForbidden returns clients whose dynamic client refuses to list HorizontalPodAutoscalers.
func hpaListForbidden(t *testing.T, c *cluster) *Clients {
	t.Helper()
	cl := c.clients("prod")
	cl.Cluster.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "horizontalpodautoscalers", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "autoscaling", Resource: "horizontalpodautoscalers"}, "", errors.New("no RBAC"))
	})
	return cl
}

func TestDriftHPAListForbidden(t *testing.T) {
	t.Parallel()
	const prefix = "cannot list HorizontalPodAutoscalers in prod: "
	const suffix = "; spec.replicas of scaled workloads is compared"
	tests := []struct {
		name  string
		check func(t *testing.T, out string)
	}{
		{"json", func(t *testing.T, out string) {
			res := parseDriftIgnore(t, out)
			if len(res.Warnings) != 1 {
				t.Fatalf("warnings = %q, want one\n%s", res.Warnings, out)
			}
			w := res.Warnings[0]
			if !strings.HasPrefix(w, prefix) || !strings.HasSuffix(w, suffix) || !strings.Contains(w, "forbidden") {
				t.Errorf("warning = %q", w)
			}
			status, changes, ignored := res.row(t, "Deployment/web")
			if status != "drifted" || strings.Join(changes, ",") != "/spec/replicas" || len(ignored) != 0 {
				t.Errorf("Deployment/web: status %q changes %q ignored %q, want drifted replicas", status, changes, ignored)
			}
		}},
		{"table", func(t *testing.T, out string) {
			var line string
			for l := range strings.SplitSeq(out, "\n") {
				if strings.HasPrefix(l, "warning: ") {
					line = l
				}
			}
			if !strings.HasPrefix(line, "warning: "+prefix) || !strings.HasSuffix(line, suffix) {
				t.Fatalf("missing HPA warning line:\n%s", out)
			}
			if !strings.Contains(out, "/spec/replicas") || !strings.Contains(out, "drifted") {
				t.Errorf("replicas drift not reported:\n%s", out)
			}
			if strings.Index(out, "warning: ") < strings.Index(out, "--- Deployment prod/web") {
				t.Errorf("warning must come after the diffs:\n%s", out)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := hpaCluster(t, liveHPA("prod", "web", "apps/v1", "Deployment", "web"))
			args := []string{"drift", "api"}
			if tt.name == "json" {
				args = append(args, "-o", "json")
			}
			out, err := runWithClients(t, hpaListForbidden(t, c), args...)
			wantProblems(t, err, true)
			tt.check(t, out)
		})
	}
}

func TestDriftHPAListCalls(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		manifest string
		want     int32
	}{
		{"no workloads, no listing", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cfg\ndata:\n  k: v\n", 0},
		{"once per namespace", hpaManifest, 1},
		{"each namespace of the workloads", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n---\napiVersion: apps/v1\nkind: StatefulSet\nmetadata:\n  name: db\n  namespace: data\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cfg\n  namespace: other\n", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.extraKinds = []kindInfo{statefulSetKind}
			c.release("api", "prod", 1, common.StatusDeployed, tt.manifest)
			cl := c.clients("prod")
			var calls atomic.Int32
			cl.Cluster.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "horizontalpodautoscalers", func(clienttesting.Action) (bool, runtime.Object, error) {
				calls.Add(1)
				return false, nil, nil
			})
			_, _ = runWithClients(t, cl, "drift", "api", "-o", "json")
			if got := calls.Load(); got != tt.want {
				t.Errorf("HPA list calls = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestDriftIgnoredTable covers the human output: the Ignored fields section after the table and the
// immutable section and before the diffs, with cluster-scoped objects shown without a namespace.
func TestDriftIgnoredTable(t *testing.T) {
	c := newCluster(t)
	c.release("api", "prod", 1, common.StatusDeployed, `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 2
  selector:
    matchLabels:
      app: web
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cfg
data:
  k: declared-k
  other: declared-other
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: reader
  annotations:
    note: declared
rules: []
`)
	c.live = append(c.live,
		liveObject("apps/v1", "Deployment", "prod", "web", map[string]any{"spec": map[string]any{
			"replicas": int64(5),
			"selector": map[string]any{"matchLabels": map[string]any{"app": "web-old"}},
		}}),
		liveObject("v1", "ConfigMap", "prod", "cfg", map[string]any{"data": map[string]any{"k": "live-k", "other": "live-other"}}),
		liveObject("rbac.authorization.k8s.io/v1", "ClusterRole", "", "reader", map[string]any{
			"metadata": map[string]any{"name": "reader", "annotations": map[string]any{"note": "live"}},
			"rules":    []any{},
		}),
		liveHPA("prod", "web", "apps/v1", "Deployment", "web"),
	)
	out, err := run(t, c, "prod", "drift", "api", "--ignore", "ConfigMap:/data/k", "--ignore", "*:/metadata/annotations/note")
	wantProblems(t, err, true)
	for _, want := range []string{
		"\nIgnored fields:\n",
		"  Deployment prod/web /spec/replicas (managed by HPA web)\n",
		"  ConfigMap prod/cfg /data/k (--ignore)\n",
		"  ClusterRole reader /metadata/annotations/note (--ignore)\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Deployment prod/web /metadata/annotations/note") || strings.Contains(out, "ConfigMap prod/cfg /metadata/annotations/note") {
		t.Errorf("a rule whose pointer exists on neither side must not be listed:\n%s", out)
	}
	table, immutable, ignored, diff := strings.Index(out, "STATUS"), strings.Index(out, driftImmutableHeader), strings.Index(out, "Ignored fields:"), strings.Index(out, "\n--- ")
	if table < 0 || immutable < 0 || diff < 0 || table >= immutable || immutable >= ignored || ignored >= diff {
		t.Fatalf("want table, immutable section, ignored section, diffs in that order:\n%s", out)
	}
	golden(t, out)
}

func TestDriftNoIgnoredSectionWithoutIgnores(t *testing.T) {
	t.Parallel()
	out, err := run(t, ignoreCluster(t), "prod", "drift", "api")
	wantProblems(t, err, true)
	if strings.Contains(out, "Ignored fields") || strings.Contains(out, "warning:") {
		t.Fatalf("no ignore rules, no HPA: nothing to report:\n%s", out)
	}
}

// TestDriftIgnoredImmutableField: an ignored immutable field is no longer drift, so it leaves the
// immutable section too.
func TestDriftIgnoredImmutableField(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		check func(t *testing.T, out string)
	}{
		{"json", func(t *testing.T, out string) {
			status, changes, ignored := parseDriftIgnore(t, out).row(t, "Deployment/web")
			if status != "in-sync" || len(changes) != 0 || strings.Join(ignored, ",") != "/spec/selector (--ignore)" {
				t.Errorf("Deployment/web: status %q changes %q ignored %q, want in-sync with /spec/selector (--ignore)\n%s", status, changes, ignored, out)
			}
			var raw struct {
				Resources []map[string]json.RawMessage `json:"resources"`
			}
			if err := json.Unmarshal([]byte(out), &raw); err != nil {
				t.Fatal(err)
			}
			for _, row := range raw.Resources {
				if _, ok := row["immutable"]; ok {
					t.Errorf("ignored immutable field still has an immutable key:\n%s", out)
				}
			}
		}},
		{"table", func(t *testing.T, out string) {
			if strings.Contains(out, "Immutable fields") || strings.Contains(out, "kubectl") {
				t.Errorf("ignored immutable field still in the immutable section:\n%s", out)
			}
			if !strings.Contains(out, "  Deployment prod/web /spec/selector (--ignore)\n") {
				t.Errorf("ignored selector not listed:\n%s", out)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.release("api", "prod", 1, common.StatusDeployed, `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 2
  selector:
    matchLabels:
      app: web
`)
			c.live = append(c.live, liveObject("apps/v1", "Deployment", "prod", "web", map[string]any{"spec": map[string]any{
				"replicas": int64(2),
				"selector": map[string]any{"matchLabels": map[string]any{"app": "web-old"}},
			}}))
			args := []string{"drift", "api", "--ignore", "Deployment:/spec/selector"}
			if tt.name == "json" {
				args = append(args, "-o", "json")
			}
			out, err := run(t, c, "prod", args...)
			wantProblems(t, err, false)
			tt.check(t, out)
		})
	}
}

// TestDriftIgnoredSecretKey: ignoring one Secret key keeps the other reported and masked, and no
// value of either key leaks.
func TestDriftIgnoredSecretKey(t *testing.T) {
	t.Parallel()
	secrets := []string{"declared-a", "declared-b", "live-a", "live-b"}
	for _, format := range []string{"table", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.release("api", "prod", 1, common.StatusDeployed, "apiVersion: v1\nkind: Secret\nmetadata:\n  name: creds\ndata:\n  a: "+b64("declared-a")+"\n  b: "+b64("declared-b")+"\n")
			c.live = append(c.live, liveObject("v1", "Secret", "prod", "creds", map[string]any{
				"data": map[string]any{"a": b64("live-a"), "b": b64("live-b")},
			}))
			out, err := run(t, c, "prod", "drift", "api", "-o", format, "--ignore", "Secret:/data/a")
			wantProblems(t, err, true)
			for _, s := range secrets {
				if strings.Contains(out, s) || strings.Contains(out, b64(s)) {
					t.Errorf("leaked %q:\n%s", s, out)
				}
			}
			// The JSON encoder escapes < and >.
			text := strings.NewReplacer("\\u003c", "<", "\\u003e", ">").Replace(out)
			if !strings.Contains(text, "<masked") {
				t.Errorf("remaining key not masked:\n%s", out)
			}
			// Diff lines are "-  b: ..." / "+  b: ...": key b stays, key a is gone.
			if strings.Contains(text, "  a:") || !strings.Contains(text, "  b: <masked") {
				t.Errorf("diff must show masked b and not a:\n%s", out)
			}
			if format == "table" {
				if !strings.Contains(out, "/data/b") || !strings.Contains(out, "  Secret prod/creds /data/a (--ignore)\n") {
					t.Errorf("want /data/b reported and /data/a listed as ignored:\n%s", out)
				}
				return
			}
			res := parseDriftIgnore(t, out)
			status, changes, ignored := res.row(t, "Secret/creds")
			if status != "drifted" || strings.Join(changes, ",") != "/data/b" || strings.Join(ignored, ",") != "/data/a (--ignore)" {
				t.Errorf("Secret/creds: status %q changes %q ignored %q, want drifted [/data/b] ignored [/data/a (--ignore)]\n%s", status, changes, ignored, out)
			}
		})
	}
}
