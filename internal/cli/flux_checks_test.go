package cli

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"helm.sh/helm/v4/pkg/release/common"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// Tests for the checks `flux status` runs besides conditions and history (issue #56): remediation, chart sources,
// valuesFrom and dependsOn. They decode -o json into local structs so they do not depend on production types.

const sourceGroup = "source.toolkit.fluxcd.io"

var (
	helmChartInfo      = kindInfo{schema.GroupVersionKind{Group: sourceGroup, Version: "v1", Kind: "HelmChart"}, "helmcharts", true}
	helmRepositoryInfo = kindInfo{schema.GroupVersionKind{Group: sourceGroup, Version: "v1", Kind: "HelmRepository"}, "helmrepositories", true}
	ociRepositoryInfo  = kindInfo{schema.GroupVersionKind{Group: sourceGroup, Version: "v1", Kind: "OCIRepository"}, "ocirepositories", true}
	gitRepositoryInfo  = kindInfo{schema.GroupVersionKind{Group: sourceGroup, Version: "v1", Kind: "GitRepository"}, "gitrepositories", true}
	sourceKinds        = []kindInfo{helmChartInfo, helmRepositoryInfo, ociRepositoryInfo, gitRepositoryInfo}
)

type remediationJSON struct {
	InstallFailures      int    `json:"installFailures"`
	UpgradeFailures      int    `json:"upgradeFailures"`
	InstallRetries       int    `json:"installRetries"`
	UpgradeRetries       int    `json:"upgradeRetries"`
	UpgradeStrategy      string `json:"upgradeStrategy"`
	RemediateLastFailure bool   `json:"remediateLastFailure"`
	Next                 string `json:"next"`
}

type checkJSON struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Key       string `json:"key"`
	Optional  bool   `json:"optional"`
	Ready     string `json:"ready"`
	Revision  string `json:"revision"`
	OK        bool   `json:"ok"`
	Message   string `json:"message"`
}

type fluxChecksJSON struct {
	LastAttemptedRevision      string           `json:"lastAttemptedRevision"`
	LastAttemptedReleaseAction string           `json:"lastAttemptedReleaseAction"`
	Remediation                *remediationJSON `json:"remediation"`
	Sources                    []checkJSON      `json:"sources"`
	ValuesFrom                 []checkJSON      `json:"valuesFrom"`
	DependsOn                  []checkJSON      `json:"dependsOn"`
}

// fluxApp is a cluster with a Ready HelmRelease flux/podinfo whose latest release record is deployed, so only the
// checks under test can make the command report problems. Source CRDs are installed.
func fluxApp(t *testing.T, spec map[string]any, status map[string]any) *cluster {
	t.Helper()
	hr := helmRelease("flux", "podinfo", spec, cond("Ready", "True", "ReconciliationSucceeded", "Helm upgrade succeeded"))
	for k, v := range status {
		if err := unstructured.SetNestedField(hr.Object, v, "status", k); err != nil {
			t.Fatal(err)
		}
	}
	c := fluxCluster(t, hr)
	c.extraKinds = append(c.extraKinds, sourceKinds...)
	c.releaseStoredIn("flux", "podinfo", "flux", 1, common.StatusDeployed, "", nil)
	return c
}

// fluxObject builds a namespaced object; a non-nil ready adds a Ready condition with that status and message.
func fluxObject(apiVersion, kind, ns, name string, spec map[string]any, ready []string, artifactRevision string) *unstructured.Unstructured {
	status := map[string]any{}
	if ready != nil {
		status["conditions"] = []any{cond("Ready", ready[0], "Reason", ready[1])}
	}
	if artifactRevision != "" {
		status["artifact"] = map[string]any{"revision": artifactRevision}
	}
	obj := map[string]any{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"namespace": ns, "name": name},
		"status":   status,
	}
	if spec != nil {
		obj["spec"] = spec
	}
	return &unstructured.Unstructured{Object: obj}
}

func source(kind, ns, name string, spec map[string]any, ready []string, revision string) *unstructured.Unstructured {
	return fluxObject(sourceGroup+"/v1", kind, ns, name, spec, ready, revision)
}

func readyTrue() []string { return []string{"True", "stored artifact"} }

func ref(kind, name, ns string) map[string]any {
	m := map[string]any{"kind": kind, "name": name}
	if ns != "" {
		m["namespace"] = ns
	}
	return m
}

func chartTemplate(sourceRef map[string]any) map[string]any {
	return map[string]any{"spec": map[string]any{"chart": "podinfo", "sourceRef": sourceRef}}
}

func configMap(ns, name string, data, binaryData map[string]any) *unstructured.Unstructured {
	obj := map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"namespace": ns, "name": name}}
	if data != nil {
		obj["data"] = data
	}
	if binaryData != nil {
		obj["binaryData"] = binaryData
	}
	return &unstructured.Unstructured{Object: obj}
}

func secret(ns, name string, data, stringData map[string]any) *unstructured.Unstructured {
	obj := map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"namespace": ns, "name": name}}
	if data != nil {
		obj["data"] = data
	}
	if stringData != nil {
		obj["stringData"] = stringData
	}
	return &unstructured.Unstructured{Object: obj}
}

// forbidGet makes every get of resource fail with Forbidden.
func forbidGet(resource string) func(*dynamicfake.FakeDynamicClient) {
	return func(f *dynamicfake.FakeDynamicClient) {
		f.PrependReactor("get", resource, func(a clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: a.GetResource().Group, Resource: resource}, "x", errors.New("denied"))
		})
	}
}

