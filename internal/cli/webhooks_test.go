package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/release/common"
	rspb "helm.sh/helm/v4/pkg/release/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// Tests for `webhooks` (issue #57). They run the CLI against the fake cluster and decode -o json into local
// structs, so they do not depend on production types. Names carry a whFix prefix.

var whFixKinds = []kindInfo{
	{schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingWebhookConfiguration"}, "validatingwebhookconfigurations", false},
	{schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "MutatingWebhookConfiguration"}, "mutatingwebhookconfigurations", false},
	{schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, "namespaces", false},
	{schema.GroupVersionKind{Group: "discovery.k8s.io", Version: "v1", Kind: "EndpointSlice"}, "endpointslices", true},
}

// whFixManifest is revision 1 of release prod/api: namespaced objects in the release namespace and in shared,
// one cluster-scoped object; only the Deployment carries labels.
const whFixManifest = `---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  labels:
    app: api
---
apiVersion: v1
kind: Service
metadata:
  name: api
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

var whFixHook = &rspb.Hook{
	Name: "api-migrate", Kind: "Job", Path: "api/templates/migrate.yaml",
	Events:   []rspb.HookEvent{rspb.HookPreUpgrade},
	Manifest: "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: api-migrate\n",
}

// whFixAllObjects are all objects of whFixManifest plus the hook, as the command lists them.
var whFixAllObjects = []string{"ClusterRole/api-reader", "ConfigMap/shared/api-config", "Deployment/prod/api", "Job/prod/api-migrate", "Service/prod/api"}

func whFixStrings(s []string) []any {
	l := make([]any, 0, len(s))
	for _, v := range s {
		l = append(l, v)
	}
	return l
}

// whFixRule is a rule for the given groups, versions and resources; ops default to CREATE and UPDATE.
func whFixRule(groups, versions, resources []string, ops ...string) map[string]any {
	if len(ops) == 0 {
		ops = []string{"CREATE", "UPDATE"}
	}
	return map[string]any{
		"apiGroups": whFixStrings(groups), "apiVersions": whFixStrings(versions),
		"resources": whFixStrings(resources), "operations": whFixStrings(ops),
	}
}

// whFixAnyRule matches every object.
func whFixAnyRule() map[string]any {
	return whFixRule([]string{"*"}, []string{"*"}, []string{"*"}, "*")
}

// whFixEntry is a webhook entry with no defaults spelled out, served by webhooks/wh-svc.
func whFixEntry(name string, rules ...map[string]any) map[string]any {
	l := []any{}
	for _, r := range rules {
		l = append(l, r)
	}
	return map[string]any{
		"name":                    name,
		"clientConfig":            map[string]any{"service": map[string]any{"namespace": "webhooks", "name": "wh-svc"}},
		"rules":                   l,
		"sideEffects":             "None",
		"admissionReviewVersions": []any{"v1"},
	}
}

// whFixWith returns a copy of entry with the given top-level fields set.
func whFixWith(entry map[string]any, fields map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range entry {
		out[k] = v
	}
	for k, v := range fields {
		out[k] = v
	}
	return out
}

// whFixService points entry at service ns/name.
func whFixService(entry map[string]any, ns, name string) map[string]any {
	return whFixWith(entry, map[string]any{"clientConfig": map[string]any{"service": map[string]any{"namespace": ns, "name": name}}})
}

func whFixConfigObject(typ, name string, entries ...map[string]any) *unstructured.Unstructured {
	kind := "ValidatingWebhookConfiguration"
	if typ == "mutating" {
		kind = "MutatingWebhookConfiguration"
	}
	l := []any{}
	for _, e := range entries {
		l = append(l, e)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1", "kind": kind,
		"metadata": map[string]any{"name": name},
		"webhooks": l,
	}}
}

// whFixConfig adds a live webhook configuration of type validating or mutating.
func whFixConfig(c *cluster, typ, name string, entries ...map[string]any) {
	c.live = append(c.live, whFixConfigObject(typ, name, entries...))
}

func whFixNamespace(c *cluster, name string, labels map[string]any) {
	c.live = append(c.live, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": name, "labels": labels},
	}})
}

func whFixServiceObject(c *cluster, ns, name string) {
	c.live = append(c.live, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     map[string]any{"ports": []any{map[string]any{"port": int64(443)}}},
	}})
}

// whFixSlice adds an EndpointSlice of service ns/service; each element of ready is one endpoint whose
// conditions.ready is that value (nil: not set).
func whFixSlice(c *cluster, ns, name, service string, ready ...any) {
	eps := []any{}
	for i, r := range ready {
		cond := map[string]any{}
		if r != nil {
			cond["ready"] = r
		}
		eps = append(eps, map[string]any{"addresses": []any{"10.0.0." + strconv.Itoa(i+1)}, "conditions": cond})
	}
	c.live = append(c.live, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
		"metadata": map[string]any{
			"name": name, "namespace": ns,
			"labels": map[string]any{"kubernetes.io/service-name": service},
		},
		"addressType": "IPv4",
		"endpoints":   eps,
	}})
}

// whFixCluster has revision 1 of prod/api (whFixManifest with whFixHook) and the webhook service webhooks/wh-svc
// with one ready endpoint. No Namespace objects exist.
func whFixCluster(t *testing.T) *cluster {
	t.Helper()
	c := newCluster(t)
	c.extraKinds = whFixKinds
	c.release("api", "prod", 1, common.StatusDeployed, whFixManifest, whFixHook)
	whFixServiceObject(c, "webhooks", "wh-svc")
	whFixSlice(c, "webhooks", "wh-svc-1", "wh-svc", true)
	return c
}

func whFixForbidList(resource string) func(*dynamicfake.FakeDynamicClient) {
	return func(f *dynamicfake.FakeDynamicClient) {
		f.PrependReactor("list", resource, func(a clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: a.GetResource().Group, Resource: resource}, "", errors.New("denied"))
		})
	}
}

// whFixCA is a base64 caBundle of self-signed certificates expiring at the given times, in that order.
func whFixCA(t *testing.T, notAfter ...time.Time) string {
	t.Helper()
	var pemData []byte
	for i, na := range notAfter {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(int64(i + 1)),
			Subject:               pkix.Name{CommonName: "webhook-ca"},
			NotBefore:             now.Add(-365 * 24 * time.Hour),
			NotAfter:              na,
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		pemData = append(pemData, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	return base64.StdEncoding.EncodeToString(pemData)
}

// whFixWithCA sets clientConfig.caBundle of entry (keeping its service).
func whFixWithCA(entry map[string]any, bundle string) map[string]any {
	cc := map[string]any{"caBundle": bundle}
	for k, v := range entry["clientConfig"].(map[string]any) {
		cc[k] = v
	}
	return whFixWith(entry, map[string]any{"clientConfig": cc})
}

// whFixResult is `webhooks -o json` as the tests read it.
type whFixResult struct {
	Release   string           `json:"release"`
	Namespace string           `json:"namespace"`
	Revision  int              `json:"revision"`
	Webhooks  []whFixWebhook   `json:"webhooks"`
	raw       map[string]any   // the whole document
	rawHooks  []map[string]any // webhooks as raw maps, for omitted fields
}

type whFixWebhook struct {
	Type               string   `json:"type"`
	Configuration      string   `json:"configuration"`
	Name               string   `json:"name"`
	FailurePolicy      string   `json:"failurePolicy"`
	TimeoutSeconds     int      `json:"timeoutSeconds"`
	Service            string   `json:"service"`
	URL                string   `json:"url"`
	ReadyEndpoints     *int     `json:"readyEndpoints"`
	CAExpires          string   `json:"caExpires"`
	InstalledByRelease bool     `json:"installedByRelease"`
	ObjectCount        int      `json:"objectCount"`
	Objects            []string `json:"objects"`
	FailClosed         bool     `json:"failClosed"`
	Reason             string   `json:"reason"`
	Notes              []string `json:"notes"`
}

// whFixJSON runs `webhooks api -o json` plus args in namespace prod and decodes the output.
func whFixJSON(t *testing.T, c *cluster, args ...string) (whFixResult, error) {
	t.Helper()
	out, err := run(t, c, "prod", append([]string{"webhooks", "api", "-o", "json"}, args...)...)
	if err != nil && !errors.Is(err, ErrProblems) {
		t.Fatalf("webhooks: %v", err)
	}
	var res whFixResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decoding %q: %v", out, err)
	}
	if err := json.Unmarshal([]byte(out), &res.raw); err != nil {
		t.Fatal(err)
	}
	var hooks struct {
		Webhooks []map[string]any `json:"webhooks"`
	}
	if err := json.Unmarshal([]byte(out), &hooks); err != nil {
		t.Fatal(err)
	}
	res.rawHooks = hooks.Webhooks
	return res, err
}

// whFixFind returns the reported webhook named name (nil when not reported).
func whFixFind(res whFixResult, name string) *whFixWebhook {
	for i := range res.Webhooks {
		if res.Webhooks[i].Name == name {
			return &res.Webhooks[i]
		}
	}
	return nil
}

func whFixMust(t *testing.T, res whFixResult, name string) whFixWebhook {
	t.Helper()
	w := whFixFind(res, name)
	if w == nil {
		t.Fatalf("webhook %s not reported; got %+v", name, res.Webhooks)
	}
	return *w
}

// whFixRawField reports whether the raw JSON of webhook name has field set to a non-null value.
func whFixRawField(t *testing.T, res whFixResult, name, field string) bool {
	t.Helper()
	for _, h := range res.rawHooks {
		if h["name"] == name {
			v, ok := h[field]
			return ok && v != nil
		}
	}
	t.Fatalf("webhook %s not in raw output", name)
	return false
}

func whFixReady(p *int) string {
	if p == nil {
		return "<nil>"
	}
	return strconv.Itoa(*p)
}

// TestWebhooksRules checks which release objects a webhook's rules intercept.
func TestWebhooksRules(t *testing.T) {
	t.Parallel()
	deploy := []string{"deployments"}
	tests := []struct {
		name  string
		entry map[string]any
		want  []string // nil: the webhook is not reported
	}{
		{"group version resource", whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, deploy)), []string{"Deployment/prod/api"}},
		{"wildcard everything", whFixEntry("w", whFixAnyRule()), whFixAllObjects},
		{"star resources in core group", whFixEntry("w", whFixRule([]string{""}, []string{"*"}, []string{"*"})),
			[]string{"ConfigMap/shared/api-config", "Service/prod/api"}},
		{"star-slash-star resources", whFixEntry("w", whFixRule([]string{""}, []string{"v1"}, []string{"*/*"})),
			[]string{"ConfigMap/shared/api-config", "Service/prod/api"}},
		{"hooks are objects", whFixEntry("w", whFixRule([]string{"batch"}, []string{"v1"}, []string{"jobs"})), []string{"Job/prod/api-migrate"}},
		{"cluster-scoped object", whFixEntry("w", whFixRule([]string{"rbac.authorization.k8s.io"}, []string{"v1"}, []string{"clusterroles"})),
			[]string{"ClusterRole/api-reader"}},
		{"subresource only", whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, []string{"deployments/status"})), nil},
		{"other group", whFixEntry("w", whFixRule([]string{"batch"}, []string{"v1"}, deploy)), nil},
		{"other resource", whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, []string{"statefulsets"})), nil},
		{"CONNECT only", whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, deploy, "CONNECT")), nil},
		{"UPDATE only", whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, deploy, "UPDATE")), []string{"Deployment/prod/api"}},
		{"DELETE only", whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, deploy, "DELETE")), []string{"Deployment/prod/api"}},
		{"star operations", whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, deploy, "*")), []string{"Deployment/prod/api"}},
		{"scope Cluster", whFixEntry("w", whFixWith(whFixAnyRule(), map[string]any{"scope": "Cluster"})), []string{"ClusterRole/api-reader"}},
		{"scope Namespaced", whFixEntry("w", whFixWith(whFixAnyRule(), map[string]any{"scope": "Namespaced"})),
			[]string{"ConfigMap/shared/api-config", "Deployment/prod/api", "Job/prod/api-migrate", "Service/prod/api"}},
		{"scope star", whFixEntry("w", whFixWith(whFixAnyRule(), map[string]any{"scope": "*"})), whFixAllObjects},
		{"scope Cluster on a namespaced resource", whFixEntry("w", whFixWith(whFixRule([]string{"apps"}, []string{"v1"}, deploy), map[string]any{"scope": "Cluster"})), nil},
		{"Exact with another version", whFixWith(whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1beta1"}, deploy)), map[string]any{"matchPolicy": "Exact"}), nil},
		{"Exact with the same version", whFixWith(whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, deploy)), map[string]any{"matchPolicy": "Exact"}),
			[]string{"Deployment/prod/api"}},
		{"default policy ignores version", whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1beta1"}, deploy)), []string{"Deployment/prod/api"}},
		{"Equivalent ignores version", whFixWith(whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1beta1"}, deploy)), map[string]any{"matchPolicy": "Equivalent"}),
			[]string{"Deployment/prod/api"}},
		{"second rule matches", whFixEntry("w",
			whFixRule([]string{"apps"}, []string{"v1"}, []string{"statefulsets"}),
			whFixRule([]string{""}, []string{"v1"}, []string{"services"})), []string{"Service/prod/api"}},
		{"objectSelector matches manifest labels", whFixWith(whFixEntry("w", whFixAnyRule()),
			map[string]any{"objectSelector": map[string]any{"matchLabels": map[string]any{"app": "api"}}}), []string{"Deployment/prod/api"}},
		{"objectSelector matches nothing", whFixWith(whFixEntry("w", whFixAnyRule()),
			map[string]any{"objectSelector": map[string]any{"matchLabels": map[string]any{"app": "web"}}}), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := whFixCluster(t)
			whFixConfig(c, "validating", "guard", tt.entry)
			res, err := whFixJSON(t, c)
			wantProblems(t, err, false)
			w := whFixFind(res, "w")
			if tt.want == nil {
				if w != nil {
					t.Fatalf("webhook reported with objects %v, want not reported", w.Objects)
				}
				if res.Webhooks == nil || len(res.Webhooks) != 0 {
					t.Errorf("webhooks = %+v, want []", res.Webhooks)
				}
				return
			}
			if w == nil {
				t.Fatalf("webhook not reported, want objects %v", tt.want)
			}
			if !slices.Equal(w.Objects, tt.want) || w.ObjectCount != len(tt.want) {
				t.Errorf("objects = %v (count %d), want %v", w.Objects, w.ObjectCount, tt.want)
			}
			if w.Type != "validating" || w.Configuration != "guard" || w.InstalledByRelease {
				t.Errorf("webhook = %+v", *w)
			}
		})
	}
}

// TestWebhooksSelectors checks namespaceSelector (against live Namespace labels) and matchConditions.
func TestWebhooksSelectors(t *testing.T) {
	t.Parallel()
	nsSel := func(labels map[string]any) map[string]any {
		return whFixWith(whFixEntry("w", whFixAnyRule()), map[string]any{"namespaceSelector": map[string]any{"matchLabels": labels}})
	}
	teamA := map[string]any{"kubernetes.io/metadata.name": "prod", "team": "a"}
	tests := []struct {
		name      string
		entry     map[string]any
		setup     func(c *cluster)
		want      []string
		wantNotes []string
	}{
		{
			name:  "namespace labels match",
			entry: nsSel(map[string]any{"team": "a"}),
			setup: func(c *cluster) { whFixNamespace(c, "prod", teamA) },
			// shared has no Namespace object: only its name label, so it does not match; ClusterRole ignores the selector
			want: []string{"ClusterRole/api-reader", "Deployment/prod/api", "Job/prod/api-migrate", "Service/prod/api"},
		},
		{
			name:  "namespace labels do not match",
			entry: nsSel(map[string]any{"team": "b"}),
			setup: func(c *cluster) { whFixNamespace(c, "prod", teamA) },
			want:  []string{"ClusterRole/api-reader"},
		},
		{
			name:  "namespace not found keeps its name label",
			entry: nsSel(map[string]any{"kubernetes.io/metadata.name": "shared"}),
			setup: func(_ *cluster) {},
			want:  []string{"ClusterRole/api-reader", "ConfigMap/shared/api-config"},
		},
		{
			name:  "namespace not found has no other labels",
			entry: nsSel(map[string]any{"team": "a"}),
			setup: func(_ *cluster) {},
			want:  []string{"ClusterRole/api-reader"},
		},
		{
			name: "matchExpressions on namespace labels",
			entry: whFixWith(whFixEntry("w", whFixAnyRule()), map[string]any{"namespaceSelector": map[string]any{"matchExpressions": []any{
				map[string]any{"key": "team", "operator": "NotIn", "values": []any{"a"}},
			}}}),
			setup: func(c *cluster) { whFixNamespace(c, "prod", teamA) },
			want:  []string{"ClusterRole/api-reader", "ConfigMap/shared/api-config"},
		},
		{
			name:      "namespaces forbidden: assumed to match",
			entry:     nsSel(map[string]any{"team": "b"}),
			setup:     func(c *cluster) { c.dynamicReactors = append(c.dynamicReactors, forbidGet("namespaces")) },
			want:      whFixAllObjects,
			wantNotes: []string{"namespace labels unreadable, assumed to match"},
		},
		{
			name: "matchConditions are not evaluated",
			entry: whFixWith(whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, []string{"deployments"})), map[string]any{"matchConditions": []any{
				map[string]any{"name": "never", "expression": "false"},
			}}),
			setup:     func(_ *cluster) {},
			want:      []string{"Deployment/prod/api"},
			wantNotes: []string{"matchConditions not evaluated"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := whFixCluster(t)
			tt.setup(c)
			whFixConfig(c, "validating", "guard", tt.entry)
			res, err := whFixJSON(t, c)
			wantProblems(t, err, false)
			w := whFixMust(t, res, "w")
			if !slices.Equal(w.Objects, tt.want) || w.ObjectCount != len(tt.want) {
				t.Errorf("objects = %v (count %d), want %v", w.Objects, w.ObjectCount, tt.want)
			}
			for _, n := range tt.wantNotes {
				if !slices.Contains(w.Notes, n) {
					t.Errorf("notes = %q, want %q among them", w.Notes, n)
				}
			}
			if len(tt.wantNotes) == 0 && len(w.Notes) != 0 {
				t.Errorf("notes = %q, want none", w.Notes)
			}
		})
	}
}

// TestWebhooksTarget checks defaults, the target service, ready endpoints, the CA bundle and fail-closed.
func TestWebhooksTarget(t *testing.T) {
	t.Parallel()
	base := func() map[string]any {
		return whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, []string{"deployments"}))
	}
	tests := []struct {
		name     string
		entry    func(t *testing.T) map[string]any
		setup    func(c *cluster)
		problems bool
		check    func(t *testing.T, res whFixResult, w whFixWebhook)
	}{
		{
			name:  "defaults",
			entry: func(*testing.T) map[string]any { return base() },
			check: func(t *testing.T, res whFixResult, w whFixWebhook) {
				if w.FailurePolicy != "Fail" || w.TimeoutSeconds != 10 || w.Service != "webhooks/wh-svc:443" || w.URL != "" {
					t.Errorf("webhook = %+v", w)
				}
				if w.ReadyEndpoints == nil || *w.ReadyEndpoints != 1 || w.FailClosed || w.Reason != "" {
					t.Errorf("ready = %s, failClosed = %v, reason = %q", whFixReady(w.ReadyEndpoints), w.FailClosed, w.Reason)
				}
				if w.CAExpires != "" || whFixRawField(t, res, "w", "caExpires") {
					t.Errorf("caExpires = %q, want omitted", w.CAExpires)
				}
			},
		},
		{
			name: "explicit policy, timeout and port",
			entry: func(*testing.T) map[string]any {
				return whFixWith(base(), map[string]any{
					"failurePolicy": "Ignore", "timeoutSeconds": int64(5),
					"clientConfig": map[string]any{"service": map[string]any{"namespace": "webhooks", "name": "wh-svc", "port": int64(8443)}},
				})
			},
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.FailurePolicy != "Ignore" || w.TimeoutSeconds != 5 || w.Service != "webhooks/wh-svc:8443" {
					t.Errorf("webhook = %+v", w)
				}
			},
		},
		{
			name:  "ready endpoints summed over the slices of the service",
			entry: func(*testing.T) map[string]any { return whFixService(base(), "webhooks", "multi") },
			setup: func(c *cluster) {
				whFixServiceObject(c, "webhooks", "multi")
				whFixSlice(c, "webhooks", "multi-a", "multi", nil, true, false) // nil counts as ready, false does not
				whFixSlice(c, "webhooks", "multi-b", "multi", true)
				whFixSlice(c, "webhooks", "other-a", "other", true, true, true) // another service
				whFixSlice(c, "elsewhere", "multi-x", "multi", true, true)      // same name, other namespace
			},
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.ReadyEndpoints == nil || *w.ReadyEndpoints != 3 || w.FailClosed {
					t.Errorf("ready = %s, failClosed = %v, want 3, false", whFixReady(w.ReadyEndpoints), w.FailClosed)
				}
			},
		},
		{
			name:  "Fail with no ready endpoints fails closed",
			entry: func(*testing.T) map[string]any { return whFixService(base(), "webhooks", "down") },
			setup: func(c *cluster) {
				whFixServiceObject(c, "webhooks", "down")
				whFixSlice(c, "webhooks", "down-a", "down", false)
			},
			problems: true,
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.ReadyEndpoints == nil || *w.ReadyEndpoints != 0 || !w.FailClosed || w.Reason != "no ready endpoints" {
					t.Errorf("ready = %s, failClosed = %v, reason = %q", whFixReady(w.ReadyEndpoints), w.FailClosed, w.Reason)
				}
			},
		},
		{
			name:     "Fail with no endpoint slices fails closed",
			entry:    func(*testing.T) map[string]any { return whFixService(base(), "webhooks", "bare") },
			setup:    func(c *cluster) { whFixServiceObject(c, "webhooks", "bare") },
			problems: true,
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.ReadyEndpoints == nil || *w.ReadyEndpoints != 0 || !w.FailClosed || w.Reason != "no ready endpoints" {
					t.Errorf("ready = %s, failClosed = %v, reason = %q", whFixReady(w.ReadyEndpoints), w.FailClosed, w.Reason)
				}
			},
		},
		{
			name:     "Fail with a missing service fails closed",
			entry:    func(*testing.T) map[string]any { return whFixService(base(), "webhooks", "gone") },
			problems: true,
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if !w.FailClosed || w.Reason != "service not found" {
					t.Errorf("failClosed = %v, reason = %q", w.FailClosed, w.Reason)
				}
				if w.ReadyEndpoints == nil || *w.ReadyEndpoints != 0 {
					t.Errorf("ready = %s, want 0", whFixReady(w.ReadyEndpoints))
				}
				// the reason is not repeated as a note
				if slices.Contains(w.Notes, "service not found") {
					t.Errorf("notes = %q, want no %q", w.Notes, "service not found")
				}
			},
		},
		{
			name: "Ignore with a missing service notes it",
			entry: func(*testing.T) map[string]any {
				return whFixWith(whFixService(base(), "webhooks", "gone"), map[string]any{"failurePolicy": "Ignore"})
			},
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.FailClosed || w.Reason != "" {
					t.Errorf("failClosed = %v, reason = %q", w.FailClosed, w.Reason)
				}
				if !slices.Contains(w.Notes, "service not found") {
					t.Errorf("notes = %q, want %q among them", w.Notes, "service not found")
				}
			},
		},
		{
			name: "Ignore with no ready endpoints does not fail closed",
			entry: func(*testing.T) map[string]any {
				return whFixWith(whFixService(base(), "webhooks", "bare"), map[string]any{"failurePolicy": "Ignore"})
			},
			setup: func(c *cluster) { whFixServiceObject(c, "webhooks", "bare") },
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.ReadyEndpoints == nil || *w.ReadyEndpoints != 0 || w.FailClosed || w.Reason != "" {
					t.Errorf("ready = %s, failClosed = %v, reason = %q", whFixReady(w.ReadyEndpoints), w.FailClosed, w.Reason)
				}
			},
		},
		{
			name: "URL webhook has no endpoints and does not fail closed",
			entry: func(*testing.T) map[string]any {
				return whFixWith(base(), map[string]any{"clientConfig": map[string]any{"url": "https://hooks.example.com/validate"}})
			},
			check: func(t *testing.T, res whFixResult, w whFixWebhook) {
				if w.URL != "https://hooks.example.com/validate" || w.Service != "" || w.FailClosed {
					t.Errorf("webhook = %+v", w)
				}
				if whFixRawField(t, res, "w", "readyEndpoints") {
					t.Errorf("readyEndpoints = %s, want omitted", whFixReady(w.ReadyEndpoints))
				}
				if whFixRawField(t, res, "w", "service") {
					t.Errorf("service present in JSON, want omitted")
				}
			},
		},
		{
			name:  "services forbidden: unreadable, not fail closed",
			entry: func(*testing.T) map[string]any { return base() },
			setup: func(c *cluster) { c.dynamicReactors = append(c.dynamicReactors, forbidGet("services")) },
			check: func(t *testing.T, res whFixResult, w whFixWebhook) {
				if whFixRawField(t, res, "w", "readyEndpoints") || w.FailClosed {
					t.Errorf("ready = %s, failClosed = %v", whFixReady(w.ReadyEndpoints), w.FailClosed)
				}
				if !slices.Contains(w.Notes, "service unreadable") {
					t.Errorf("notes = %q", w.Notes)
				}
			},
		},
		{
			name:  "endpointslices forbidden: unreadable, not fail closed",
			entry: func(*testing.T) map[string]any { return base() },
			setup: func(c *cluster) { c.dynamicReactors = append(c.dynamicReactors, whFixForbidList("endpointslices")) },
			check: func(t *testing.T, res whFixResult, w whFixWebhook) {
				if whFixRawField(t, res, "w", "readyEndpoints") || w.FailClosed {
					t.Errorf("ready = %s, failClosed = %v", whFixReady(w.ReadyEndpoints), w.FailClosed)
				}
				if !slices.Contains(w.Notes, "service unreadable") {
					t.Errorf("notes = %q", w.Notes)
				}
			},
		},
		{
			name: "caExpires is the earliest certificate",
			entry: func(t *testing.T) map[string]any {
				return whFixWithCA(base(), whFixCA(t,
					time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
					time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
					time.Date(2028, 6, 1, 0, 0, 0, 0, time.UTC)))
			},
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.CAExpires != "2026-12-01T00:00:00Z" || w.FailClosed {
					t.Errorf("caExpires = %q, failClosed = %v", w.CAExpires, w.FailClosed)
				}
			},
		},
		{
			name:     "Fail with an expired CA fails closed",
			entry:    func(t *testing.T) map[string]any { return whFixWithCA(base(), whFixCA(t, now.Add(-24*time.Hour))) },
			problems: true,
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.CAExpires != "2026-10-17T12:00:00Z" || !w.FailClosed || w.Reason != "CA expired" {
					t.Errorf("caExpires = %q, failClosed = %v, reason = %q", w.CAExpires, w.FailClosed, w.Reason)
				}
			},
		},
		{
			name: "Ignore with an expired CA does not fail closed",
			entry: func(t *testing.T) map[string]any {
				return whFixWith(whFixWithCA(base(), whFixCA(t, now.Add(-24*time.Hour))), map[string]any{"failurePolicy": "Ignore"})
			},
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.FailClosed || w.Reason != "" {
					t.Errorf("failClosed = %v, reason = %q", w.FailClosed, w.Reason)
				}
			},
		},
		{
			name: "URL with Fail and an expired CA fails closed",
			entry: func(t *testing.T) map[string]any {
				url := whFixWith(base(), map[string]any{"clientConfig": map[string]any{"url": "https://hooks.example.com/validate"}})
				return whFixWithCA(url, whFixCA(t, now.Add(-24*time.Hour)))
			},
			problems: true,
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.URL != "https://hooks.example.com/validate" || !w.FailClosed || w.Reason != "CA expired" {
					t.Errorf("url = %q, failClosed = %v, reason = %q", w.URL, w.FailClosed, w.Reason)
				}
			},
		},
		{
			name: "URL with Ignore and an expired CA does not fail closed",
			entry: func(t *testing.T) map[string]any {
				url := whFixWith(base(), map[string]any{
					"failurePolicy": "Ignore",
					"clientConfig":  map[string]any{"url": "https://hooks.example.com/validate"},
				})
				return whFixWithCA(url, whFixCA(t, now.Add(-24*time.Hour)))
			},
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if w.URL != "https://hooks.example.com/validate" || w.FailClosed || w.Reason != "" {
					t.Errorf("url = %q, failClosed = %v, reason = %q", w.URL, w.FailClosed, w.Reason)
				}
			},
		},
		{
			name: "no ready endpoints comes before CA expired",
			entry: func(t *testing.T) map[string]any {
				return whFixWithCA(whFixService(base(), "webhooks", "bare"), whFixCA(t, now.Add(-24*time.Hour)))
			},
			setup:    func(c *cluster) { whFixServiceObject(c, "webhooks", "bare") },
			problems: true,
			check: func(t *testing.T, _ whFixResult, w whFixWebhook) {
				if !w.FailClosed || w.Reason != "no ready endpoints" {
					t.Errorf("failClosed = %v, reason = %q", w.FailClosed, w.Reason)
				}
			},
		},
		{
			name: "unparsable caBundle",
			entry: func(*testing.T) map[string]any {
				return whFixWithCA(base(), base64.StdEncoding.EncodeToString([]byte("not a certificate")))
			},
			check: func(t *testing.T, res whFixResult, w whFixWebhook) {
				if whFixRawField(t, res, "w", "caExpires") || w.FailClosed {
					t.Errorf("caExpires = %q, failClosed = %v", w.CAExpires, w.FailClosed)
				}
				if !slices.Contains(w.Notes, "caBundle unparsable") {
					t.Errorf("notes = %q", w.Notes)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := whFixCluster(t)
			if tt.setup != nil {
				tt.setup(c)
			}
			whFixConfig(c, "validating", "guard", tt.entry(t))
			res, err := whFixJSON(t, c)
			wantProblems(t, err, tt.problems)
			tt.check(t, res, whFixMust(t, res, "w"))
		})
	}
}

// whFixInstalledManifest adds to whFixManifest a webhook configuration that intercepts nothing of the release.
const whFixInstalledManifest = whFixManifest + `---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata:
  name: api-guard
