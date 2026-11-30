package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/release/common"
	rspb "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/aakuz/helm-debug/internal/helm"
)

// Tests for `can-i` (issue #58). They run the CLI against the fake cluster and decode -o json into local structs,
// so they do not depend on production types. Names carry a ciFix prefix.

const ciFixLookupNote = "lookup calls in templates read objects that are not in the manifest; they are not checked"

var (
	ciFixObjectVerbs  = []string{"get", "create", "patch", "delete"}
	ciFixRecordsVerbs = []string{"get", "list", "create", "update", "delete"}
)

type ciFixRow struct {
	Group          string   `json:"group"`
	Resource       string   `json:"resource"`
	Namespace      string   `json:"namespace"`
	ClusterScoped  bool     `json:"clusterScoped"`
	Kinds          []string `json:"kinds"`
	ReleaseRecords bool     `json:"releaseRecords"`
	Allowed        []string `json:"allowed"`
	Denied         []string `json:"denied"`
	Reasons        []string `json:"reasons"`
}

// id identifies a row as group/resource/namespace plus scope, records flag and kinds.
func (r ciFixRow) id() string {
	scope := "namespaced"
	if r.ClusterScoped {
		scope = "cluster"
	}
	rec := ""
	if r.ReleaseRecords {
		rec = " records"
	}
	return fmt.Sprintf("%s/%s/%s %s%s %v", r.Group, r.Resource, r.Namespace, scope, rec, r.Kinds)
}

type ciFixResult struct {
	Release   string     `json:"release"`
	Namespace string     `json:"namespace"`
	Revision  int        `json:"revision"`
	User      string     `json:"user"`
	Groups    []string   `json:"groups"`
	Rows      []ciFixRow `json:"rows"`
	Notes     []string   `json:"notes"`

	raw map[string]any
}

func (r ciFixResult) ids() []string {
	l := []string{}
	for _, row := range r.Rows {
		l = append(l, row.id())
	}
	return l
}

// row returns the row for group/resource/namespace with the given records flag.
func (r ciFixResult) row(t *testing.T, group, resource, ns string, records bool) ciFixRow {
	t.Helper()
	for _, row := range r.Rows {
		if row.Group == group && row.Resource == resource && row.Namespace == ns && row.ReleaseRecords == records {
			return row
		}
	}
	t.Fatalf("no row %s/%s/%s (records %v) in %v", group, resource, ns, records, r.ids())
	return ciFixRow{}
}

// rawRows are the rows as decoded into maps, to tell empty lists from missing ones.
func (r ciFixResult) rawRows(t *testing.T) []map[string]any {
	t.Helper()
	l, ok := r.raw["rows"].([]any)
	if !ok {
		t.Fatalf("rows is %T, want a list", r.raw["rows"])
	}
	var rows []map[string]any
	for _, v := range l {
		rows = append(rows, v.(map[string]any))
	}
	return rows
}

// ciFixVerdict is the answer the fake API server gives to a denied review.
type ciFixVerdict struct {
	Reason          string
	EvaluationError string
}

// ciFixReviews is a fake authorizer: it answers SelfSubjectAccessReviews from deny, keyed by
// "group/resource/namespace/verb", and records every review it saw.
type ciFixReviews struct {
	t    *testing.T
	deny map[string]ciFixVerdict
	// allowReason is set as status.reason on allowed reviews, as the RBAC authorizer does.
	allowReason string
	// err, when set, is returned for every review.
	err error

	mu   sync.Mutex
	seen []string
	dyn  *dynamicfake.FakeDynamicClient
}

func ciFixKey(group, resource, ns, verb string) string {
	return group + "/" + resource + "/" + ns + "/" + verb
}

// ciFixAuthorizer installs the fake authorizer on c.
func ciFixAuthorizer(c *cluster, deny map[string]ciFixVerdict) *ciFixReviews {
	r := &ciFixReviews{t: c.t, deny: deny}
	c.dynamicReactors = append(c.dynamicReactors, func(dyn *dynamicfake.FakeDynamicClient) {
		r.mu.Lock()
		r.dyn = dyn
		r.mu.Unlock()
		dyn.PrependReactor("create", "selfsubjectaccessreviews", r.react)
	})
	return r
}