// fluxJSON runs `flux status podinfo -o json` and decodes the result both into fluxChecksJSON and a raw map.
func fluxJSON(t *testing.T, c *cluster) (fluxChecksJSON, map[string]any, error) {
	t.Helper()
	out, err := run(t, c, "flux", "flux", "status", "podinfo", "-o", "json")
	if err != nil && !errors.Is(err, ErrProblems) {
		t.Fatalf("command error: %v", err)
	}
	var res fluxChecksJSON
	var raw map[string]any
	if jerr := json.Unmarshal([]byte(out), &res); jerr != nil {
		t.Fatalf("decode: %v\n%s", jerr, out)
	}
	if jerr := json.Unmarshal([]byte(out), &raw); jerr != nil {
		t.Fatalf("decode: %v\n%s", jerr, out)
	}
	return res, raw, err
}

func wantChecks(t *testing.T, field string, got, want []checkJSON) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d checks %+v, want %d %+v", field, len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s[%d]:\n got  %+v\n want %+v", field, i, got[i], want[i])
		}
	}
}

// --- remediation ---

func TestFluxChecksRemediation(t *testing.T) {
	t.Parallel()
	remediation := func(m map[string]any) map[string]any { return map[string]any{"remediation": m} }
	tests := []struct {
		name   string
		spec   map[string]any
		status map[string]any
		want   remediationJSON
	}{
		{"defaults, no failures", nil, nil,
			remediationJSON{UpgradeStrategy: "rollback", Next: "none"}},
		{"upgrade failures within retries",
			map[string]any{"upgrade": remediation(map[string]any{"retries": int64(3)})},
			map[string]any{"upgradeFailures": int64(2), "lastAttemptedReleaseAction": "upgrade"},
			remediationJSON{UpgradeFailures: 2, UpgradeRetries: 3, UpgradeStrategy: "rollback", RemediateLastFailure: true,
				Next: "rollback, then retry upgrade (2 of 3 retries used)"}},
		{"retries exhausted, remediateLastFailure default true",
			map[string]any{"upgrade": remediation(map[string]any{"retries": int64(3)})},
			map[string]any{"upgradeFailures": int64(4)},
			remediationJSON{UpgradeFailures: 4, UpgradeRetries: 3, UpgradeStrategy: "rollback", RemediateLastFailure: true,
				Next: "rollback, then stop (retries exhausted)"}},
		{"retries exhausted, remediateLastFailure explicit false",
			map[string]any{"upgrade": remediation(map[string]any{"retries": int64(3), "remediateLastFailure": false})},
			map[string]any{"upgradeFailures": int64(4)},
			remediationJSON{UpgradeFailures: 4, UpgradeRetries: 3, UpgradeStrategy: "rollback",
				Next: "stop (retries exhausted), release left failed"}},
		{"no retries, remediateLastFailure default false", nil,
			map[string]any{"upgradeFailures": int64(1)},
			remediationJSON{UpgradeFailures: 1, UpgradeStrategy: "rollback",
				Next: "stop (retries exhausted), release left failed"}},
		{"no retries, remediateLastFailure explicit true",
			map[string]any{"upgrade": remediation(map[string]any{"remediateLastFailure": true})},
			map[string]any{"upgradeFailures": int64(1)},
			remediationJSON{UpgradeFailures: 1, UpgradeStrategy: "rollback", RemediateLastFailure: true,
				Next: "rollback, then stop (retries exhausted)"}},
		{"unlimited retries",
			map[string]any{"upgrade": remediation(map[string]any{"retries": int64(-1)})},
			map[string]any{"upgradeFailures": int64(5)},
			remediationJSON{UpgradeFailures: 5, UpgradeRetries: -1, UpgradeStrategy: "rollback",
				Next: "rollback, then retry upgrade (unlimited retries)"}},
		{"install uses uninstall",
			map[string]any{"install": remediation(map[string]any{"retries": int64(2)})},
			map[string]any{"installFailures": int64(1), "lastAttemptedReleaseAction": "install"},
			remediationJSON{InstallFailures: 1, InstallRetries: 2, UpgradeStrategy: "rollback",
				Next: "uninstall, then retry install (1 of 2 retries used)"}},
		{"install exhausted, remediateLastFailure default false even with retries",
			map[string]any{"install": remediation(map[string]any{"retries": int64(1)})},
			map[string]any{"installFailures": int64(2), "lastAttemptedReleaseAction": "install"},
			remediationJSON{InstallFailures: 2, InstallRetries: 1, UpgradeStrategy: "rollback",
				Next: "stop (retries exhausted), release left failed"}},
		{"install exhausted, remediateLastFailure explicit true",
			map[string]any{"install": remediation(map[string]any{"retries": int64(1), "remediateLastFailure": true})},
			map[string]any{"installFailures": int64(2), "lastAttemptedReleaseAction": "install"},
			remediationJSON{InstallFailures: 2, InstallRetries: 1, UpgradeStrategy: "rollback", RemediateLastFailure: true,
				Next: "uninstall, then stop (retries exhausted)"}},
		{"upgrade RetryOnFailure",
			map[string]any{"upgrade": map[string]any{"strategy": map[string]any{"name": "RetryOnFailure"},
				"remediation": map[string]any{"retries": int64(3)}}},
			map[string]any{"upgradeFailures": int64(5), "lastAttemptedReleaseAction": "upgrade"},
			remediationJSON{UpgradeFailures: 5, UpgradeRetries: 3, UpgradeStrategy: "rollback", RemediateLastFailure: true,
				Next: "retry upgrade without remediation (RetryOnFailure)"}},
		{"install RetryOnFailure",
			map[string]any{"install": map[string]any{"strategy": map[string]any{"name": "RetryOnFailure"}}},
			map[string]any{"installFailures": int64(1), "lastAttemptedReleaseAction": "install"},
			remediationJSON{InstallFailures: 1, UpgradeStrategy: "rollback",
				Next: "retry install without remediation (RetryOnFailure)"}},
		{"RetryOnFailure without failures",
			map[string]any{"upgrade": map[string]any{"strategy": map[string]any{"name": "RetryOnFailure"}}},
			nil,
			remediationJSON{UpgradeStrategy: "rollback", Next: "none"}},
		{"RetryOnFailure of the other action is ignored",
			map[string]any{"install": map[string]any{"strategy": map[string]any{"name": "RetryOnFailure"}}},
			map[string]any{"upgradeFailures": int64(1)},
			remediationJSON{UpgradeFailures: 1, UpgradeStrategy: "rollback",
				Next: "stop (retries exhausted), release left failed"}},
		{"install exhausted uses the install block's remediateLastFailure",
			map[string]any{
				"install": remediation(map[string]any{"retries": int64(2), "remediateLastFailure": false}),
				"upgrade": remediation(map[string]any{"retries": int64(5), "remediateLastFailure": true}),
			},
			map[string]any{"installFailures": int64(3), "upgradeFailures": int64(1), "lastAttemptedReleaseAction": "install"},
			remediationJSON{InstallFailures: 3, UpgradeFailures: 1, InstallRetries: 2, UpgradeRetries: 5, UpgradeStrategy: "rollback",
				Next: "stop (retries exhausted), release left failed"}},
		{"upgrade strategy uninstall",
			map[string]any{"upgrade": remediation(map[string]any{"retries": int64(1), "strategy": "uninstall"})},
			map[string]any{"upgradeFailures": int64(1)},
			remediationJSON{UpgradeFailures: 1, UpgradeRetries: 1, UpgradeStrategy: "uninstall", RemediateLastFailure: true,
				Next: "uninstall, then retry upgrade (1 of 1 retries used)"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res, _, err := fluxJSON(t, fluxApp(t, tt.spec, tt.status))
			wantProblems(t, err, false)
			if res.Remediation == nil {
				t.Fatal("remediation missing from JSON")
			}
			if *res.Remediation != tt.want {
				t.Errorf("remediation:\n got  %+v\n want %+v", *res.Remediation, tt.want)
			}
		})
	}
}