webhooks:
- name: widgets.example.com
  clientConfig:
    service: {namespace: webhooks, name: wh-svc}
  rules:
  - {apiGroups: [example.com], apiVersions: [v1], resources: [widgets], operations: [CREATE]}
  sideEffects: None
  admissionReviewVersions: [v1]
`

func whFixInstalledCluster(t *testing.T) *cluster {
	t.Helper()
	c := newCluster(t)
	c.extraKinds = whFixKinds
	c.release("api", "prod", 1, common.StatusDeployed, whFixInstalledManifest)
	whFixServiceObject(c, "webhooks", "wh-svc")
	whFixSlice(c, "webhooks", "wh-svc-1", "wh-svc", true)
	whFixConfig(c, "validating", "api-guard", whFixEntry("widgets.example.com",
		whFixRule([]string{"example.com"}, []string{"v1"}, []string{"widgets"}, "CREATE")))
	return c
}

func TestWebhooksInstalledByRelease(t *testing.T) {
	t.Parallel()
	res, err := whFixJSON(t, whFixInstalledCluster(t))
	wantProblems(t, err, false)
	w := whFixMust(t, res, "widgets.example.com")
	if !w.InstalledByRelease || w.ObjectCount != 0 || w.Objects == nil || len(w.Objects) != 0 || w.Configuration != "api-guard" {
		t.Errorf("webhook = %+v, want installedByRelease with objects []", w)
	}
}

func TestWebhooksInstalledByReleaseText(t *testing.T) {
	t.Parallel()
	out, err := run(t, whFixInstalledCluster(t), "prod", "webhooks", "api")
	wantProblems(t, err, false)
	if !strings.Contains(out, "api-guard/widgets.example.com") || !strings.Contains(out, "installed by this release") {
		t.Errorf("want the webhook and note in:\n%s", out)
	}
}

func TestWebhooksOrder(t *testing.T) {
	t.Parallel()
	c := whFixCluster(t)
	all := whFixAnyRule()
	whFixConfig(c, "validating", "c-val", whFixEntry("b", all))
	whFixConfig(c, "validating", "a-val", whFixEntry("z", all), whFixEntry("a", all))
	whFixConfig(c, "mutating", "b-mut", whFixEntry("y", all), whFixEntry("x", all))
	whFixConfig(c, "mutating", "a-mut", whFixEntry("q", all))
	res, err := whFixJSON(t, c)
	wantProblems(t, err, false)
	var got []string
	for _, w := range res.Webhooks {
		got = append(got, w.Type+" "+w.Configuration+"/"+w.Name)
	}
	want := []string{"mutating a-mut/q", "mutating b-mut/x", "mutating b-mut/y", "validating a-val/a", "validating a-val/z", "validating c-val/b"}
	if !slices.Equal(got, want) {
		t.Errorf("order = %q, want %q", got, want)
	}
}

func TestWebhooksEmpty(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(c *cluster)
	}{
		{"no configurations", func(*cluster) {}},
		{"configuration intercepts nothing", func(c *cluster) {
			whFixConfig(c, "mutating", "other", whFixEntry("w", whFixRule([]string{"example.com"}, []string{"v1"}, []string{"widgets"})))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := whFixCluster(t)
			tt.setup(c)
			out, err := run(t, c, "prod", "webhooks", "api", "-o", "json")
			wantProblems(t, err, false)
			var raw map[string]any
			if err := json.Unmarshal([]byte(out), &raw); err != nil {
				t.Fatalf("decoding %q: %v", out, err)
			}
			if l, ok := raw["webhooks"].([]any); !ok || len(l) != 0 {
				t.Errorf("webhooks = %#v, want []", raw["webhooks"])
			}
			if raw["release"] != "api" || raw["namespace"] != "prod" || raw["revision"] != float64(1) {
				t.Errorf("header = %v", raw)
			}

			c = whFixCluster(t)
			tt.setup(c)
			text, err := run(t, c, "prod", "webhooks", "api")
			wantProblems(t, err, false)
			for _, s := range []string{"Release: api (namespace prod, revision 1)", "No admission webhooks intercept the objects of release api."} {
				if !strings.Contains(text, s) {
					t.Errorf("want %q in:\n%s", s, text)
				}
			}
		})
	}
}

func TestWebhooksText(t *testing.T) {
	t.Parallel()
	c := whFixCluster(t)
	whFixServiceObject(c, "webhooks", "bare")
	deploy := whFixRule([]string{"apps"}, []string{"v1"}, []string{"deployments"})
	whFixConfig(c, "validating", "guard",
		whFixService(whFixEntry("down.example.com", deploy), "webhooks", "bare"),
		whFixWith(whFixEntry("remote.example.com", deploy), map[string]any{
			"failurePolicy": "Ignore", "timeoutSeconds": int64(3),
			"clientConfig": map[string]any{"url": "https://hooks.example.com/validate"},
		}),
		whFixWithCA(whFixEntry("ca.example.com", deploy), whFixCA(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))),
	)
	out, err := run(t, c, "prod", "webhooks", "api")
	wantProblems(t, err, true)
	for _, s := range []string{
		"Release: api (namespace prod, revision 1)",
		"TYPE", "WEBHOOK", "POLICY", "TIMEOUT", "SERVICE", "READY", "CA EXPIRES", "OBJECTS", "NOTE",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("want %q in:\n%s", s, out)
		}
	}
	row := func(webhook string) []string {
		for _, l := range strings.Split(out, "\n") {
			f := strings.Fields(l)
			if len(f) > 1 && f[1] == webhook {
				if len(f) < 8 {
					t.Fatalf("short row for %s: %q", webhook, l)
				}
				return f
			}
		}
		t.Fatalf("no row for %s in:\n%s", webhook, out)
		return nil
	}
	// TYPE WEBHOOK POLICY TIMEOUT SERVICE READY CA-EXPIRES OBJECTS NOTE...
	down := row("guard/down.example.com")
	if want := []string{"validating", "guard/down.example.com", "Fail", "10s", "webhooks/bare:443", "0", "-", "1"}; !slices.Equal(down[:8], want) {
		t.Errorf("down row = %q, want prefix %q", down, want)
	}
	if !strings.Contains(strings.Join(down[8:], " "), "fails closed: no ready endpoints") {
		t.Errorf("down row note = %q", down[8:])
	}
	remote := row("guard/remote.example.com")
	if want := []string{"validating", "guard/remote.example.com", "Ignore", "3s", "https://hooks.example.com/validate", "-", "-", "1"}; !slices.Equal(remote[:8], want) {
		t.Errorf("remote row = %q, want prefix %q", remote, want)
	}
	ca := row("guard/ca.example.com")
	if want := []string{"validating", "guard/ca.example.com", "Fail", "10s", "webhooks/wh-svc:443", "1", "2026-12-01", "1"}; !slices.Equal(ca[:8], want) {
		t.Errorf("ca row = %q, want prefix %q", ca, want)
	}
}

// TestWebhooksTextServiceNotFound checks that the NOTE cell of a webhook failing closed on a missing service
// states the reason once.
func TestWebhooksTextServiceNotFound(t *testing.T) {
	t.Parallel()
	c := whFixCluster(t)
	whFixConfig(c, "validating", "guard",
		whFixService(whFixEntry("gone.example.com", whFixRule([]string{"apps"}, []string{"v1"}, []string{"deployments"})), "webhooks", "gone"))
	out, err := run(t, c, "prod", "webhooks", "api")
	wantProblems(t, err, true)
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) > 1 && f[1] == "guard/gone.example.com" {
			if len(f) < 9 {
				t.Fatalf("short row: %q", l)
			}
			if note, want := strings.Join(f[8:], " "), "fails closed: service not found"; note != want {
				t.Errorf("note = %q, want %q", note, want)
			}
			return
		}
	}
	t.Fatalf("no row for guard/gone.example.com in:\n%s", out)
}

// TestWebhooksObjectInManifestAndHook checks that an object declared both in the manifest and in a hook is
// listed and counted once.
func TestWebhooksObjectInManifestAndHook(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.extraKinds = whFixKinds
	c.release("api", "prod", 1, common.StatusDeployed, whFixManifest+"---\n"+whFixHook.Manifest, whFixHook)
	whFixServiceObject(c, "webhooks", "wh-svc")
	whFixSlice(c, "webhooks", "wh-svc-1", "wh-svc", true)
	whFixConfig(c, "validating", "guard", whFixEntry("w", whFixRule([]string{"batch"}, []string{"v1"}, []string{"jobs"})))
	res, err := whFixJSON(t, c)
	wantProblems(t, err, false)
	w := whFixMust(t, res, "w")
	if want := []string{"Job/prod/api-migrate"}; !slices.Equal(w.Objects, want) || w.ObjectCount != 1 {
		t.Errorf("objects = %v (count %d), want %v (count 1)", w.Objects, w.ObjectCount, want)
	}
}

func TestWebhooksRevision(t *testing.T) {
	t.Parallel()
	newC := func(t *testing.T) *cluster {
		c := newCluster(t)
		c.extraKinds = whFixKinds
		c.release("api", "prod", 1, common.StatusSuperseded, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: old\n")
		c.release("api", "prod", 2, common.StatusDeployed, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: api\n")
		whFixServiceObject(c, "webhooks", "wh-svc")
		whFixSlice(c, "webhooks", "wh-svc-1", "wh-svc", true)
		whFixConfig(c, "validating", "guard", whFixEntry("w", whFixRule([]string{"apps"}, []string{"v1"}, []string{"deployments"})))
		return c
	}
	tests := []struct {
		name     string
		args     []string
		revision int
		objects  []string
	}{
		{"latest by default", nil, 2, []string{"Deployment/prod/api"}},
		{"older revision", []string{"--revision", "1"}, 1, []string{"Deployment/prod/old"}},
		{"short flag", []string{"-r", "1"}, 1, []string{"Deployment/prod/old"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res, err := whFixJSON(t, newC(t), tt.args...)
			wantProblems(t, err, false)
			if res.Revision != tt.revision {
				t.Errorf("revision = %d, want %d", res.Revision, tt.revision)
			}
			if w := whFixMust(t, res, "w"); !slices.Equal(w.Objects, tt.objects) {
				t.Errorf("objects = %v, want %v", w.Objects, tt.objects)
			}
		})
	}
	t.Run("text header", func(t *testing.T) {
		t.Parallel()
		out, err := run(t, newC(t), "prod", "webhooks", "api", "-r", "1")
		wantProblems(t, err, false)
		if !strings.Contains(out, "Release: api (namespace prod, revision 1)") {
			t.Errorf("want header in:\n%s", out)
		}
	})
}

func TestWebhooksErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		react   func(*dynamicfake.FakeDynamicClient)
		wantErr string // substring; empty: any non-ErrProblems error
	}{
		{name: "negative revision", args: []string{"--revision", "-1"}, wantErr: "invalid revision -1: must not be negative"},
		{name: "validating configurations forbidden", react: whFixForbidList("validatingwebhookconfigurations")},
		{name: "mutating configurations forbidden", react: whFixForbidList("mutatingwebhookconfigurations")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := whFixCluster(t)
			whFixConfig(c, "validating", "guard", whFixEntry("w", whFixAnyRule()))
			if tt.react != nil {
				c.dynamicReactors = append(c.dynamicReactors, tt.react)
			}
			_, err := run(t, c, "prod", append([]string{"webhooks", "api"}, tt.args...)...)
			if err == nil || errors.Is(err, ErrProblems) {
				t.Fatalf("want a command error, got %v", err)
			}
			if strings.Contains(err.Error(), "unknown command") {
				t.Fatalf("command missing: %v", err)
			}
			if tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// whFixNsManifest declares a Namespace with its own labels, a Deployment in it and a kind the cluster does not know.
const whFixNsManifest = `---
apiVersion: v1
kind: Namespace
metadata:
  name: team-ns
  labels:
    team: x
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
  namespace: team-ns