func (r *ciFixReviews) react(action clienttesting.Action) (bool, runtime.Object, error) {
	if r.err != nil {
		return true, nil, r.err
	}
	create, ok := action.(clienttesting.CreateAction)
	if !ok {
		r.t.Errorf("review action is %T", action)
		return true, nil, errors.New("unexpected action")
	}
	if gvr := action.GetResource(); gvr != (schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "selfsubjectaccessreviews"}) {
		r.t.Errorf("review created as %v, want authorization.k8s.io/v1 selfsubjectaccessreviews", gvr)
	}
	u, ok := create.GetObject().(*unstructured.Unstructured)
	if !ok {
		r.t.Errorf("review object is %T, want *unstructured.Unstructured", create.GetObject())
		return true, nil, errors.New("unexpected object")
	}
	u = u.DeepCopy()
	attrs, found, err := unstructured.NestedStringMap(u.Object, "spec", "resourceAttributes")
	if err != nil || !found {
		r.t.Errorf("review without spec.resourceAttributes of strings: %v (%v)", u.Object, err)
		return true, nil, errors.New("bad review")
	}
	if attrs["name"] != "" {
		r.t.Errorf("review names object %q; reviews must not carry a name", attrs["name"])
	}
	key := ciFixKey(attrs["group"], attrs["resource"], attrs["namespace"], attrs["verb"])
	r.mu.Lock()
	r.seen = append(r.seen, key)
	r.mu.Unlock()
	status := map[string]any{"allowed": true}
	if r.allowReason != "" {
		status["reason"] = r.allowReason
	}
	if v, denied := r.deny[key]; denied {
		status = map[string]any{"allowed": false}
		if v.Reason != "" {
			status["reason"] = v.Reason
		}
		if v.EvaluationError != "" {
			status["evaluationError"] = v.EvaluationError
		}
	}
	u.Object["status"] = status
	return true, u, nil
}

// reviews returns the keys of all reviews seen, sorted.
func (r *ciFixReviews) reviews() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := slices.Clone(r.seen)
	slices.Sort(l)
	return l
}

// wantReviews checks that exactly the given keys were reviewed, each once.
func (r *ciFixReviews) wantReviews(t *testing.T, want []string) {
	t.Helper()
	want = slices.Clone(want)
	slices.Sort(want)
	if got := r.reviews(); !slices.Equal(got, want) {
		t.Errorf("reviews =\n  %v\nwant (each once)\n  %v", got, want)
	}
}