func TestFluxChecksLastAttemptJSON(t *testing.T) {
	t.Parallel()
	c := fluxApp(t, nil, map[string]any{"lastAttemptedRevision": "6.5.0", "lastAttemptedReleaseAction": "upgrade"})
	res, _, err := fluxJSON(t, c)
	wantProblems(t, err, false)
	if res.LastAttemptedRevision != "6.5.0" || res.LastAttemptedReleaseAction != "upgrade" {
		t.Errorf("got %q, %q", res.LastAttemptedRevision, res.LastAttemptedReleaseAction)
	}

	_, raw, err := fluxJSON(t, fluxApp(t, nil, nil))
	wantProblems(t, err, false)
	for _, k := range []string{"lastAttemptedRevision", "lastAttemptedReleaseAction"} {
		if _, ok := raw[k]; ok {
			t.Errorf("%s should be omitted when empty", k)
		}
	}
}

func TestFluxChecksRemediationText(t *testing.T) {
	t.Parallel()
	c := fluxApp(t,
		map[string]any{"upgrade": map[string]any{"remediation": map[string]any{"retries": int64(3)}}},
		map[string]any{"upgradeFailures": int64(2), "lastAttemptedRevision": "6.5.0", "lastAttemptedReleaseAction": "upgrade"})
	out, err := run(t, c, "flux", "flux", "status", "podinfo")
	wantProblems(t, err, false)
	lines := []string{
		"Last attempt:      upgrade 6.5.0\n",
		"Remediation:       upgrade failures 2/3, install failures 0/0, strategy rollback, remediateLastFailure true\n",
		"Next:              rollback, then retry upgrade (2 of 3 retries used)\n",
	}
	for _, l := range lines {
		if !strings.Contains(out, l) {
			t.Errorf("want line %q in:\n%s", l, out)
		}
	}
	conds, rem, hist := strings.Index(out, "TYPE "), strings.Index(out, "Remediation:"), strings.Index(out, "REVISION  UPDATED")
	if conds < 0 || rem < 0 || hist < 0 || conds >= rem || rem >= hist {
		t.Errorf("remediation must come after the conditions and before the history:\n%s", out)
	}
}

func TestFluxChecksRemediationTextNoAttemptUnlimited(t *testing.T) {
	t.Parallel()
	c := fluxApp(t, map[string]any{"upgrade": map[string]any{"remediation": map[string]any{"retries": int64(-1)}}},
		map[string]any{"upgradeFailures": int64(5)})
	out, err := run(t, c, "flux", "flux", "status", "podinfo")
	wantProblems(t, err, false)
	if strings.Contains(out, "Last attempt:") {
		t.Errorf("Last attempt line must be omitted without attempt fields:\n%s", out)
	}
	for _, l := range []string{
		"Remediation:       upgrade failures 5/-1, install failures 0/0, strategy rollback, remediateLastFailure false\n",
		"Next:              rollback, then retry upgrade (unlimited retries)\n",
	} {
		if !strings.Contains(out, l) {
			t.Errorf("want line %q in:\n%s", l, out)
		}
	}
}

