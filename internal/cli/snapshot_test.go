package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/release/common"
	rspb "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"

	"github.com/aakuz/helm-debug/internal/helm"
)

// snapTime is how the fixed test clock (now) appears in snapshot names.
const snapTime = "20261018T120000Z"

// snapParts is the fixed order of the parts in meta.json.
var snapParts = []string{"records", "history", "values", "values-all", "manifests", "resources", "drift", "health", "hooks", "flux", "argo", "events", "pods", "logs"}

const snapManifest = `---
# Source: api/templates/deployment.yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  replicas: 3
  selector: {matchLabels: {app: api}}
`

var snapHooks = []*rspb.Hook{
	{
		Name: "api-migrate", Kind: "Job", Path: "api/templates/migrate.yaml",
		Events:   []rspb.HookEvent{rspb.HookPreUpgrade},
		Manifest: "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: api-migrate\n",
	},
	{
		Name: "api-test", Kind: "Pod", Path: "api/templates/tests/test.yaml",
		Events:   []rspb.HookEvent{rspb.HookTest},
		Manifest: "apiVersion: v1\nkind: Pod\nmetadata:\n  name: api-test\nspec:\n  containers:\n  - {name: test, image: busybox}\n",
	},
}

// longLine checks that whole logs are written: health cuts lines at maxLogLine, the snapshot must not.
var longLine = strings.Repeat("x", maxLogLine+100)

// snapCluster builds release "api" in "prod" (revision 1 superseded, 2 deployed) with a Deployment whose
// live replicas differ from the declared ones (drift), a hook Job and a hook test Pod, and their pods:
//   - api-aaa: init container (terminated), main (running, restarted twice), sidecar (running);
//   - api-bbb: main waiting and never started (no log);
//   - api-migrate-xyz: pod of the hook Job;
//   - api-test: the hook test Pod (found by name);
//   - other-1: a pod of another app, not part of the release.
func snapCluster(t *testing.T) *cluster {
	t.Helper()
	return snapClusterWith(t, snapManifest)
}