// wantReadOnly checks that nothing but SelfSubjectAccessReview creates reached the cluster.
func (r *ciFixReviews) wantReadOnly(t *testing.T, c *cluster) {
	t.Helper()
	r.mu.Lock()
	dyn := r.dyn
	r.mu.Unlock()
	if dyn == nil {
		t.Fatal("the fake dynamic client was never built")
	}
	for _, a := range dyn.Actions() {
		switch a.GetVerb() {
		case "get", "list", "watch":
		case "create":
			if a.GetResource().Resource != "selfsubjectaccessreviews" {
				t.Errorf("dynamic client created %v", a.GetResource())
			}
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

// ciFixRun runs `can-i ARGS` with release namespace prod, colors off and storage driver drv.
// Setup writes on the kube fake are forgotten first, so wantReadOnly sees only the command's calls.
func ciFixRun(t *testing.T, c *cluster, drv string, args ...string) (string, error) {
	t.Helper()
	return ciFixRunIn(t, c, "prod", drv, args...)
}

// ciFixRunIn is ciFixRun with the clients' namespace (-n, where the records are read) set to ns.
func ciFixRunIn(t *testing.T, c *cluster, ns, drv string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	off := false
	o := NewOptions()
	o.Out, o.ErrOut, o.Now, o.Color = &out, &bytes.Buffer{}, func() time.Time { return now }, &off
	o.NewClients = func(*Options) (*Clients, error) {
		cl := c.clients(ns)
		cl.Store.Driver = drv
		c.kube.ClearActions()
		return cl, nil
	}
	cmd := NewRootCommand(o)
	cmd.SetArgs(append([]string{"can-i"}, args...))
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

// ciFixJSON runs `can-i api -o json ARGS` with the secret driver and decodes the result; errors other than
// ErrProblems fail the test.
func ciFixJSON(t *testing.T, c *cluster, args ...string) (ciFixResult, error) {
	t.Helper()
	return ciFixJSONDriver(t, c, helm.StorageSecret, args...)
}

func ciFixJSONDriver(t *testing.T, c *cluster, drv string, args ...string) (ciFixResult, error) {
	t.Helper()
	out, err := ciFixRun(t, c, drv, append([]string{"api", "-o", "json"}, args...)...)
	if err != nil && !errors.Is(err, ErrProblems) {
		t.Fatalf("can-i: %v", err)
	}
	var res ciFixResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decoding %q: %v", out, err)
	}
	if err := json.Unmarshal([]byte(out), &res.raw); err != nil {
		t.Fatal(err)
	}
	return res, err
}

// ciFixText runs `can-i api ARGS` as a table with the secret driver.
func ciFixText(t *testing.T, c *cluster, args ...string) (string, error) {
	t.Helper()
	return ciFixRun(t, c, helm.StorageSecret, append([]string{"api"}, args...)...)
}

// ciFixLine returns the whitespace-separated fields of the first table line starting with resource whose
// KINDS column is kinds.
func ciFixLine(t *testing.T, out, resource, kinds string) []string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 5 && f[0] == resource && f[3] == kinds {
			return f
		}
	}
	t.Fatalf("no table line for %s %s in\n%s", resource, kinds, out)
	return nil
}

func ciFixHasLine(out, want string) bool {
	return slices.Contains(strings.Split(out, "\n"), want)
}

// ciFixAllKeys lists the review keys of one row's verbs.
func ciFixAllKeys(group, resource, ns string, verbs []string) []string {
	var l []string
	for _, v := range verbs {
		l = append(l, ciFixKey(group, resource, ns, v))
	}
	return l
}

// ciFixDenyAll denies every listed verb of group/resource/ns without a reason.
func ciFixDenyAll(group, resource, ns string, verbs ...string) map[string]ciFixVerdict {
	m := map[string]ciFixVerdict{}
	for _, v := range verbs {
		m[ciFixKey(group, resource, ns, v)] = ciFixVerdict{}
	}
	return m
}

const ciFixManifest = `---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
---
apiVersion: v1
kind: Service
metadata:
  name: api
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: api-reader
`

var ciFixHook = &rspb.Hook{
	Name: "api-migrate", Kind: "Job", Path: "api/templates/migrate.yaml",
	Events:   []rspb.HookEvent{rspb.HookPreUpgrade},
	Manifest: "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: api-migrate\n",
}

// ciFixCluster has revision 1 of prod/api with manifest and hooks; the release record is a Secret in prod.
func ciFixCluster(t *testing.T, manifest string, hooks ...*rspb.Hook) *cluster {
	t.Helper()
	c := newCluster(t)
	c.release("api", "prod", 1, common.StatusDeployed, manifest, hooks...)
	return c
}

func TestCanIAllAllowedJSON(t *testing.T) {
	t.Parallel()
	c := ciFixCluster(t, ciFixManifest)
	rv := ciFixAuthorizer(c, nil)
	res, err := ciFixJSON(t, c)
	wantProblems(t, err, false)
	if res.Release != "api" || res.Namespace != "prod" || res.Revision != 1 {
		t.Errorf("release/namespace/revision = %q/%q/%d, want api/prod/1", res.Release, res.Namespace, res.Revision)
	}
	wantIDs := []string{
		"rbac.authorization.k8s.io/clusterroles/ cluster [ClusterRole]",
		"/services/prod namespaced [Service]",
		"apps/deployments/prod namespaced [Deployment]",
		"/secrets/prod namespaced records []",
	}
	if got := res.ids(); !slices.Equal(got, wantIDs) {
		t.Errorf("rows =\n  %q\nwant\n  %q", got, wantIDs)
	}
	for _, row := range res.Rows {
		verbs := ciFixObjectVerbs
		if row.ReleaseRecords {
			verbs = ciFixRecordsVerbs
		}
		if !slices.Equal(row.Allowed, verbs) || len(row.Denied) != 0 || len(row.Reasons) != 0 {
			t.Errorf("row %s: allowed %v denied %v reasons %v, want allowed %v, nothing denied", row.id(), row.Allowed, row.Denied, row.Reasons, verbs)
		}
	}
	for _, row := range res.rawRows(t) {
		if d, ok := row["denied"].([]any); !ok || len(d) != 0 {
			t.Errorf("row %v: denied = %#v, want []", row["resource"], row["denied"])
		}
		if k, ok := row["kinds"].([]any); !ok || (row["releaseRecords"] == true && len(k) != 0) {
			t.Errorf("row %v: kinds = %#v, want a list ([] for records)", row["resource"], row["kinds"])
		}
	}
	if !slices.Equal(res.Notes, []string{ciFixLookupNote}) {
		t.Errorf("notes = %q, want only the lookup note", res.Notes)
	}
	if _, ok := res.raw["user"]; ok {
		t.Errorf("user present without --as: %v", res.raw["user"])
	}
	if _, ok := res.raw["groups"]; ok {
		t.Errorf("groups present without --as-group: %v", res.raw["groups"])
	}
	rv.wantReadOnly(t, c)
}

func TestCanIAllAllowedText(t *testing.T) {
	t.Parallel()
	c := ciFixCluster(t, ciFixManifest)
	ciFixAuthorizer(c, nil)
	out, err := ciFixText(t, c)
	wantProblems(t, err, false)
	lines := strings.Split(out, "\n")
	if lines[0] != "Release: api (namespace prod, revision 1)" {
		t.Errorf("first line = %q, want the release header", lines[0])
	}
	if strings.Contains(out, "As:") {
		t.Errorf("As: line without --as:\n%s", out)
	}
	header := ""
	for _, l := range lines {
		if strings.HasPrefix(l, "RESOURCE") {
			header = l
		}
	}
	if got := strings.Fields(header); !slices.Equal(got, []string{"RESOURCE", "NAMESPACE", "SCOPE", "KINDS", "DENIED"}) {
		t.Errorf("table header = %q in\n%s", header, out)
	}
	for _, want := range [][]string{
		{"clusterroles.rbac.authorization.k8s.io", "-", "cluster", "ClusterRole", "-"},
		{"services", "prod", "namespaced", "Service", "-"},
		{"deployments.apps", "prod", "namespaced", "Deployment", "-"},
		{"secrets", "prod", "namespaced", "(records)", "-"},
	} {
		if got := ciFixLine(t, out, want[0], want[3]); !slices.Equal(got, want) {
			t.Errorf("line = %q, want %q", got, want)
		}
	}
	// Table rows keep the JSON order: cluster-scoped first, records last.
	order := []string{"clusterroles.rbac.authorization.k8s.io", "services ", "deployments.apps", "secrets "}
	last := -1
	for _, o := range order {
		i := strings.Index(out, o)
		if i < last {
			t.Errorf("%q is out of order in\n%s", o, out)
		}
		last = i
	}
	if !ciFixHasLine(out, "All verbs Helm needs are allowed.") {
		t.Errorf("missing all-allowed line in\n%s", out)
	}
	if !ciFixHasLine(out, "note: "+ciFixLookupNote) {
		t.Errorf("missing lookup note line in\n%s", out)
	}
	if i := strings.Index(out, "note: "); i < 2 || out[i-2:i] != "\n\n" {
		t.Errorf("notes must follow a blank line:\n%s", out)
	}
}

func TestCanIDeniedClusterRole(t *testing.T) {
	t.Parallel()
	deny := ciFixDenyAll("rbac.authorization.k8s.io", "clusterroles", "", "create", "patch", "delete")

	t.Run("json", func(t *testing.T) {
		t.Parallel()
		c := ciFixCluster(t, ciFixManifest)
		ciFixAuthorizer(c, deny)
		res, err := ciFixJSON(t, c)
		wantProblems(t, err, true)
		if len(res.Rows) == 0 {
			t.Fatal("no rows")
		}
		first := res.Rows[0]
		if first.Resource != "clusterroles" || first.Namespace != "" || !first.ClusterScoped {
			t.Fatalf("first row = %s, want the cluster-scoped clusterroles row", first.id())
		}
		if !slices.Equal(first.Allowed, []string{"get"}) || !slices.Equal(first.Denied, []string{"create", "patch", "delete"}) {
			t.Errorf("clusterroles allowed %v denied %v, want [get] / [create patch delete]", first.Allowed, first.Denied)
		}
		dep := res.row(t, "apps", "deployments", "prod", false)
		if len(dep.Denied) != 0 {
			t.Errorf("deployments denied %v, want none", dep.Denied)
		}
	})

	t.Run("text", func(t *testing.T) {
		t.Parallel()
		c := ciFixCluster(t, ciFixManifest)
		ciFixAuthorizer(c, deny)
		out, err := ciFixText(t, c)
		wantProblems(t, err, true)
		want := []string{"clusterroles.rbac.authorization.k8s.io", "-", "cluster", "ClusterRole", "create,patch,delete"}
		if got := ciFixLine(t, out, want[0], want[3]); !slices.Equal(got, want) {
			t.Errorf("line = %q, want %q", got, want)
		}
		if strings.Contains(out, "All verbs Helm needs are allowed.") {
			t.Errorf("all-allowed line despite denied verbs:\n%s", out)
		}
	})
}

func TestCanIVerbOrder(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                    string
		deny                    map[string]ciFixVerdict
		group, resource, ns     string
		records                 bool
		wantAllowed, wantDenied []string
	}{
		{"object get and delete denied", ciFixDenyAll("apps", "deployments", "prod", "delete", "get"),
			"apps", "deployments", "prod", false, []string{"create", "patch"}, []string{"get", "delete"}},
		{"object all denied", ciFixDenyAll("apps", "deployments", "prod", "patch", "delete", "create", "get"),
			"apps", "deployments", "prod", false, []string{}, []string{"get", "create", "patch", "delete"}},
		{"records list and update denied", ciFixDenyAll("", "secrets", "prod", "update", "list"),
			"", "secrets", "prod", true, []string{"get", "create", "delete"}, []string{"list", "update"}},
		{"records all denied", ciFixDenyAll("", "secrets", "prod", "delete", "update", "create", "list", "get"),
			"", "secrets", "prod", true, []string{}, []string{"get", "list", "create", "update", "delete"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := ciFixCluster(t, ciFixManifest)
			ciFixAuthorizer(c, tt.deny)
			res, err := ciFixJSON(t, c)
			wantProblems(t, err, true)
			row := res.row(t, tt.group, tt.resource, tt.ns, tt.records)
			if !slices.Equal(row.Allowed, tt.wantAllowed) || !slices.Equal(row.Denied, tt.wantDenied) {
				t.Errorf("allowed %v denied %v, want %v / %v", row.Allowed, row.Denied, tt.wantAllowed, tt.wantDenied)
			}
			for _, raw := range res.rawRows(t) {
				if raw["resource"] != tt.resource || raw["releaseRecords"] != tt.records {
					continue
				}
				if a, ok := raw["allowed"].([]any); !ok || len(a) != len(tt.wantAllowed) {
					t.Errorf("raw allowed = %#v, want a list of %d", raw["allowed"], len(tt.wantAllowed))
				}
			}
		})
	}
}