// --- sources ---

func TestFluxChecksSources(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		spec         map[string]any
		status       map[string]any
		omitKinds    []string // source CRDs not installed
		objects      []*unstructured.Unstructured
		reactors     []func(*dynamicfake.FakeDynamicClient)
		want         []checkJSON
		wantProblems bool
	}{
		{
			name:   "chart with status.helmChart",
			spec:   map[string]any{"chart": chartTemplate(ref("HelmRepository", "podinfo", ""))},
			status: map[string]any{"helmChart": "flux-system/flux-podinfo"},
			objects: []*unstructured.Unstructured{
				source("HelmChart", "flux-system", "flux-podinfo", map[string]any{"sourceRef": ref("HelmRepository", "podinfo", "")}, readyTrue(), "6.5.0"),
				source("HelmRepository", "flux-system", "podinfo", nil, readyTrue(), "sha256:abc"),
			},
			want: []checkJSON{
				{Kind: "HelmChart", Namespace: "flux-system", Name: "flux-podinfo", Ready: "True", Revision: "6.5.0", OK: true},
				{Kind: "HelmRepository", Namespace: "flux-system", Name: "podinfo", Ready: "True", Revision: "sha256:abc", OK: true},
			},
		},
		{
			name:   "status.helmChart Kind/ns/name is the only entry",
			spec:   map[string]any{"chart": chartTemplate(ref("OCIRepository", "podinfo", ""))},
			status: map[string]any{"helmChart": "OCIRepository/flux/flux-podinfo"},
			objects: []*unstructured.Unstructured{
				source("OCIRepository", "flux", "flux-podinfo", nil, readyTrue(), "6.5.0@sha256:def"),
				source("OCIRepository", "flux", "podinfo", nil, readyTrue(), ""),
			},
			want: []checkJSON{
				{Kind: "OCIRepository", Namespace: "flux", Name: "flux-podinfo", Ready: "True", Revision: "6.5.0@sha256:def", OK: true},
			},
		},
		{
			name: "chart without status.helmChart uses sourceRef namespace and <hrNs>-<hrName>",
			spec: map[string]any{"chart": chartTemplate(ref("HelmRepository", "podinfo", "flux-system"))},
			objects: []*unstructured.Unstructured{
				source("HelmChart", "flux-system", "flux-podinfo", map[string]any{"sourceRef": ref("HelmRepository", "podinfo", "")}, readyTrue(), "6.5.0"),
				source("HelmRepository", "flux-system", "podinfo", nil, readyTrue(), ""),
			},
			want: []checkJSON{
				{Kind: "HelmChart", Namespace: "flux-system", Name: "flux-podinfo", Ready: "True", Revision: "6.5.0", OK: true},
				{Kind: "HelmRepository", Namespace: "flux-system", Name: "podinfo", Ready: "True", OK: true},
			},
		},
		{
			name: "chart without status.helmChart or sourceRef namespace uses the HelmRelease namespace",
			spec: map[string]any{"chart": chartTemplate(ref("HelmRepository", "podinfo", ""))},
			objects: []*unstructured.Unstructured{
				source("HelmChart", "flux", "flux-podinfo", map[string]any{"sourceRef": ref("HelmRepository", "podinfo", "")}, readyTrue(), ""),
				source("HelmRepository", "flux", "podinfo", nil, readyTrue(), ""),
			},
			want: []checkJSON{
				{Kind: "HelmChart", Namespace: "flux", Name: "flux-podinfo", Ready: "True", OK: true},
				{Kind: "HelmRepository", Namespace: "flux", Name: "podinfo", Ready: "True", OK: true},
			},
		},
		{
			name: "chartRef OCIRepository in the HelmRelease namespace",
			spec: map[string]any{"chartRef": ref("OCIRepository", "podinfo", "")},
			objects: []*unstructured.Unstructured{
				source("OCIRepository", "flux", "podinfo", nil, readyTrue(), "6.5.0@sha256:def"),
			},
			want: []checkJSON{
				{Kind: "OCIRepository", Namespace: "flux", Name: "podinfo", Ready: "True", Revision: "6.5.0@sha256:def", OK: true},
			},
		},
		{
			name: "chartRef HelmChart follows its sourceRef",
			spec: map[string]any{"chartRef": ref("HelmChart", "mychart", "flux-system")},
			objects: []*unstructured.Unstructured{
				source("HelmChart", "flux-system", "mychart", map[string]any{"sourceRef": ref("GitRepository", "repo", "")}, readyTrue(), ""),
				source("GitRepository", "flux-system", "repo", nil, readyTrue(), "main@sha1:123"),
			},
			want: []checkJSON{
				{Kind: "HelmChart", Namespace: "flux-system", Name: "mychart", Ready: "True", OK: true},
				{Kind: "GitRepository", Namespace: "flux-system", Name: "repo", Ready: "True", Revision: "main@sha1:123", OK: true},
			},
		},
		{
			name:   "HelmChart not found falls back to spec.chart.spec.sourceRef",
			spec:   map[string]any{"chart": chartTemplate(ref("HelmRepository", "podinfo", "repos"))},
			status: map[string]any{"helmChart": "flux-system/flux-podinfo"},
			objects: []*unstructured.Unstructured{
				source("HelmRepository", "repos", "podinfo", nil, readyTrue(), ""),
			},
			want: []checkJSON{
				{Kind: "HelmChart", Namespace: "flux-system", Name: "flux-podinfo", Message: "not found"},
				{Kind: "HelmRepository", Namespace: "repos", Name: "podinfo", Ready: "True", OK: true},
			},
			wantProblems: true,
		},
		{
			name: "source not ready",
			spec: map[string]any{"chartRef": ref("HelmChart", "mychart", "flux-system")},
			objects: []*unstructured.Unstructured{
				source("HelmChart", "flux-system", "mychart", map[string]any{"sourceRef": ref("HelmRepository", "podinfo", "")}, readyTrue(), "6.5.0"),
				source("HelmRepository", "flux-system", "podinfo", nil, []string{"False", "failed to fetch index"}, ""),
			},
			want: []checkJSON{
				{Kind: "HelmChart", Namespace: "flux-system", Name: "mychart", Ready: "True", Revision: "6.5.0", OK: true},
				{Kind: "HelmRepository", Namespace: "flux-system", Name: "podinfo", Ready: "False", Message: "failed to fetch index"},
			},
			wantProblems: true,
		},
		{
			name: "source without Ready condition",
			spec: map[string]any{"chartRef": ref("OCIRepository", "podinfo", "")},
			objects: []*unstructured.Unstructured{
				source("OCIRepository", "flux", "podinfo", nil, nil, ""),
			},
			want: []checkJSON{
				{Kind: "OCIRepository", Namespace: "flux", Name: "podinfo", Message: "no Ready condition"},
			},
			wantProblems: true,
		},
		{
			name:      "source CRD not installed",
			spec:      map[string]any{"chartRef": ref("HelmChart", "mychart", "flux-system")},
			omitKinds: []string{"HelmRepository"},
			objects: []*unstructured.Unstructured{
				source("HelmChart", "flux-system", "mychart", map[string]any{"sourceRef": ref("HelmRepository", "podinfo", "")}, readyTrue(), ""),
			},
			want: []checkJSON{
				{Kind: "HelmChart", Namespace: "flux-system", Name: "mychart", Ready: "True", OK: true},
				{Kind: "HelmRepository", Namespace: "flux-system", Name: "podinfo", Message: "CRD not installed"},
			},
			wantProblems: true,
		},
		{
			name: "OCI HelmRepository without Ready condition",
			spec: map[string]any{"chartRef": ref("HelmChart", "mychart", "flux-system")},
			objects: []*unstructured.Unstructured{
				source("HelmChart", "flux-system", "mychart", map[string]any{"sourceRef": ref("HelmRepository", "podinfo", "")}, readyTrue(), ""),
				source("HelmRepository", "flux-system", "podinfo", map[string]any{"type": "oci", "url": "oci://ghcr.io/stefanprodan/charts"}, nil, ""),
			},
			want: []checkJSON{
				{Kind: "HelmChart", Namespace: "flux-system", Name: "mychart", Ready: "True", OK: true},
				{Kind: "HelmRepository", Namespace: "flux-system", Name: "podinfo", OK: true, Message: "OCI HelmRepository, not reconciled by Flux"},
			},
		},
		{
			name: "forbidden",
			spec: map[string]any{"chartRef": ref("HelmChart", "mychart", "flux-system")},
			objects: []*unstructured.Unstructured{
				source("HelmChart", "flux-system", "mychart", map[string]any{"sourceRef": ref("HelmRepository", "podinfo", "")}, readyTrue(), ""),
				source("HelmRepository", "flux-system", "podinfo", nil, readyTrue(), ""),
			},
			reactors: []func(*dynamicfake.FakeDynamicClient){forbidGet("helmrepositories")},
			want: []checkJSON{
				{Kind: "HelmChart", Namespace: "flux-system", Name: "mychart", Ready: "True", OK: true},
				{Kind: "HelmRepository", Namespace: "flux-system", Name: "podinfo", Message: "cannot check: forbidden"},
			},
			wantProblems: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := fluxApp(t, tt.spec, tt.status)
			for _, k := range tt.omitKinds {
				for i, ki := range c.extraKinds {
					if ki.gvk.Kind == k {
						c.extraKinds = append(c.extraKinds[:i:i], c.extraKinds[i+1:]...)
						break
					}
				}
			}
			for _, o := range tt.objects {
				c.live = append(c.live, o)
			}
			c.dynamicReactors = tt.reactors
			res, _, err := fluxJSON(t, c)
			wantProblems(t, err, tt.wantProblems)
			wantChecks(t, "sources", res.Sources, tt.want)
		})
	}
}