---
apiVersion: example.com/v1
kind: Widget
metadata:
  name: gadget
`

// TestWebhooksReleaseNamespace checks a Namespace the release declares and kinds unknown to the cluster.
func TestWebhooksReleaseNamespace(t *testing.T) {
	t.Parallel()
	sel := func(rule map[string]any, labels map[string]any) map[string]any {
		return whFixWith(whFixEntry("w", rule), map[string]any{"namespaceSelector": map[string]any{"matchLabels": labels}})
	}
	tests := []struct {
		name  string
		entry map[string]any
		want  []string
	}{
		// team-ns is not live: its labels come from the declared Namespace; the Namespace object is matched
		// against its own manifest labels.
		{"declared namespace labels", sel(whFixAnyRule(), map[string]any{"team": "x"}),
			[]string{"Deployment/team-ns/app", "Namespace/team-ns"}},
		{"declared namespace labels do not match", sel(whFixAnyRule(), map[string]any{"team": "y"}), nil},
		{"Namespace object is cluster-scoped", whFixEntry("w", whFixWith(whFixAnyRule(), map[string]any{"scope": "Cluster"})),
			[]string{"Namespace/team-ns"}},
		// an unknown kind is namespaced, in the release namespace
		{"unknown kind", whFixEntry("w", whFixRule([]string{"example.com"}, []string{"v1"}, []string{"widgets"})),
			[]string{"Widget/prod/gadget"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.extraKinds = whFixKinds
			c.release("api", "prod", 1, common.StatusDeployed, whFixNsManifest)
			whFixServiceObject(c, "webhooks", "wh-svc")
			whFixSlice(c, "webhooks", "wh-svc-1", "wh-svc", true)
			whFixConfig(c, "validating", "guard", tt.entry)
			res, err := whFixJSON(t, c)
			wantProblems(t, err, false)
			w := whFixFind(res, "w")
			if tt.want == nil {
				if w != nil {
					t.Fatalf("webhook reported with objects %v, want not reported", w.Objects)
				}
				return
			}
			if w == nil {
				t.Fatalf("webhook not reported, want objects %v", tt.want)
			}
			if !slices.Equal(w.Objects, tt.want) {
				t.Errorf("objects = %v, want %v", w.Objects, tt.want)
			}
		})
	}
}