func TestCanIHooks(t *testing.T) {
	t.Parallel()
	c := ciFixCluster(t, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: api\n", ciFixHook)
	rv := ciFixAuthorizer(c, ciFixDenyAll("batch", "jobs", "prod", "create"))
	res, err := ciFixJSON(t, c)
	wantProblems(t, err, true)
	job := res.row(t, "batch", "jobs", "prod", false)
	if !slices.Equal(job.Kinds, []string{"Job"}) || !slices.Equal(job.Denied, []string{"create"}) {
		t.Errorf("jobs row kinds %v denied %v, want [Job] / [create]", job.Kinds, job.Denied)
	}
	var want []string
	want = append(want, ciFixAllKeys("apps", "deployments", "prod", ciFixObjectVerbs)...)
	want = append(want, ciFixAllKeys("batch", "jobs", "prod", ciFixObjectVerbs)...)
	want = append(want, ciFixAllKeys("", "secrets", "prod", ciFixRecordsVerbs)...)
	rv.wantReviews(t, want)
}

// ciFixDedupManifest has two Deployments (one with the release namespace spelled out), an object of the core
// secrets resource in the release namespace, a ConfigMap in another namespace and a ClusterRole. The secrets
// object is written as a JSON document, which YAML reads the same way.
const ciFixDedupManifest = `---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: worker
  namespace: prod
---
{"apiVersion": "v1", "kind": "Secret", "metadata": {"name": "api-tls"}}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: api-config
  namespace: shared
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: api-reader
`

func TestCanIDeduplicates(t *testing.T) {
	t.Parallel()
	c := ciFixCluster(t, ciFixDedupManifest)
	rv := ciFixAuthorizer(c, ciFixDenyAll("", "secrets", "prod", "create"))
	res, err := ciFixJSON(t, c)
	wantProblems(t, err, true)
	wantIDs := []string{
		"rbac.authorization.k8s.io/clusterroles/ cluster [ClusterRole]",
		"/configmaps/shared namespaced [ConfigMap]",
		"/secrets/prod namespaced [Secret]",
		"apps/deployments/prod namespaced [Deployment]",
		"/secrets/prod namespaced records []",
	}
	if got := res.ids(); !slices.Equal(got, wantIDs) {
		t.Errorf("rows =\n  %q\nwant\n  %q", got, wantIDs)
	}
	// One review answers both rows of secrets in prod.
	if obj := res.row(t, "", "secrets", "prod", false); !slices.Equal(obj.Denied, []string{"create"}) || !slices.Equal(obj.Allowed, []string{"get", "patch", "delete"}) {
		t.Errorf("secrets objects allowed %v denied %v", obj.Allowed, obj.Denied)
	}
	if rec := res.row(t, "", "secrets", "prod", true); !slices.Equal(rec.Denied, []string{"create"}) || !slices.Equal(rec.Allowed, []string{"get", "list", "update", "delete"}) {
		t.Errorf("records allowed %v denied %v", rec.Allowed, rec.Denied)
	}
	var want []string
	want = append(want, ciFixAllKeys("rbac.authorization.k8s.io", "clusterroles", "", ciFixObjectVerbs)...)
	want = append(want, ciFixAllKeys("", "configmaps", "shared", ciFixObjectVerbs)...)
	want = append(want, ciFixAllKeys("apps", "deployments", "prod", ciFixObjectVerbs)...)
	want = append(want, ciFixAllKeys("", "secrets", "prod", []string{"get", "list", "create", "update", "patch", "delete"})...)
	rv.wantReviews(t, want)
	rv.wantReadOnly(t, c)
}

func TestCanINotServedKind(t *testing.T) {
	t.Parallel()
	manifest := `---
apiVersion: example.com/v1
kind: Widget
metadata:
  name: w1
---
apiVersion: example.com/v1
kind: Widget
metadata:
  name: w2
---
apiVersion: example.com/v1
kind: Gadget
metadata:
  name: g1
  namespace: other
`
	t.Run("json", func(t *testing.T) {
		t.Parallel()
		c := ciFixCluster(t, manifest)
		rv := ciFixAuthorizer(c, nil)
		res, err := ciFixJSON(t, c)
		wantProblems(t, err, false)
		wantIDs := []string{
			"example.com/gadgets/other namespaced [Gadget]",
			"example.com/widgets/prod namespaced [Widget]",
			"/secrets/prod namespaced records []",
		}
		if got := res.ids(); !slices.Equal(got, wantIDs) {
			t.Errorf("rows =\n  %q\nwant\n  %q", got, wantIDs)
		}
		wantNotes := []string{
			ciFixLookupNote,
			"Gadget (example.com) is not served by the cluster; resource name guessed",
			"Widget (example.com) is not served by the cluster; resource name guessed",
		}
		if !slices.Equal(res.Notes, wantNotes) {
			t.Errorf("notes =\n  %q\nwant\n  %q", res.Notes, wantNotes)
		}
		var want []string
		want = append(want, ciFixAllKeys("example.com", "gadgets", "other", ciFixObjectVerbs)...)
		want = append(want, ciFixAllKeys("example.com", "widgets", "prod", ciFixObjectVerbs)...)
		want = append(want, ciFixAllKeys("", "secrets", "prod", ciFixRecordsVerbs)...)
		rv.wantReviews(t, want)
	})

	t.Run("text", func(t *testing.T) {
		t.Parallel()
		c := ciFixCluster(t, manifest)
		ciFixAuthorizer(c, nil)
		out, err := ciFixText(t, c)
		wantProblems(t, err, false)
		if got := ciFixLine(t, out, "widgets.example.com", "Widget"); !slices.Equal(got, []string{"widgets.example.com", "prod", "namespaced", "Widget", "-"}) {
			t.Errorf("line = %q", got)
		}
		lookup := strings.Index(out, "note: "+ciFixLookupNote+"\n")
		gadget := strings.Index(out, "note: Gadget (example.com) is not served by the cluster; resource name guessed\n")
		widget := strings.Index(out, "note: Widget (example.com) is not served by the cluster; resource name guessed\n")
		if lookup < 0 || gadget < 0 || widget < 0 || lookup >= gadget || gadget >= widget {
			t.Errorf("want lookup, Gadget, Widget note lines in that order:\n%s", out)
		}
		if strings.Count(out, "note: Widget") != 1 {
			t.Errorf("Widget note repeated:\n%s", out)
		}
	})
}

var ciFixCRDKind = kindInfo{schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}, "customresourcedefinitions", false}