func TestFluxChecksSourcesText(t *testing.T) {
	t.Parallel()
	c := fluxApp(t, map[string]any{"chart": chartTemplate(ref("HelmRepository", "podinfo", ""))},
		map[string]any{"helmChart": "flux-system/flux-podinfo"})
	c.live = append(c.live,
		source("HelmChart", "flux-system", "flux-podinfo", map[string]any{"sourceRef": ref("HelmRepository", "podinfo", "")}, readyTrue(), "6.5.0"),
		source("HelmRepository", "flux-system", "podinfo", nil, []string{"False", "failed to fetch index"}, ""))
	out, err := run(t, c, "flux", "flux", "status", "podinfo")
	wantProblems(t, err, true)
	for _, s := range []string{"SOURCE", "READY", "REVISION", "MESSAGE",
		"HelmChart flux-system/flux-podinfo", "HelmRepository flux-system/podinfo", "failed to fetch index"} {
		if !strings.Contains(out, s) {
			t.Errorf("want %q in:\n%s", s, out)
		}
	}
	src, hist := strings.Index(out, "SOURCE "), strings.Index(out, "REVISION  UPDATED")
	if src < 0 || hist < 0 || src > hist {
		t.Errorf("sources table must come before the history:\n%s", out)
	}
	if strings.Contains(out, "VALUES FROM") || strings.Contains(out, "DEPENDS ON") {
		t.Errorf("empty tables must be omitted:\n%s", out)
	}
}