// snapClusterWith is snapCluster with the given release manifest.
func snapClusterWith(t *testing.T, manifest string) *cluster {
	t.Helper()
	c := newCluster(t)
	c.extraKinds = append(c.extraKinds, podKind)
	c.serverVersion = "v1.31.0"
	for v, st := range map[int]common.Status{1: common.StatusSuperseded, 2: common.StatusDeployed} {
		rel := &rspb.Release{
			Name: "api", Namespace: "prod", Version: v, Manifest: manifest, Hooks: snapHooks,
			Config: map[string]any{"replicas": 3},
			Info:   &rspb.Info{Status: st, LastDeployed: now.Add(-time.Duration(10-v) * time.Hour)},
			Chart: &chart.Chart{
				Metadata: &chart.Metadata{Name: "api", Version: fmt.Sprintf("1.%d.0", v)},
				Values:   map[string]any{"replicas": 1, "image": map[string]any{"tag": "latest"}},
			},
		}
		if err := driver.NewSecrets(c.kube.CoreV1().Secrets("prod")).Create(fmt.Sprintf("sh.helm.release.v1.api.v%d", v), rel); err != nil {
			t.Fatal(err)
		}
	}
	// Records of another release and a plain Secret in the same namespace must stay out of records/.
	c.release("other", "prod", 1, common.StatusDeployed, "")
	if _, err := c.kube.CoreV1().Secrets("prod").Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "db-password", Namespace: "prod"}, Data: map[string][]byte{"password": []byte("hunter2")},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dirtyRecords(t, c)
	c.yaml(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: prod
  generation: 1
  annotations: {meta.helm.sh/release-name: api, meta.helm.sh/release-namespace: prod}
  labels: {app.kubernetes.io/managed-by: Helm}
spec:
  replicas: 1
  selector: {matchLabels: {app: api}}
status: {observedGeneration: 1, replicas: 1, updatedReplicas: 1, readyReplicas: 1, availableReplicas: 1}
`)
	c.yaml(`apiVersion: batch/v1
kind: Job
metadata: {name: api-migrate, namespace: prod}
spec:
  selector: {matchLabels: {job-name: api-migrate}}
status: {succeeded: 1}
`)
	c.yaml(`apiVersion: v1
kind: Pod
metadata:
  name: api-aaa
  namespace: prod
  labels: {app: api}
  managedFields: [{manager: kubelet, operation: Update, apiVersion: v1}]
spec:
  initContainers: [{name: init, image: busybox}]
  containers: [{name: main, image: api}, {name: sidecar, image: proxy}]
status:
  phase: Running
  conditions: [{type: Ready, status: "True"}]
  initContainerStatuses:
  - {name: init, ready: true, restartCount: 0, state: {terminated: {exitCode: 0, reason: Completed}}}
  containerStatuses:
  - {name: main, ready: true, restartCount: 2, state: {running: {startedAt: "2026-10-18T11:00:00Z"}}}
  - {name: sidecar, ready: true, restartCount: 0, state: {running: {startedAt: "2026-10-18T10:00:00Z"}}}
`)
	c.yaml(`apiVersion: v1
kind: Pod
metadata: {name: api-bbb, namespace: prod, labels: {app: api}}
spec:
  containers: [{name: main, image: api}]
status:
  phase: Pending
  containerStatuses:
  - {name: main, ready: false, restartCount: 0, state: {waiting: {reason: ContainerCreating}}}
`)
	c.yaml(`apiVersion: v1
kind: Pod
metadata: {name: api-migrate-xyz, namespace: prod, labels: {job-name: api-migrate}}
spec:
  containers: [{name: migrate, image: api}]
status:
  phase: Succeeded
  containerStatuses:
  - {name: migrate, ready: false, restartCount: 0, state: {terminated: {exitCode: 0, reason: Completed}}}
`)
	c.yaml(`apiVersion: v1
kind: Pod
metadata: {name: api-test, namespace: prod}
spec:
  containers: [{name: test, image: busybox}]
status:
  phase: Succeeded
  containerStatuses:
  - {name: test, ready: false, restartCount: 0, state: {terminated: {exitCode: 0, reason: Completed}}}
`)
	c.yaml(`apiVersion: v1
kind: Pod
metadata: {name: other-1, namespace: prod, labels: {app: other}}
spec:
  containers: [{name: main, image: other}]
status:
  phase: Running
  containerStatuses:
  - {name: main, ready: true, restartCount: 0, state: {running: {startedAt: "2026-10-18T10:00:00Z"}}}
`)
	c.event("api-aaa.backoff", "Warning", "Pod", "api-aaa", "BackOff", "Back-off restarting failed container", "2026-10-18T11:55:00Z", 3)
	c.event("api-aaa.pulled", "Normal", "Pod", "api-aaa", "Pulled", "Container image pulled", "2026-10-18T11:50:00Z", 1)
	c.event("other-1.backoff", "Warning", "Pod", "other-1", "BackOff", "other app", "2026-10-18T11:55:00Z", 1)
	c.setLog("api-aaa/init", "init done\n")
	c.setLog("api-aaa/main", "starting\n\x1b[31mERROR\x1b[0m boom\n"+longLine+"\n")
	c.setLog("api-aaa/main!previous", "panic: previous run\n")
	c.setLog("api-aaa/sidecar", "sidecar ok\n")
	c.setLog("api-migrate-xyz/migrate", "migrated\n")
	c.setLog("api-test/test", "tests passed\n")
	return c
}

// dirtyRecords gives the stored release records the server-side fields a snapshot must drop, so the
// cleaning checks are not vacuous.
func dirtyRecords(t *testing.T, c *cluster) {
	t.Helper()
	ctx := context.Background()
	list, err := c.kube.CoreV1().Secrets("prod").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		s := &list.Items[i]
		s.UID = "1234-uid"
		s.ResourceVersion = "4711"
		s.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
		s.Generation = 4
		s.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "helm", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1"}}
		if _, err := c.kube.CoreV1().Secrets("prod").Update(ctx, s, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		got, err := c.kube.CoreV1().Secrets("prod").Get(ctx, s.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got.UID == "" || got.ResourceVersion == "" || got.CreationTimestamp.IsZero() || len(got.ManagedFields) == 0 {
			t.Fatalf("precondition: stored record %s lacks server-side fields: %+v", s.Name, got.ObjectMeta)
		}
	}
}

// runSnap runs the CLI against fixed clients and returns stdout, stderr and the error.
func runSnap(t *testing.T, cl *Clients, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	o := NewOptions()
	o.Out, o.ErrOut, o.Now = &out, &errOut, func() time.Time { return now }
	o.NewClients = func(*Options) (*Clients, error) { return cl, nil }
	cmd := NewRootCommand(o)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

// knownCommand fails the test when err comes from cobra not knowing the snapshot command, so error-case
// tests cannot pass before the command exists.
func knownCommand(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("snapshot command missing: %v", err)
	}
}

// snapshotOK runs a snapshot that must succeed (exit 0).
func snapshotOK(t *testing.T, cl *Clients, args ...string) (stdout, stderr string) {
	t.Helper()
	out, errOut, err := runSnap(t, cl, append([]string{"snapshot"}, args...)...)
	knownCommand(t, err)
	if err != nil {
		t.Fatalf("snapshot failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	return out, errOut
}

// readTree returns the regular files under dir by slash-separated relative path.
func readTree(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		files[filepath.ToSlash(rel)] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// readArchive returns the regular files of a tar.gz with the top directory stripped, checking that every
// entry sits under top/, uses forward slashes, and that every regular file has mode 0600.
func readArchive(t *testing.T, path, top string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	tr := tar.NewReader(zr)
	files := map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("not tar: %v", err)
		}
		if strings.Contains(h.Name, `\`) {
			t.Errorf("entry %q uses a backslash", h.Name)
		}
		if !strings.HasPrefix(h.Name, top+"/") {
			t.Errorf("entry %q is not under %s/", h.Name, top)
			continue
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if h.FileInfo().Mode().Perm() != 0o600 {
			t.Errorf("entry %s mode %o, want 600", h.Name, h.FileInfo().Mode().Perm())
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[strings.TrimPrefix(h.Name, top+"/")] = b
	}
	return files
}

func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

type snapPart struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type snapMeta struct {
	HelmDebugVersion string     `json:"helmDebugVersion"`
	Time             string     `json:"time"`
	Release          string     `json:"release"`
	Namespace        string     `json:"namespace"`
	Revision         int        `json:"revision"`
	Storage          string     `json:"storage"`
	Context          string     `json:"context"`
	Server           string     `json:"server"`
	User             string     `json:"user"`
	Groups           []string   `json:"groups"`
	ShowSecrets      bool       `json:"showSecrets"`
	Parts            []snapPart `json:"parts"`
}

func parseMeta(t *testing.T, files map[string][]byte) snapMeta {
	t.Helper()
	b, ok := files["meta.json"]
	if !ok {
		t.Fatalf("meta.json missing; files: %v", sortedKeys(files))
	}
	var m snapMeta
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("meta.json is not JSON: %v\n%s", err, b)
	}
	return m
}

func (m snapMeta) part(t *testing.T, name string) snapPart {
	t.Helper()
	for _, p := range m.Parts {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("part %q missing from meta.json: %+v", name, m.Parts)
	return snapPart{}
}

func partNames(m snapMeta) []string {
	names := make([]string, len(m.Parts))
	for i, p := range m.Parts {
		names[i] = p.Name
	}
	return names
}

// expectedFiles is the file set of a snapshot of snapCluster with every part working.
var expectedFiles = []string{
	"drift.json",
	"events.json",
	"health.json",
	"history.json",
	"hooks.json",
	"logs/prod/api-aaa/init.log",
	"logs/prod/api-aaa/main.log",
	"logs/prod/api-aaa/main.previous.log",
	"logs/prod/api-aaa/sidecar.log",
	"logs/prod/api-migrate-xyz/migrate.log",
	"logs/prod/api-test/test.log",
	"manifests.yaml",
	"meta.json",
	"pods/prod/api-aaa.events.json",
	"pods/prod/api-aaa.json",
	"pods/prod/api-bbb.events.json",
	"pods/prod/api-bbb.json",
	"pods/prod/api-migrate-xyz.events.json",
	"pods/prod/api-migrate-xyz.json",
	"pods/prod/api-test.events.json",
	"pods/prod/api-test.json",
	"records/sh.helm.release.v1.api.v1.yaml",
	"records/sh.helm.release.v1.api.v2.yaml",
	"resources.json",
	"values-all.json",
	"values.json",
}

func mustJSON(t *testing.T, name string, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s is not valid JSON: %v\n%s", name, err, b)
	}
}

func TestSnapshot(t *testing.T) {
	t.Parallel()

	t.Run("fixture commands do not fail", func(t *testing.T) {
		// Guards the fixture: every part must be able to succeed, so the expected file set holds no error files.
		t.Parallel()
		for _, args := range [][]string{
			{"history", "api"}, {"values", "api"}, {"values", "api", "--all"}, {"manifests", "api", "--hooks"},
			{"resources", "api"}, {"drift", "api"}, {"health", "api"}, {"hooks", "api"},
		} {
			c := snapCluster(t)
			_, _, err := runSnap(t, c.clients("prod"), append(args, "-o", "json")...)
			if err != nil && !errors.Is(err, ErrProblems) {
				t.Errorf("%v on the fixture: %v", args, err)
			}
		}
		c := snapCluster(t)
		if _, _, err := runSnap(t, c.clients("prod"), "drift", "api", "-o", "json"); !errors.Is(err, ErrProblems) {
			t.Errorf("precondition: drift must find drift (ErrProblems) on the fixture, got %v", err)
		}
	})

	t.Run("writes the release state", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		cl := c.clients("prod")
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, cl, "api", "-n", "prod", "--output-dir", dir)
		files := readTree(t, dir)

		if got := sortedKeys(files); !slices.Equal(got, expectedFiles) {
			t.Fatalf("file set:\n got  %v\n want %v", got, expectedFiles)
		}

		for _, name := range []string{"records/sh.helm.release.v1.api.v1.yaml", "records/sh.helm.release.v1.api.v2.yaml"} {
			var rec map[string]any
			if err := yaml.Unmarshal(files[name], &rec); err != nil {
				t.Fatalf("%s is not YAML: %v", name, err)
			}
			if rec["apiVersion"] != "v1" || rec["kind"] != "Secret" {
				t.Errorf("%s: apiVersion %v kind %v, want v1 Secret", name, rec["apiVersion"], rec["kind"])
			}
			md, _ := rec["metadata"].(map[string]any)
			if md["name"] != strings.TrimSuffix(strings.TrimPrefix(name, "records/"), ".yaml") || md["namespace"] != "prod" {
				t.Errorf("%s: metadata name/namespace = %v/%v", name, md["name"], md["namespace"])
			}
			for _, k := range []string{"resourceVersion", "uid", "creationTimestamp", "managedFields", "generation", "selfLink"} {
				if _, ok := md[k]; ok {
					t.Errorf("%s: metadata.%s must be dropped", name, k)
				}
			}
			if labels, _ := md["labels"].(map[string]any); labels["owner"] != "helm" || labels["name"] != "api" {
				t.Errorf("%s: labels = %v, want owner=helm name=api kept", name, md["labels"])
			}
			if data, _ := rec["data"].(map[string]any); data["release"] == nil {
				t.Errorf("%s: data.release missing", name)
			}
		}

		for _, name := range []string{"history.json", "values-all.json", "resources.json", "drift.json", "health.json", "hooks.json"} {
			var v any
			mustJSON(t, name, files[name], &v)
		}
		var values map[string]any
		mustJSON(t, "values.json", files["values.json"], &values)
		if len(values) != 1 || values["replicas"] != float64(3) {
			t.Errorf("values.json = %v, want the user values {replicas: 3}", values)
		}
		var all map[string]any
		mustJSON(t, "values-all.json", files["values-all.json"], &all)
		if all["replicas"] != float64(3) || all["image"] == nil {
			t.Errorf("values-all.json = %v, want user values merged over chart defaults", all)
		}

		manifests := string(files["manifests.yaml"])
		if json.Valid(files["manifests.yaml"]) || !strings.Contains(manifests, "kind: Deployment") ||
			!strings.Contains(manifests, "name: api-migrate") || !strings.Contains(manifests, "name: api-test") {
			t.Errorf("manifests.yaml must be the plain YAML stream with hooks:\n%s", manifests)
		}

		var events []map[string]any
		mustJSON(t, "events.json", files["events.json"], &events)
		if !slices.ContainsFunc(events, func(e map[string]any) bool { return e["reason"] == "BackOff" && e["type"] == "Warning" }) {
			t.Errorf("events.json lacks the Warning event: %s", files["events.json"])
		}

		var pod map[string]any
		mustJSON(t, "pods/prod/api-aaa.json", files["pods/prod/api-aaa.json"], &pod)
		md, _ := pod["metadata"].(map[string]any)
		if pod["kind"] != "Pod" || md["name"] != "api-aaa" || pod["status"] == nil {
			t.Errorf("pods/prod/api-aaa.json is not the pod object: %s", files["pods/prod/api-aaa.json"])
		}
		if _, ok := md["managedFields"]; ok {
			t.Errorf("pods/prod/api-aaa.json keeps managedFields")
		}
		var podEvents []map[string]any
		mustJSON(t, "pods/prod/api-aaa.events.json", files["pods/prod/api-aaa.events.json"], &podEvents)
		for _, reason := range []string{"BackOff", "Pulled"} {
			if !slices.ContainsFunc(podEvents, func(e map[string]any) bool { return e["reason"] == reason }) {
				t.Errorf("pod events lack the %s event (events of any type): %s", reason, files["pods/prod/api-aaa.events.json"])
			}
		}
		// The fake ignores field selectors, so pin the query instead of the filtering.
		var selectors []string
		for _, a := range cl.Cluster.Dynamic.(*dynamicfake.FakeDynamicClient).Actions() {
			if l, ok := a.(clienttesting.ListAction); ok && a.GetResource().Resource == "events" {
				selectors = append(selectors, l.GetListRestrictions().Fields.String())
			}
		}
		if !slices.ContainsFunc(selectors, func(s string) bool {
			return strings.Contains(s, "involvedObject.name=api-aaa") && strings.Contains(s, "involvedObject.kind=Pod")
		}) {
			t.Errorf("no events list selects involvedObject kind=Pod name=api-aaa; field selectors: %q", selectors)
		}

		mainLog := string(files["logs/prod/api-aaa/main.log"])
		if strings.Contains(mainLog, "\x1b") || !strings.Contains(mainLog, "starting\nERROR boom\n") {
			t.Errorf("main.log must hold the sanitized log: %q", mainLog)
		}
		if !strings.Contains(mainLog, longLine) {
			t.Errorf("main.log must hold whole lines (no cut at %d runes)", maxLogLine)
		}
		for name, want := range map[string]string{
			"logs/prod/api-aaa/main.previous.log":   "panic: previous run",
			"logs/prod/api-aaa/init.log":            "init done",
			"logs/prod/api-aaa/sidecar.log":         "sidecar ok",
			"logs/prod/api-migrate-xyz/migrate.log": "migrated",
			"logs/prod/api-test/test.log":           "tests passed",
		} {
			if !strings.Contains(string(files[name]), want) {
				t.Errorf("%s = %q, want it to contain %q", name, files[name], want)
			}
		}
		calls := slices.Clone(c.logCalls)
		slices.Sort(calls)
		calls = slices.Compact(calls)
		wantCalls := []string{"prod/api-aaa/init", "prod/api-aaa/main", "prod/api-aaa/main!previous", "prod/api-aaa/sidecar", "prod/api-migrate-xyz/migrate", "prod/api-test/test"}
		if !slices.Equal(calls, wantCalls) {
			t.Errorf("log requests = %v, want %v (never-started and unrelated containers skipped)", calls, wantCalls)
		}
		for key, tail := range c.logTails {
			if tail > 0 {
				t.Errorf("log %s requested with tail %d, want the whole log (tail <= 0)", key, tail)
			}
		}

		m := parseMeta(t, files)
		if !slices.Equal(partNames(m), snapParts) {
			t.Errorf("parts = %v, want %v", partNames(m), snapParts)
		}
		for _, p := range m.Parts {
			want := "ok"
			if p.Name == "flux" || p.Name == "argo" {
				want = "skipped"
			}
			if p.Status != want {
				t.Errorf("part %s = %s (%s), want %s", p.Name, p.Status, p.Reason, want)
			}
		}
	})

	t.Run("configmap storage records", func(t *testing.T) {
		t.Parallel()
		cl := configMapClients(t, "prod", configMapRelease("api", "prod", 1, common.StatusDeployed))
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, cl, "api", "--output-dir", dir)
		files := readTree(t, dir)
		var rec map[string]any
		if err := yaml.Unmarshal(files["records/sh.helm.release.v1.api.v1.yaml"], &rec); err != nil {
			t.Fatalf("records/sh.helm.release.v1.api.v1.yaml: %v (files %v)", err, sortedKeys(files))
		}
		if rec["apiVersion"] != "v1" || rec["kind"] != "ConfigMap" {
			t.Errorf("record apiVersion %v kind %v, want v1 ConfigMap", rec["apiVersion"], rec["kind"])
		}
		if m := parseMeta(t, files); m.Storage != "configmap" || m.part(t, "records").Status != "ok" {
			t.Errorf("storage %q, records %+v; want configmap and ok", m.Storage, m.part(t, "records"))
		}
	})

	t.Run("file and directory modes", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("POSIX permissions")
		}
		c := snapCluster(t)
		dir := filepath.Join(t.TempDir(), "snap") // must not exist yet: the command creates it
		snapshotOK(t, c.clients("prod"), "api", "--output-dir", dir)
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("directory mode %o, want 700", fi.Mode().Perm())
		}
		n := 0
		err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			n++
			info, err := d.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("%s mode %o, want 600", p, info.Mode().Perm())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			t.Fatal("no files written")
		}
	})

	t.Run("existing empty directory is used", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		dir := t.TempDir()
		snapshotOK(t, c.clients("prod"), "api", "--output-dir", dir)
		if _, err := os.Stat(filepath.Join(dir, "meta.json")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("existing non-empty directory is refused before collecting", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		cl := c.clients("prod")
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := runSnap(t, cl, "snapshot", "api", "--output-dir", dir)
		knownCommand(t, err)
		if err == nil || errors.Is(err, ErrProblems) || !strings.Contains(err.Error(), dir) {
			t.Fatalf("want an error naming %s, got %v", dir, err)
		}
		if got := sortedKeys(readTree(t, dir)); !slices.Equal(got, []string{"keep.txt"}) {
			t.Errorf("directory changed: %v", got)
		}
		if len(c.logCalls) != 0 {
			t.Errorf("collected before checking the destination: log requests %v", c.logCalls)
		}
	})

	t.Run("output-dir and archive are exclusive", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		tmp := t.TempDir()
		_, _, err := runSnap(t, c.clients("prod"), "snapshot", "api", "--output-dir", filepath.Join(tmp, "d"), "--archive", filepath.Join(tmp, "a.tgz"))
		knownCommand(t, err)
		if err == nil || errors.Is(err, ErrProblems) || !strings.Contains(err.Error(), "output-dir") || !strings.Contains(err.Error(), "archive") {
			t.Fatalf("want an error naming both flags, got %v", err)
		}
		if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
			t.Errorf("wrote %v", entries)
		}
	})

	t.Run("existing archive is refused", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		path := filepath.Join(t.TempDir(), "snap.tgz")
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := runSnap(t, c.clients("prod"), "snapshot", "api", "--archive", path)
		knownCommand(t, err)
		if err == nil || errors.Is(err, ErrProblems) || !strings.Contains(err.Error(), path) {
			t.Fatalf("want an error naming %s, got %v", path, err)
		}
		if b, _ := os.ReadFile(path); string(b) != "old" {
			t.Errorf("archive overwritten")
		}
	})

	t.Run("unknown release writes nothing", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		tmp := t.TempDir()
		dir := filepath.Join(tmp, "snap")
		_, _, err := runSnap(t, c.clients("prod"), "snapshot", "nope", "--output-dir", dir)
		knownCommand(t, err)
		if !errors.Is(err, helm.ErrReleaseNotFound) {
			t.Fatalf("want ErrReleaseNotFound, got %v", err)
		}
		_, _, err = runSnap(t, c.clients("prod"), "snapshot", "nope", "--archive", filepath.Join(tmp, "snap.tgz"))
		if !errors.Is(err, helm.ErrReleaseNotFound) {
			t.Fatalf("archive: want ErrReleaseNotFound, got %v", err)
		}
		if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
			t.Errorf("wrote %v", entries)
		}
	})

	t.Run("archive holds the same files", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		snapshotOK(t, snapCluster(t).clients("prod"), "api", "--output-dir", filepath.Join(tmp, "dir"))
		archDir := t.TempDir()
		path := filepath.Join(archDir, "snap.tgz")
		snapshotOK(t, snapCluster(t).clients("prod"), "api", "--archive", path)

		entries, err := os.ReadDir(archDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "snap.tgz" {
			t.Errorf("--archive must write only the archive, found %v", entries)
		}
		if runtime.GOOS != "windows" {
			if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
				t.Errorf("archive mode %o, want 600", fi.Mode().Perm())
			}
		}
		if _, err := os.Stat("api-snapshot-" + snapTime); !os.IsNotExist(err) {
			t.Errorf("--archive created a default directory in the working directory (stat err %v)", err)
		}
		arch := readArchive(t, path, "api-snapshot-"+snapTime)
		want := sortedKeys(readTree(t, filepath.Join(tmp, "dir")))
		if got := sortedKeys(arch); !slices.Equal(got, want) {
			t.Fatalf("archive files:\n got  %v\n want %v", got, want)
		}
		parseMeta(t, arch)
	})

	t.Run("drift found is still ok", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, c.clients("prod"), "api", "--output-dir", dir)
		files := readTree(t, dir)
		m := parseMeta(t, files)
		for _, name := range []string{"drift", "history", "resources"} {
			if p := m.part(t, name); p.Status != "ok" {
				t.Errorf("part %s = %s (%s), want ok: ErrProblems output is valid", name, p.Status, p.Reason)
			}
		}
		var v any
		mustJSON(t, "drift.json", files["drift.json"], &v)
		if _, ok := files["drift.error.txt"]; ok {
			t.Error("drift.error.txt written for ErrProblems")
		}
	})

	t.Run("flux and argo skipped", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			kinds  []kindInfo
			reason map[string]string
		}{
			{"crds not installed", nil, map[string]string{
				"flux": "the HelmRelease CRD (helm.toolkit.fluxcd.io) is not installed in the cluster",
				"argo": "the Application CRD (argoproj.io) is not installed in the cluster",
			}},
			{"objects not found", []kindInfo{helmReleaseInfo, applicationKind}, map[string]string{
				"flux": "helmrelease prod/api not found",
				"argo": "application prod/api not found",
			}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				c := snapCluster(t)
				c.extraKinds = append(c.extraKinds, tt.kinds...)
				dir := filepath.Join(t.TempDir(), "snap")
				out, _ := snapshotOK(t, c.clients("prod"), "api", "--output-dir", dir)
				files := readTree(t, dir)
				m := parseMeta(t, files)
				for part, reason := range tt.reason {
					p := m.part(t, part)
					if p.Status != "skipped" || !strings.Contains(p.Reason, reason) {
						t.Errorf("part %s = %s (%q), want skipped with reason %q", part, p.Status, p.Reason, reason)
					}
					for _, f := range []string{part + ".json", part + ".error.txt"} {
						if _, ok := files[f]; ok {
							t.Errorf("%s written for a skipped part", f)
						}
					}
					if !slices.ContainsFunc(strings.Split(out, "\n"), func(l string) bool {
						f := strings.Fields(l)
						return len(f) >= 2 && f[0] == part && f[1] == "skipped" && strings.Contains(l, reason)
					}) {
						t.Errorf("stdout lacks a %q skipped row with its reason:\n%s", part, out)
					}
				}
			})
		}
	})

	t.Run("failing log read is isolated", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		c.logErrors = map[string]string{"api-aaa/sidecar": "container sidecar is gone"}
		dir := filepath.Join(t.TempDir(), "snap")
		out, _ := snapshotOK(t, c.clients("prod"), "api", "--output-dir", dir)
		files := readTree(t, dir)
		errFile, ok := files["logs/prod/api-aaa/sidecar.log.error.txt"]
		if !ok || !strings.Contains(string(errFile), "container sidecar is gone") {
			t.Errorf("want logs/prod/api-aaa/sidecar.log.error.txt with the error, got %q (files %v)", errFile, sortedKeys(files))
		}
		if _, ok := files["logs/prod/api-aaa/sidecar.log"]; ok {
			t.Error("sidecar.log written for a failed read")
		}
		for _, f := range []string{"logs/prod/api-aaa/main.log", "logs/prod/api-aaa/main.previous.log", "logs/prod/api-migrate-xyz/migrate.log"} {
			if _, ok := files[f]; !ok {
				t.Errorf("%s missing: other logs must still be written", f)
			}
		}
		m := parseMeta(t, files)
		for _, p := range m.Parts {
			want := "ok"
			switch p.Name {
			case "flux", "argo":
				want = "skipped"
			case "logs":
				want = "error"
			}
			if p.Status != want {
				t.Errorf("part %s = %s (%s), want %s", p.Name, p.Status, p.Reason, want)
			}
		}
		if !slices.ContainsFunc(strings.Split(out, "\n"), func(l string) bool {
			f := strings.Fields(l)
			return len(f) >= 2 && f[0] == "logs" && f[1] == "error"
		}) {
			t.Errorf("stdout lacks a logs error row:\n%s", out)
		}
	})

	t.Run("failing pod list is isolated", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		cl := c.clients("prod")
		cl.Cluster.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "pods", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, errors.New("pods are down")
		})
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, cl, "api", "--output-dir", dir)
		files := readTree(t, dir)
		m := parseMeta(t, files)
		if p := m.part(t, "pods"); p.Status != "error" || !strings.Contains(p.Reason, "pods are down") {
			t.Errorf("part pods = %s (%q), want error with the API error", p.Status, p.Reason)
		}
		if !strings.Contains(string(files["pods.error.txt"]), "pods are down") {
			t.Errorf("pods.error.txt = %q, want the API error", files["pods.error.txt"])
		}
		for _, name := range []string{"records", "history", "values", "manifests", "events"} {
			if p := m.part(t, name); p.Status != "ok" {
				t.Errorf("part %s = %s (%s), want ok", name, p.Status, p.Reason)
			}
		}
		if !slices.Equal(partNames(m), snapParts) {
			t.Errorf("parts = %v, want %v", partNames(m), snapParts)
		}
	})

	t.Run("logs skipped without a log reader", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		cl := c.clients("prod")
		cl.Logs = nil
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, cl, "api", "--output-dir", dir)
		files := readTree(t, dir)
		if p := parseMeta(t, files).part(t, "logs"); p.Status != "skipped" {
			t.Errorf("part logs = %s, want skipped", p.Status)
		}
		for f := range files {
			if strings.HasPrefix(f, "logs") {
				t.Errorf("%s written without a log reader", f)
			}
		}
	})

	t.Run("meta", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		c.kube.PrependReactor("create", "selfsubjectreviews", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
			return true, &authenticationv1.SelfSubjectReview{Status: authenticationv1.SelfSubjectReviewStatus{
				UserInfo: authenticationv1.UserInfo{Username: "alice", Groups: []string{"devs", "system:authenticated"}},
			}}, nil
		})
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, c.clients("prod"), "api", "-n", "prod", "--context", "test-ctx", "--output-dir", dir)
		m := parseMeta(t, readTree(t, dir))
		want := snapMeta{
			HelmDebugVersion: Version, Time: "2026-10-18T12:00:00Z", Release: "api", Namespace: "prod", Revision: 2,
			Storage: "secret", Context: "test-ctx", Server: "v1.31.0", User: "alice", Groups: []string{"devs", "system:authenticated"},
		}
		got := m
		got.Parts = nil
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("meta:\n got  %+v\n want %+v", got, want)
		}
		if !slices.Equal(partNames(m), snapParts) {
			t.Errorf("parts = %v, want %v", partNames(m), snapParts)
		}
	})

	t.Run("meta context from kubeconfig", func(t *testing.T) {
		t.Parallel()
		kubeconfig := filepath.Join(t.TempDir(), "config")
		const cfg = `apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:6443"}}]
users: [{name: u, user: {}}]
contexts: [{name: kind-x, context: {cluster: c, user: u}}]
current-context: kind-x
`
		if err := os.WriteFile(kubeconfig, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, snapCluster(t).clients("prod"), "api", "--kubeconfig", kubeconfig, "--output-dir", dir)
		if m := parseMeta(t, readTree(t, dir)); m.Context != "kind-x" {
			t.Errorf("context = %q, want the kubeconfig current-context kind-x", m.Context)
		}
	})

	t.Run("meta without user when SelfSubjectReview fails", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name  string
			setup func(c *cluster)
		}{
			{"forbidden", func(c *cluster) {
				c.kube.PrependReactor("create", "selfsubjectreviews", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "authentication.k8s.io", Resource: "selfsubjectreviews"}, "", errors.New("denied"))
				})
			}},
			{"not served", func(c *cluster) {
				c.kube.PrependReactor("create", "selfsubjectreviews", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "authentication.k8s.io", Resource: "selfsubjectreviews"}, "")
				})
			}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				c := snapCluster(t)
				tt.setup(c)
				dir := filepath.Join(t.TempDir(), "snap")
				snapshotOK(t, c.clients("prod"), "api", "--output-dir", dir)
				var raw map[string]any
				mustJSON(t, "meta.json", readTree(t, dir)["meta.json"], &raw)
				for _, k := range []string{"user", "groups"} {
					if _, ok := raw[k]; ok {
						t.Errorf("meta.json has %q although SelfSubjectReview failed: %v", k, raw[k])
					}
				}
				if raw["release"] != "api" || raw["parts"] == nil {
					t.Errorf("meta.json incomplete: %v", raw)
				}
			})
		}
	})

	t.Run("show-secrets is recorded", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, snapCluster(t).clients("prod"), "api", "--show-secrets", "--output-dir", dir)
		if m := parseMeta(t, readTree(t, dir)); !m.ShowSecrets {
			t.Error("showSecrets = false, want true")
		}
	})

	t.Run("table and secrets warning", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "snap")
		out, errOut := snapshotOK(t, snapCluster(t).clients("prod"), "api", "--output-dir", dir)
		if !strings.Contains(errOut, "Warning: the snapshot contains release records and values, which may contain secrets; it is written with mode 0600") {
			t.Errorf("stderr lacks the secrets warning: %q", errOut)
		}
		if strings.Contains(out, "may contain secrets") {
			t.Errorf("warning leaked to stdout:\n%s", out)
		}
		lines := strings.Split(out, "\n")
		if f := strings.Fields(lines[0]); !slices.Equal(f, []string{"PART", "STATUS", "DETAIL"}) {
			t.Errorf("header = %q, want PART STATUS DETAIL", lines[0])
		}
		var rows []string
		for _, l := range lines[1:] {
			f := strings.Fields(l)
			if len(f) >= 2 && slices.Contains(snapParts, f[0]) {
				rows = append(rows, f[0]+" "+f[1])
			}
		}
		var want []string
		for _, p := range snapParts {
			st := "ok"
			if p == "flux" || p == "argo" {
				st = "skipped"
			}
			want = append(want, p+" "+st)
		}
		if !slices.Equal(rows, want) {
			t.Errorf("rows = %v, want %v", rows, want)
		}
		if !strings.Contains(out, "Snapshot written to "+dir) {
			t.Errorf("stdout lacks %q:\n%s", "Snapshot written to "+dir, out)
		}
	})

	t.Run("json output prints meta", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "snap")
		out, errOut := snapshotOK(t, snapCluster(t).clients("prod"), "api", "-o", "json", "--output-dir", dir)
		var printed, written map[string]any
		mustJSON(t, "stdout", []byte(out), &printed)
		mustJSON(t, "meta.json", readTree(t, dir)["meta.json"], &written)
		if fmt.Sprint(printed) != fmt.Sprint(written) {
			t.Errorf("stdout:\n%v\nmeta.json:\n%v", printed, written)
		}
		if !strings.Contains(errOut, "may contain secrets") {
			t.Errorf("stderr lacks the secrets warning with -o json: %q", errOut)
		}
	})

	t.Run("read-only", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		cl := c.clients("prod")
		c.kube.ClearActions()
		dyn := cl.Cluster.Dynamic.(*dynamicfake.FakeDynamicClient)
		meta := cl.Store.Metadata.(*metadatafake.FakeMetadataClient)
		disc := cl.Cluster.Discovery.(*discoveryfake.FakeDiscovery)
		snapshotOK(t, cl, "api", "--output-dir", filepath.Join(t.TempDir(), "snap"))
		var all []clienttesting.Action
		all = append(all, c.kube.Actions()...)
		all = append(all, dyn.Actions()...)
		all = append(all, meta.Actions()...)
		all = append(all, disc.Actions()...)
		reviews := 0
		for _, a := range all {
			switch v := a.GetVerb(); {
			case v == "get" || v == "list" || v == "watch":
			case v == "create" && a.GetResource().Resource == "selfsubjectreviews":
				reviews++
			default:
				t.Errorf("mutating call %s %s/%s", v, a.GetResource().Resource, a.GetSubresource())
			}
		}
		if reviews > 1 {
			t.Errorf("SelfSubjectReview created %d times, want at most once", reviews)
		}
		if len(all) == 0 {
			t.Error("no API calls recorded")
		}
	})
}

// TestSnapshotDefaultDir is not parallel: t.Chdir cannot be used in parallel tests.
func TestSnapshotDefaultDir(t *testing.T) {
	t.Run("default directory name", func(t *testing.T) {
		wd := t.TempDir()
		t.Chdir(wd)
		out, _ := snapshotOK(t, snapCluster(t).clients("prod"), "api")
		name := "api-snapshot-" + snapTime
		if _, err := os.Stat(filepath.Join(wd, name, "meta.json")); err != nil {
			t.Fatalf("want %s/meta.json in the working directory: %v", name, err)
		}
		if !strings.Contains(out, "Snapshot written to "+name) {
			t.Errorf("stdout lacks %q:\n%s", "Snapshot written to "+name, out)
		}
	})

	t.Run("relative archive writes only the archive", func(t *testing.T) {
		wd := t.TempDir()
		tmp := t.TempDir()
		t.Chdir(wd)
		for _, env := range []string{"TMPDIR", "TMP", "TEMP"} {
			t.Setenv(env, tmp)
		}
		snapshotOK(t, snapCluster(t).clients("prod"), "api", "--archive", "snap.tgz")
		if left, _ := os.ReadDir(tmp); len(left) != 0 {
			t.Errorf("temporary files left behind: %v", left)
		}
		entries, err := os.ReadDir(wd)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "snap.tgz" {
			t.Errorf("working directory holds %v, want only snap.tgz", entries)
		}
	})

	t.Run("unknown release leaves the working directory empty", func(t *testing.T) {
		wd := t.TempDir()
		t.Chdir(wd)
		_, _, err := runSnap(t, snapCluster(t).clients("prod"), "snapshot", "nope")
		knownCommand(t, err)
		if !errors.Is(err, helm.ErrReleaseNotFound) {
			t.Fatalf("want ErrReleaseNotFound, got %v", err)
		}
		if entries, _ := os.ReadDir(wd); len(entries) != 0 {
			t.Errorf("wrote %v", entries)
		}
	})
}

var cronJobKind = kindInfo{schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "CronJob"}, "cronjobs", true}

// snapCronManifest adds a CronJob to snapManifest; its pods belong to Jobs the CronJob creates, which are not
// in the manifest.
const snapCronManifest = snapManifest + `---
# Source: api/templates/cronjob.yaml
apiVersion: batch/v1
kind: CronJob
metadata:
  name: api-cron
spec:
  schedule: "*/5 * * * *"
  jobTemplate: {spec: {template: {spec: {containers: [{name: cron, image: api}]}}}}
`

// logTruncatedMarker ends a log that hit the 1 MiB read limit.
const logTruncatedMarker = "[helm-debug: log truncated at 1 MiB; the end of the log is missing]"

func TestSnapshotReviewFindings(t *testing.T) {
	t.Parallel()

	t.Run("existing empty directory gets mode 0700", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("POSIX permissions")
		}
		c := snapCluster(t)
		dir := filepath.Join(t.TempDir(), "snap")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil { // the umask may have narrowed Mkdir
			t.Fatal(err)
		}
		snapshotOK(t, c.clients("prod"), "api", "--output-dir", dir)
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("directory mode %o, want 700: the snapshot holds secrets", fi.Mode().Perm())
		}
	})

	t.Run("pods of cronjob jobs", func(t *testing.T) {
		t.Parallel()
		c := snapClusterWith(t, snapCronManifest)
		c.extraKinds = append(c.extraKinds, cronJobKind)
		c.yaml(`apiVersion: batch/v1
kind: CronJob
metadata:
  name: api-cron
  namespace: prod
  annotations: {meta.helm.sh/release-name: api, meta.helm.sh/release-namespace: prod}
  labels: {app.kubernetes.io/managed-by: Helm}
spec:
  schedule: "*/5 * * * *"
  jobTemplate: {spec: {template: {spec: {containers: [{name: cron, image: api}]}}}}
`)
		c.yaml(`apiVersion: batch/v1
kind: Job
metadata:
  name: api-cron-29000000
  namespace: prod
  ownerReferences: [{apiVersion: batch/v1, kind: CronJob, name: api-cron, uid: cron-uid, controller: true}]
spec:
  selector: {matchLabels: {job-name: api-cron-29000000}}
status: {active: 1}
`)
		c.yaml(`apiVersion: v1
kind: Pod
metadata: {name: api-cron-29000000-abcde, namespace: prod, labels: {job-name: api-cron-29000000}}
spec:
  containers: [{name: cron, image: api}]
status:
  phase: Running
  containerStatuses:
  - {name: cron, ready: true, restartCount: 0, state: {running: {startedAt: "2026-10-18T11:59:00Z"}}}
`)
		// A Job of another CronJob, and its pod, are not part of the release.
		c.yaml(`apiVersion: batch/v1
kind: Job
metadata:
  name: other-cron-29000000
  namespace: prod
  ownerReferences: [{apiVersion: batch/v1, kind: CronJob, name: other-cron, uid: other-uid, controller: true}]
spec:
  selector: {matchLabels: {job-name: other-cron-29000000}}
status: {active: 1}
`)
		c.yaml(`apiVersion: v1
kind: Pod
metadata: {name: other-cron-29000000-fghij, namespace: prod, labels: {job-name: other-cron-29000000}}
spec:
  containers: [{name: cron, image: other}]
status:
  phase: Running
  containerStatuses:
  - {name: cron, ready: true, restartCount: 0, state: {running: {startedAt: "2026-10-18T11:59:00Z"}}}
`)
		c.setLog("api-cron-29000000-abcde/cron", "cron run\n")
		c.setLog("other-cron-29000000-fghij/cron", "other cron run\n")

		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, c.clients("prod"), "api", "--output-dir", dir)
		files := readTree(t, dir)
		for _, f := range []string{
			"pods/prod/api-cron-29000000-abcde.json",
			"pods/prod/api-cron-29000000-abcde.events.json",
			"logs/prod/api-cron-29000000-abcde/cron.log",
		} {
			if _, ok := files[f]; !ok {
				t.Errorf("%s missing: pods of the CronJob's Jobs belong to the release (files %v)", f, sortedKeys(files))
			}
		}
		if got := string(files["logs/prod/api-cron-29000000-abcde/cron.log"]); got != "cron run\n" {
			t.Errorf("cron.log = %q, want %q", got, "cron run\n")
		}
		for f := range files {
			if strings.Contains(f, "other-cron") {
				t.Errorf("%s written: a Job of another CronJob is not part of the release", f)
			}
		}
		if p := parseMeta(t, files).part(t, "pods"); p.Status != "ok" {
			t.Errorf("part pods = %s (%s), want ok", p.Status, p.Reason)
		}
	})

	t.Run("truncated log is marked", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		line := strings.Repeat("y", 63) + "\n"
		full := strings.Repeat(line, (1<<20)/len(line))
		if len(full) != 1<<20 {
			t.Fatalf("precondition: log is %d bytes, want %d", len(full), 1<<20)
		}
		c.setLog("api-aaa/sidecar", full)
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, c.clients("prod"), "api", "--output-dir", dir)
		files := readTree(t, dir)

		got := string(files["logs/prod/api-aaa/sidecar.log"])
		if !strings.HasPrefix(got, full) {
			t.Fatalf("sidecar.log does not start with the whole log read (%d bytes written)", len(got))
		}
		if rest := strings.Trim(got[len(full):], "\n"); rest != logTruncatedMarker {
			t.Errorf("after the log content got %q, want the marker %q on its own line", rest, logTruncatedMarker)
		}
		for _, f := range []string{"logs/prod/api-aaa/main.log", "logs/prod/api-aaa/init.log", "logs/prod/api-migrate-xyz/migrate.log"} {
			if strings.Contains(string(files[f]), "log truncated") {
				t.Errorf("%s is shorter than 1 MiB but has the truncation marker", f)
			}
		}
		if got := string(files["logs/prod/api-aaa/init.log"]); got != "init done\n" {
			t.Errorf("init.log = %q, want it unchanged", got)
		}
	})

	t.Run("flux error mentioning not found is not skipped", func(t *testing.T) {
		t.Parallel()
		c := snapCluster(t)
		c.extraKinds = append(c.extraKinds, helmReleaseInfo)
		cl := c.clients("prod")
		const msg = "upstream proxy: backend not found"
		cl.Cluster.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "helmreleases", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewInternalError(errors.New(msg))
		})
		dir := filepath.Join(t.TempDir(), "snap")
		snapshotOK(t, cl, "api", "--output-dir", dir)
		files := readTree(t, dir)
		if p := parseMeta(t, files).part(t, "flux"); p.Status != "error" || !strings.Contains(p.Reason, msg) {
			t.Errorf("part flux = %s (%q), want error with %q: only a missing CRD or HelmRelease is a skip", p.Status, p.Reason, msg)
		}
		if !strings.Contains(string(files["flux.error.txt"]), msg) {
			t.Errorf("flux.error.txt = %q, want the API error", files["flux.error.txt"])
		}
	})
}