func ciFixCRD(name, group, kind, plural, scope string) string {
	return fmt.Sprintf(`---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: %s
spec:
  group: %s
  scope: %s
  names:
    kind: %s
    plural: %s
  versions:
  - name: v1
    served: true
    storage: true
`, name, group, scope, kind, plural)
}

func TestCanIKindFromReleaseCRD(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		crd       string
		object    string
		wantID    string
		review    string
		wantNotes []string
	}{
		{
			name:      "cluster-scoped",
			crd:       ciFixCRD("gizmoes.example.com", "example.com", "Gizmo", "gizmoes", "Cluster"),
			object:    "---\napiVersion: example.com/v1\nkind: Gizmo\nmetadata:\n  name: g\n",
			wantID:    "example.com/gizmoes/ cluster [Gizmo]",
			review:    ciFixKey("example.com", "gizmoes", "", "create"),
			wantNotes: []string{ciFixLookupNote},
		},
		{
			name:      "namespaced",
			crd:       ciFixCRD("thingies.example.com", "example.com", "Thingy", "thingies", "Namespaced"),
			object:    "---\napiVersion: example.com/v1\nkind: Thingy\nmetadata:\n  name: t\n",
			wantID:    "example.com/thingies/prod namespaced [Thingy]",
			review:    ciFixKey("example.com", "thingies", "prod", "create"),
			wantNotes: []string{ciFixLookupNote},
		},
		{
			// The CRD of another group does not define the kind, so the resource is guessed.
			name:      "other group",
			crd:       ciFixCRD("gizmoes.other.io", "other.io", "Gizmo", "gizmoes", "Cluster"),
			object:    "---\napiVersion: example.com/v1\nkind: Gizmo\nmetadata:\n  name: g\n",
			wantID:    "example.com/gizmos/prod namespaced [Gizmo]",
			review:    ciFixKey("example.com", "gizmos", "prod", "create"),
			wantNotes: []string{ciFixLookupNote, "Gizmo (example.com) is not served by the cluster; resource name guessed"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := ciFixCluster(t, tt.crd+tt.object)
			c.extraKinds = []kindInfo{ciFixCRDKind}
			rv := ciFixAuthorizer(c, nil)
			res, err := ciFixJSON(t, c)
			wantProblems(t, err, false)
			if !slices.Contains(res.ids(), tt.wantID) {
				t.Errorf("rows %q, want one %q", res.ids(), tt.wantID)
			}
			if !slices.Contains(res.ids(), "apiextensions.k8s.io/customresourcedefinitions/ cluster [CustomResourceDefinition]") {
				t.Errorf("rows %q, want the CRD row", res.ids())
			}
			if !slices.Contains(rv.reviews(), tt.review) {
				t.Errorf("reviews %v, want %s", rv.reviews(), tt.review)
			}
			if !slices.Equal(res.Notes, tt.wantNotes) {
				t.Errorf("notes = %q, want %q", res.Notes, tt.wantNotes)
			}
		})
	}
}