// --- valuesFrom ---

func valuesFrom(kind, name, key string, optional bool) map[string]any {
	m := map[string]any{"kind": kind, "name": name}
	if key != "" {
		m["valuesKey"] = key
	}
	if optional {
		m["optional"] = true
	}
	return m
}

func TestFluxChecksValuesFrom(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		ref          map[string]any
		objects      []*unstructured.Unstructured
		reactors     []func(*dynamicfake.FakeDynamicClient)
		want         checkJSON
		wantProblems bool
	}{
		{"ConfigMap data", valuesFrom("ConfigMap", "vals", "", false),
			[]*unstructured.Unstructured{configMap("flux", "vals", map[string]any{"values.yaml": "a: 1"}, nil)}, nil,
			checkJSON{Kind: "ConfigMap", Namespace: "flux", Name: "vals", Key: "values.yaml", OK: true}, false},
		{"ConfigMap binaryData", valuesFrom("ConfigMap", "vals", "", false),
			[]*unstructured.Unstructured{configMap("flux", "vals", nil, map[string]any{"values.yaml": b64("a: 1")})}, nil,
			checkJSON{Kind: "ConfigMap", Namespace: "flux", Name: "vals", Key: "values.yaml", OK: true}, false},
		{"Secret data", valuesFrom("Secret", "creds", "", false),
			[]*unstructured.Unstructured{secret("flux", "creds", map[string]any{"values.yaml": b64("a: 1")}, nil)}, nil,
			checkJSON{Kind: "Secret", Namespace: "flux", Name: "creds", Key: "values.yaml", OK: true}, false},
		{"Secret stringData", valuesFrom("Secret", "creds", "", false),
			[]*unstructured.Unstructured{secret("flux", "creds", nil, map[string]any{"values.yaml": "a: 1"})}, nil,
			checkJSON{Kind: "Secret", Namespace: "flux", Name: "creds", Key: "values.yaml", OK: true}, false},
		{"custom valuesKey", valuesFrom("ConfigMap", "vals", "custom.yaml", false),
			[]*unstructured.Unstructured{configMap("flux", "vals", map[string]any{"custom.yaml": "a: 1"}, nil)}, nil,
			checkJSON{Kind: "ConfigMap", Namespace: "flux", Name: "vals", Key: "custom.yaml", OK: true}, false},
		{"not found", valuesFrom("Secret", "creds", "", false), nil, nil,
			checkJSON{Kind: "Secret", Namespace: "flux", Name: "creds", Key: "values.yaml", Message: "not found"}, true},
		{"not found optional", valuesFrom("Secret", "creds", "", true), nil, nil,
			checkJSON{Kind: "Secret", Namespace: "flux", Name: "creds", Key: "values.yaml", Optional: true, OK: true, Message: "not found (optional)"}, false},
		{"key missing", valuesFrom("ConfigMap", "vals", "custom.yaml", false),
			[]*unstructured.Unstructured{configMap("flux", "vals", map[string]any{"values.yaml": "a: 1"}, nil)}, nil,
			checkJSON{Kind: "ConfigMap", Namespace: "flux", Name: "vals", Key: "custom.yaml", Message: `key "custom.yaml" not found`}, true},
		{"key missing optional", valuesFrom("ConfigMap", "vals", "", true),
			[]*unstructured.Unstructured{configMap("flux", "vals", map[string]any{"other.yaml": "a: 1"}, nil)}, nil,
			checkJSON{Kind: "ConfigMap", Namespace: "flux", Name: "vals", Key: "values.yaml", Optional: true, OK: true, Message: `key "values.yaml" not found (optional)`}, false},
		{"forbidden", valuesFrom("Secret", "creds", "", false),
			[]*unstructured.Unstructured{secret("flux", "creds", nil, map[string]any{"values.yaml": "a: 1"})},
			[]func(*dynamicfake.FakeDynamicClient){forbidGet("secrets")},
			checkJSON{Kind: "Secret", Namespace: "flux", Name: "creds", Key: "values.yaml", Message: "cannot check: forbidden"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := fluxApp(t, map[string]any{"valuesFrom": []any{tt.ref}}, nil)
			for _, o := range tt.objects {
				c.live = append(c.live, o)
			}
			c.dynamicReactors = tt.reactors
			res, _, err := fluxJSON(t, c)
			wantProblems(t, err, tt.wantProblems)
			wantChecks(t, "valuesFrom", res.ValuesFrom, []checkJSON{tt.want})
		})
	}
}

func TestFluxChecksValuesFromText(t *testing.T) {
	t.Parallel()
	c := fluxApp(t, map[string]any{"valuesFrom": []any{
		valuesFrom("ConfigMap", "podinfo-values", "", false),
		valuesFrom("Secret", "podinfo-secret", "", false),
		valuesFrom("ConfigMap", "other", "", false),
	}}, nil)
	c.live = append(c.live,
		configMap("flux", "podinfo-values", map[string]any{"values.yaml": "a: 1"}, nil),
		// present but cannot be read: failed, not missing
		secret("flux", "podinfo-secret", map[string]any{"values.yaml": b64("a: 1")}, nil))
	c.dynamicReactors = []func(*dynamicfake.FakeDynamicClient){forbidGet("secrets")}
	out, err := run(t, c, "flux", "flux", "status", "podinfo")
	wantProblems(t, err, true)
	for _, s := range []string{"VALUES FROM", "KEY", "STATUS",
		"ConfigMap flux/podinfo-values", "ConfigMap flux/other", "Secret flux/podinfo-secret", "cannot check: forbidden"} {
		if !strings.Contains(out, s) {
			t.Errorf("want %q in:\n%s", s, out)
		}
	}
	rowStatus := func(prefix string) string {
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, prefix) {
				f := strings.Fields(strings.TrimPrefix(l, prefix))
				if len(f) >= 2 {
					return f[1] // KEY, then STATUS
				}
			}
		}
		return ""
	}
	for prefix, want := range map[string]string{
		"ConfigMap flux/podinfo-values": "ok",
		"ConfigMap flux/other":          "missing",
		"Secret flux/podinfo-secret":    "failed",
	} {
		if got := rowStatus(prefix); got != want {
			t.Errorf("%s: STATUS %q, want %q\n%s", prefix, got, want, out)
		}
	}
	if strings.Contains(out, "SOURCE ") || strings.Contains(out, "DEPENDS ON") {
		t.Errorf("empty tables must be omitted:\n%s", out)
	}
}

func TestFluxChecksValuesFromNeverPrintsValues(t *testing.T) {
	t.Parallel()
	const secretValue = "password: s3cr3t-Value-9f2c"
	for _, format := range []string{"", "json", "yaml"} {
		t.Run("output="+format, func(t *testing.T) {
			t.Parallel()
			c := fluxApp(t, map[string]any{"valuesFrom": []any{
				valuesFrom("Secret", "data", "", false),
				valuesFrom("Secret", "string", "", false),
				valuesFrom("ConfigMap", "cm", "", false),
			}}, nil)
			c.live = append(c.live,
				secret("flux", "data", map[string]any{"values.yaml": b64(secretValue)}, nil),
				secret("flux", "string", nil, map[string]any{"values.yaml": secretValue}),
				configMap("flux", "cm", map[string]any{"values.yaml": secretValue}, nil))
			args := []string{"flux", "status", "podinfo"}
			if format != "" {
				args = append(args, "-o", format)
			}
			out, err := run(t, c, "flux", args...)
			wantProblems(t, err, false)
			if !strings.Contains(out, "data") {
				t.Fatalf("valuesFrom checks missing from output:\n%s", out)
			}
			for _, leak := range []string{"s3cr3t-Value-9f2c", b64(secretValue)} {
				if strings.Contains(out, leak) {
					t.Errorf("output leaks value %q:\n%s", leak, out)
				}
			}
		})
	}
}

// --- dependsOn ---

func dep(name, ns string) map[string]any {
	m := map[string]any{"name": name}
	if ns != "" {
		m["namespace"] = ns
	}
	return m
}

func dependsOn(deps ...map[string]any) map[string]any {
	items := make([]any, len(deps))
	for i, d := range deps {
		items[i] = d
	}
	return map[string]any{"dependsOn": items}
}

func readyHR(ns, name string, spec map[string]any) *unstructured.Unstructured {
	return helmRelease(ns, name, spec, cond("Ready", "True", "ReconciliationSucceeded", "Helm install succeeded"))
}