func TestCanIReasons(t *testing.T) {
	t.Parallel()
	c := ciFixCluster(t, ciFixManifest)
	rv := ciFixAuthorizer(c, map[string]ciFixVerdict{
		ciFixKey("apps", "deployments", "prod", "create"): {Reason: "RBAC: no rule"},
		ciFixKey("apps", "deployments", "prod", "patch"):  {EvaluationError: "webhook authorizer unavailable"},
		ciFixKey("apps", "deployments", "prod", "delete"): {Reason: "RBAC: no rule"},
		ciFixKey("", "services", "prod", "delete"):        {},
	})
	rv.allowReason = "RBAC: allowed by ClusterRoleBinding \"admin\""
	res, err := ciFixJSON(t, c)
	wantProblems(t, err, true)
	dep := res.row(t, "apps", "deployments", "prod", false)
	got := slices.Clone(dep.Reasons)
	slices.Sort(got)
	if want := []string{"RBAC: no rule", "webhook authorizer unavailable"}; !slices.Equal(got, want) {
		t.Errorf("deployments reasons = %q, want %q (distinct, denied verbs only)", dep.Reasons, want)
	}
	if svc := res.row(t, "", "services", "prod", false); len(svc.Reasons) != 0 || !slices.Equal(svc.Denied, []string{"delete"}) {
		t.Errorf("services reasons %q denied %v, want no reasons / [delete]", svc.Reasons, svc.Denied)
	}
	if rec := res.row(t, "", "secrets", "prod", true); len(rec.Reasons) != 0 {
		t.Errorf("records reasons = %q, want none: allowed verbs carry no reasons", rec.Reasons)
	}
}