func TestFluxChecksDependsOn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		spec         map[string]any
		objects      []*unstructured.Unstructured
		want         []checkJSON
		wantProblems bool
	}{
		{"ready dependency in the HelmRelease namespace", dependsOn(dep("redis", "")),
			[]*unstructured.Unstructured{readyHR("flux", "redis", nil)},
			[]checkJSON{{Namespace: "flux", Name: "redis", Ready: "True", OK: true}}, false},
		{"explicit namespace", dependsOn(dep("redis", "db")),
			[]*unstructured.Unstructured{readyHR("db", "redis", nil)},
			[]checkJSON{{Namespace: "db", Name: "redis", Ready: "True", OK: true}}, false},
		{"not ready", dependsOn(dep("redis", "")),
			[]*unstructured.Unstructured{helmRelease("flux", "redis", nil, cond("Ready", "False", "InstallFailed", "install retries exhausted"))},
			[]checkJSON{{Namespace: "flux", Name: "redis", Ready: "False", Message: "install retries exhausted"}}, true},
		{"no Ready condition", dependsOn(dep("redis", "")),
			[]*unstructured.Unstructured{helmRelease("flux", "redis", nil)},
			[]checkJSON{{Namespace: "flux", Name: "redis", Message: "no Ready condition"}}, true},
		{"missing", dependsOn(dep("redis", "")), nil,
			[]checkJSON{{Namespace: "flux", Name: "redis", Message: "not found"}}, true},
		{"chain without cycle", dependsOn(dep("b", "")),
			[]*unstructured.Unstructured{readyHR("flux", "b", dependsOn(dep("c", ""))), readyHR("flux", "c", nil)},
			[]checkJSON{{Namespace: "flux", Name: "b", Ready: "True", OK: true}}, false},
		{"cycle", dependsOn(dep("b", "")),
			[]*unstructured.Unstructured{readyHR("flux", "b", dependsOn(dep("podinfo", "")))},
			[]checkJSON{{Namespace: "flux", Name: "b", Ready: "True", Message: "dependency cycle: flux/podinfo -> flux/b -> flux/podinfo"}}, true},
		{"cycle across namespaces", dependsOn(dep("b", "db")),
			[]*unstructured.Unstructured{readyHR("db", "b", dependsOn(dep("podinfo", "flux")))},
			[]checkJSON{{Namespace: "db", Name: "b", Ready: "True", Message: "dependency cycle: flux/podinfo -> db/b -> flux/podinfo"}}, true},
		{"self dependency", dependsOn(dep("podinfo", "")), nil,
			[]checkJSON{{Namespace: "flux", Name: "podinfo", Ready: "True", Message: "dependency cycle: flux/podinfo -> flux/podinfo"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := fluxApp(t, tt.spec, nil)
			for _, o := range tt.objects {
				c.live = append(c.live, o)
			}
			res, _, err := fluxJSON(t, c)
			wantProblems(t, err, tt.wantProblems)
			got := append([]checkJSON(nil), res.DependsOn...)
			for i := range got {
				got[i].Kind = "" // the spec does not fix the kind of a dependsOn check
			}
			wantChecks(t, "dependsOn", got, tt.want)
		})
	}
}

func TestFluxChecksDependsOnText(t *testing.T) {
	t.Parallel()
	c := fluxApp(t, dependsOn(dep("redis", ""), dep("db", "")), nil)
	c.live = append(c.live,
		helmRelease("flux", "redis", nil, cond("Ready", "False", "InstallFailed", "install retries exhausted")),
		readyHR("flux", "db", nil))
	out, err := run(t, c, "flux", "flux", "status", "podinfo")
	wantProblems(t, err, true)
	for _, s := range []string{"DEPENDS ON", "flux/redis", "flux/db", "install retries exhausted"} {
		if !strings.Contains(out, s) {
			t.Errorf("want %q in:\n%s", s, out)
		}
	}
	if strings.Contains(out, "SOURCE ") || strings.Contains(out, "VALUES FROM") {
		t.Errorf("empty tables must be omitted:\n%s", out)
	}
}

// --- shape and exit code ---

func TestFluxChecksEmptyListsJSON(t *testing.T) {
	t.Parallel()
	_, raw, err := fluxJSON(t, fluxApp(t, nil, nil))
	wantProblems(t, err, false)
	for _, k := range []string{"sources", "valuesFrom", "dependsOn"} {
		v, ok := raw[k]
		if !ok {
			t.Errorf("%s missing from JSON", k)
			continue
		}
		if l, isList := v.([]any); !isList || len(l) != 0 {
			t.Errorf("%s = %#v, want []", k, v)
		}
	}
	if _, ok := raw["remediation"]; !ok {
		t.Error("remediation missing from JSON")
	}
}

func TestFluxChecksEmptyListsText(t *testing.T) {
	t.Parallel()
	out, err := run(t, fluxApp(t, nil, nil), "flux", "flux", "status", "podinfo")
	wantProblems(t, err, false)
	for _, h := range []string{"SOURCE ", "VALUES FROM", "DEPENDS ON"} {
		if strings.Contains(out, h) {
			t.Errorf("header %q must be omitted when its list is empty:\n%s", h, out)
		}
	}
	if !strings.Contains(out, "Next:              none\n") {
		t.Errorf("want remediation lines:\n%s", out)
	}
}

func TestFluxChecksAllHealthy(t *testing.T) {
	t.Parallel()
	c := fluxApp(t, map[string]any{
		"chart":      chartTemplate(ref("HelmRepository", "podinfo", "flux-system")),
		"valuesFrom": []any{valuesFrom("ConfigMap", "vals", "", false), valuesFrom("Secret", "opt", "", true)},
		"dependsOn":  []any{dep("redis", "")},
	}, map[string]any{"helmChart": "flux-system/flux-podinfo"})
	c.live = append(c.live,
		source("HelmChart", "flux-system", "flux-podinfo", map[string]any{"sourceRef": ref("HelmRepository", "podinfo", "")}, readyTrue(), "6.5.0"),
		source("HelmRepository", "flux-system", "podinfo", nil, readyTrue(), "sha256:abc"),
		configMap("flux", "vals", map[string]any{"values.yaml": "a: 1"}, nil),
		readyHR("flux", "redis", nil))
	res, _, err := fluxJSON(t, c)
	wantProblems(t, err, false)
	if len(res.Sources) != 2 || len(res.ValuesFrom) != 2 || len(res.DependsOn) != 1 {
		t.Fatalf("want 2 sources, 2 valuesFrom, 1 dependsOn; got %+v", res)
	}
	for _, list := range [][]checkJSON{res.Sources, res.ValuesFrom, res.DependsOn} {
		for _, ch := range list {
			if !ch.OK {
				t.Errorf("check not ok: %+v", ch)
			}
		}
	}
}