func TestCanIImpersonation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantUser   string
		wantGroups []string
		wantAs     string
	}{
		{"none", nil, "", nil, ""},
		{"user", []string{"--as", "system:serviceaccount:ci:deployer"}, "system:serviceaccount:ci:deployer", nil,
			"As: system:serviceaccount:ci:deployer"},
		{"user and groups", []string{"--as", "u", "--as-group", "g1", "--as-group", "g2"}, "u", []string{"g1", "g2"},
			"As: u (groups: g1,g2)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := ciFixCluster(t, ciFixManifest)
			ciFixAuthorizer(c, nil)
			res, err := ciFixJSON(t, c, tt.args...)
			wantProblems(t, err, false)
			if res.User != tt.wantUser || !slices.Equal(res.Groups, tt.wantGroups) {
				t.Errorf("user/groups = %q/%q, want %q/%q", res.User, res.Groups, tt.wantUser, tt.wantGroups)
			}
			if _, ok := res.raw["user"]; ok != (tt.wantUser != "") {
				t.Errorf("user key present = %v, want %v", ok, tt.wantUser != "")
			}
			if _, ok := res.raw["groups"]; ok != (tt.wantGroups != nil) {
				t.Errorf("groups key present = %v, want %v", ok, tt.wantGroups != nil)
			}

			c = ciFixCluster(t, ciFixManifest)
			ciFixAuthorizer(c, nil)
			out, err := ciFixText(t, c, tt.args...)
			wantProblems(t, err, false)
			if tt.wantAs == "" {
				if strings.Contains(out, "As:") {
					t.Errorf("As: line without --as:\n%s", out)
				}
				return
			}
			if lines := strings.Split(out, "\n"); len(lines) < 2 || lines[1] != tt.wantAs {
				t.Errorf("want %q as the second line in\n%s", tt.wantAs, out)
			}
		})
	}
}

func TestCanIRevision(t *testing.T) {
	t.Parallel()
	newC := func(t *testing.T) *cluster {
		c := newCluster(t)
		c.release("api", "prod", 1, common.StatusSuperseded, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: old\n")
		c.release("api", "prod", 2, common.StatusDeployed, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: api\n")
		ciFixAuthorizer(c, nil)
		return c
	}
	tests := []struct {
		name     string
		args     []string
		revision int
		rows     []string
	}{
		{"latest by default", nil, 2, []string{"apps/deployments/prod namespaced [Deployment]", "/secrets/prod namespaced records []"}},
		{"older revision", []string{"--revision", "1"}, 1, []string{"/configmaps/prod namespaced [ConfigMap]", "/secrets/prod namespaced records []"}},
		{"short flag", []string{"-r", "1"}, 1, []string{"/configmaps/prod namespaced [ConfigMap]", "/secrets/prod namespaced records []"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res, err := ciFixJSON(t, newC(t), tt.args...)
			wantProblems(t, err, false)
			if res.Revision != tt.revision {
				t.Errorf("revision = %d, want %d", res.Revision, tt.revision)
			}
			if got := res.ids(); !slices.Equal(got, tt.rows) {
				t.Errorf("rows = %q, want %q", got, tt.rows)
			}
		})
	}

	t.Run("header", func(t *testing.T) {
		t.Parallel()
		out, err := ciFixText(t, newC(t), "-r", "1")
		wantProblems(t, err, false)
		if !strings.HasPrefix(out, "Release: api (namespace prod, revision 1)\n") {
			t.Errorf("header missing:\n%s", out)
		}
	})

	t.Run("negative", func(t *testing.T) {
		t.Parallel()
		_, err := ciFixText(t, newC(t), "--revision", "-1")
		if err == nil || errors.Is(err, ErrProblems) || !strings.Contains(err.Error(), "invalid revision -1: must not be negative") {
			t.Fatalf("want negative revision error, got %v", err)
		}
	})
}

// ciFixConfigMapRelease stores revision 1 of prod/api with the configmap driver.
func ciFixConfigMapRelease(c *cluster, manifest string) {
	c.t.Helper()
	rel := &rspb.Release{
		Name: "api", Namespace: "prod", Version: 1, Manifest: manifest,
		Info:  &rspb.Info{Status: common.StatusDeployed, LastDeployed: now.Add(-time.Hour)},
		Chart: &chart.Chart{Metadata: &chart.Metadata{Name: "api", Version: "1.0.0", AppVersion: "2.0"}},
	}
	if err := driver.NewConfigMaps(c.kube.CoreV1().ConfigMaps("prod")).Create("sh.helm.release.v1.api.v1", rel); err != nil {
		c.t.Fatal(err)
	}
}

func TestCanIConfigMapDriver(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	ciFixConfigMapRelease(c, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: api\n")
	rv := ciFixAuthorizer(c, ciFixDenyAll("", "configmaps", "prod", "update"))
	res, err := ciFixJSONDriver(t, c, helm.StorageConfigMap)
	wantProblems(t, err, true)
	wantIDs := []string{"apps/deployments/prod namespaced [Deployment]", "/configmaps/prod namespaced records []"}
	if got := res.ids(); !slices.Equal(got, wantIDs) {
		t.Errorf("rows = %q, want %q", got, wantIDs)
	}
	rec := res.row(t, "", "configmaps", "prod", true)
	if !slices.Equal(rec.Denied, []string{"update"}) || !slices.Equal(rec.Allowed, []string{"get", "list", "create", "delete"}) {
		t.Errorf("records allowed %v denied %v", rec.Allowed, rec.Denied)
	}
	var want []string
	want = append(want, ciFixAllKeys("apps", "deployments", "prod", ciFixObjectVerbs)...)
	want = append(want, ciFixAllKeys("", "configmaps", "prod", ciFixRecordsVerbs)...)
	rv.wantReviews(t, want)
	rv.wantReadOnly(t, c)
}

func TestCanIReviewError(t *testing.T) {
	t.Parallel()
	c := ciFixCluster(t, ciFixManifest)
	rv := ciFixAuthorizer(c, nil)
	rv.err = errors.New("the server is on fire")
	_, err := ciFixText(t, c)
	if err == nil || errors.Is(err, ErrProblems) || !strings.Contains(err.Error(), "the server is on fire") {
		t.Fatalf("want the review error, got %v", err)
	}
}

// The records row names the namespace the records were read from (-n), which may differ from the release namespace.
func TestCanIRecordsInStorageNamespace(t *testing.T) {
	t.Parallel()
	manifest := `---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: shared
  namespace: other
`
	c := newCluster(t)
	c.releaseStoredIn("flux", "api", "apps", 1, common.StatusDeployed, manifest, nil)
	rv := ciFixAuthorizer(c, nil)
	out, err := ciFixRunIn(t, c, "flux", helm.StorageSecret, "api", "-n", "flux", "-o", "json")
	wantProblems(t, err, false)
	var res ciFixResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decoding %q: %v", out, err)
	}
	wantIDs := []string{
		"/configmaps/other namespaced [ConfigMap]",
		"apps/deployments/apps namespaced [Deployment]",
		"/secrets/flux namespaced records []",
	}
	if got := res.ids(); !slices.Equal(got, wantIDs) {
		t.Errorf("rows =\n  %q\nwant\n  %q", got, wantIDs)
	}
	var want []string
	want = append(want, ciFixAllKeys("", "configmaps", "other", ciFixObjectVerbs)...)
	want = append(want, ciFixAllKeys("apps", "deployments", "apps", ciFixObjectVerbs)...)
	want = append(want, ciFixAllKeys("", "secrets", "flux", ciFixRecordsVerbs)...)
	rv.wantReviews(t, want)
	rv.wantReadOnly(t, c)
}

// Rows sort field by field: cluster-scoped first, then group, resource and namespace; records last. Joining the
// fields into one string would sort group foo.io.x before foo.io, since '.' < '/'.
func TestCanIRowOrder(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		manifest string
		wantIDs  []string
	}{
		{"group is a prefix of another", `---
apiVersion: foo.io.x/v1
kind: Thing
metadata:
  name: b
---
apiVersion: foo.io/v1
kind: Thing
metadata:
  name: a
`, []string{
			"foo.io/things/prod namespaced [Thing]",
			"foo.io.x/things/prod namespaced [Thing]",
			"/secrets/prod namespaced records []",
		}},
		{"same group and resource, namespaces differ", `---
apiVersion: foo.io/v1
kind: Thing
metadata:
  name: b
  namespace: a.b
---
apiVersion: foo.io/v1
kind: Thing
metadata:
  name: a
  namespace: a
`, []string{
			"foo.io/things/a namespaced [Thing]",
			"foo.io/things/a.b namespaced [Thing]",
			"/secrets/prod namespaced records []",
		}},
		{"cluster-scoped before namespaced", `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: a
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: b
`, []string{
			"rbac.authorization.k8s.io/clusterroles/ cluster [ClusterRole]",
			"/configmaps/prod namespaced [ConfigMap]",
			"/secrets/prod namespaced records []",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := ciFixCluster(t, tt.manifest)
			ciFixAuthorizer(c, nil)
			res, err := ciFixJSON(t, c)
			wantProblems(t, err, false)
			if got := res.ids(); !slices.Equal(got, tt.wantIDs) {
				t.Errorf("rows =\n  %q\nwant\n  %q", got, tt.wantIDs)
			}
		})
	}
}
