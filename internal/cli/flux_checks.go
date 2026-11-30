package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const (
	fluxSourceGroup = "source.toolkit.fluxcd.io"

	msgCRDNotInstalled = "CRD not installed"
	msgNotFound        = "not found"
	msgForbidden       = "cannot check: forbidden"
	msgNoReady         = "no Ready condition"
)

// fluxCheck is the outcome of looking at one object a HelmRelease depends on.
type fluxCheck struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Key       string `json:"key,omitempty"`
	Optional  bool   `json:"optional,omitempty"`
	Ready     string `json:"ready,omitempty"`
	Revision  string `json:"revision,omitempty"`
	OK        bool   `json:"ok"`
	Message   string `json:"message,omitempty"`
	// missing marks a valuesFrom object or key that does not exist, as opposed to one that could not be checked.
	missing bool
}

type fluxRemediation struct {
	InstallFailures      int    `json:"installFailures"`
	UpgradeFailures      int    `json:"upgradeFailures"`
	InstallRetries       int    `json:"installRetries"`
	UpgradeRetries       int    `json:"upgradeRetries"`
	UpgradeStrategy      string `json:"upgradeStrategy"`
	RemediateLastFailure bool   `json:"remediateLastFailure"`
	Next                 string `json:"next"`
}

type objRef struct{ namespace, name string }

func (r objRef) String() string { return r.namespace + "/" + r.name }

type fetched struct {
	obj *unstructured.Unstructured
	msg string
}

// fluxChecker reads the objects a HelmRelease refers to. It only ever issues get calls, and
// resolves kinds by group and kind so it works with whichever API version the cluster serves.
type fluxChecker struct {
	dyn    dynamic.Interface
	mapper meta.RESTMapper
	ns     string // namespace of the HelmRelease; the default for every reference
	cache  map[string]fetched
}

// get returns the object, or nil with a message when it cannot be read for a reason the user can act on.
func (k *fluxChecker) get(ctx context.Context, gk schema.GroupKind, ns, name string) (*unstructured.Unstructured, string, error) {
	key := gk.String() + "/" + ns + "/" + name
	if f, ok := k.cache[key]; ok {
		return f.obj, f.msg, nil
	}
	var versions []string
	if gk.Group == "" {
		// The core group has had a single version forever, and discovery has no "preferred version" to offer for it.
		versions = []string{"v1"}
	}
	mapping, err := k.mapper.RESTMapping(gk, versions...)
	var f fetched
	if err == nil {
		f.obj, err = k.dyn.Resource(mapping.Resource).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	}
	switch {
	case meta.IsNoMatchError(err):
		f.msg = msgCRDNotInstalled
	case apierrors.IsNotFound(err):
		f.obj, f.msg = nil, msgNotFound
	case apierrors.IsForbidden(err):
		f.obj, f.msg = nil, msgForbidden
	case err != nil:
		return nil, "", err
	}
	k.cache[key] = f
	return f.obj, f.msg, nil
}

// readyCheck checks that an object exists and is Ready. The object is returned for callers that follow it further.
func (k *fluxChecker) readyCheck(ctx context.Context, gk schema.GroupKind, ns, name string) (fluxCheck, *unstructured.Unstructured, error) {
	c := fluxCheck{Kind: gk.Kind, Namespace: ns, Name: name}
	obj, msg, err := k.get(ctx, gk, ns, name)
	if err != nil {
		return c, nil, err
	}
	if obj == nil {
		c.Message = msg
		return c, nil, nil
	}
	var readyMsg string
	hasReady := false
	for _, cd := range fluxConditions(obj) {
		if cd.Type == "Ready" {
			c.Ready, readyMsg, hasReady = cd.Status, cd.Message, true
		}
	}
	c.Revision, _, _ = unstructured.NestedString(obj.Object, "status", "artifact", "revision")
	repoType, _, _ := unstructured.NestedString(obj.Object, "spec", "type")
	switch {
	case c.Ready == "True":
		c.OK = true
	case !hasReady && gk.Kind == "HelmRepository" && repoType == "oci":
		// Flux does not reconcile OCI HelmRepositories, so a missing Ready condition is normal for them.
		c.OK, c.Message = true, "OCI HelmRepository, not reconciled by Flux"
	case !hasReady:
		c.Message = msgNoReady
	default:
		c.Message = readyMsg
	}
	return c, obj, nil
}

// fill adds everything flux status reports besides conditions and history.
func (k *fluxChecker) fill(ctx context.Context, hr *unstructured.Unstructured, res *fluxStatusResult) error {
	res.LastAttemptedRevision, _, _ = unstructured.NestedString(hr.Object, "status", "lastAttemptedRevision")
	res.LastAttemptedReleaseAction, _, _ = unstructured.NestedString(hr.Object, "status", "lastAttemptedReleaseAction")
	res.Remediation = remediationOf(hr, res.LastAttemptedReleaseAction)
	var err error
	if res.Sources, err = k.sources(ctx, hr); err != nil {
		return err
	}
	if res.ValuesFrom, err = k.valuesFrom(ctx, hr); err != nil {
		return err
	}
	res.DependsOn, err = k.dependsOn(ctx, hr)
	return err
}

func (r fluxStatusResult) checksFailed() bool {
	for _, list := range [][]fluxCheck{r.Sources, r.ValuesFrom, r.DependsOn} {
		for _, c := range list {
			if !c.OK {
				return true
			}
		}
	}
	return false
}

// remediationOf explains what helm-controller will do after the last failure. Only the counters and settings of the
// last attempted action matter: they are what decides between retrying, remediating and giving up.
func remediationOf(hr *unstructured.Unstructured, lastAction string) fluxRemediation {
	num := func(path ...string) int {
		v, _, _ := unstructured.NestedInt64(hr.Object, path...)
		return int(v)
	}
	r := fluxRemediation{
		InstallFailures: num("status", "installFailures"),
		UpgradeFailures: num("status", "upgradeFailures"),
		InstallRetries:  num("spec", "install", "remediation", "retries"),
		UpgradeRetries:  num("spec", "upgrade", "remediation", "retries"),
	}
	r.UpgradeStrategy, _, _ = unstructured.NestedString(hr.Object, "spec", "upgrade", "remediation", "strategy")
	if r.UpgradeStrategy == "" {
		r.UpgradeStrategy = "rollback"
	}

	action, failures, retries, remedy := "upgrade", r.UpgradeFailures, r.UpgradeRetries, r.UpgradeStrategy
	if lastAction == "install" {
		action, failures, retries, remedy = "install", r.InstallFailures, r.InstallRetries, "uninstall"
	}
	if v, found, _ := unstructured.NestedBool(hr.Object, "spec", action, "remediation", "remediateLastFailure"); found {
		r.RemediateLastFailure = v
	} else {
		r.RemediateLastFailure = action == "upgrade" && retries > 0
	}
	strategy, _, _ := unstructured.NestedString(hr.Object, "spec", action, "strategy", "name")
	switch {
	case failures == 0:
		r.Next = "none"
	case strategy == "RetryOnFailure":
		r.Next = fmt.Sprintf("retry %s without remediation (RetryOnFailure)", action)
	case retries < 0:
		r.Next = fmt.Sprintf("%s, then retry %s (unlimited retries)", remedy, action)
	case failures <= retries:
		r.Next = fmt.Sprintf("%s, then retry %s (%d of %d retries used)", remedy, action, failures, retries)
	case r.RemediateLastFailure:
		r.Next = remedy + ", then stop (retries exhausted)"
	default:
		r.Next = "stop (retries exhausted), release left failed"
	}
	return r
}

// sources walks from the HelmRelease to the object the chart comes from: chartRef, or the HelmChart Flux generates
// from spec.chart, and the repository behind that HelmChart.
func (k *fluxChecker) sources(ctx context.Context, hr *unstructured.Unstructured) ([]fluxCheck, error) {
	checks := []fluxCheck{}
	spec, _, _ := unstructured.NestedMap(hr.Object, "spec")

	var kind string
	var ref objRef
	var fallback *sourceRef // used when the HelmChart object itself is missing
	if cr, _, _ := unstructured.NestedStringMap(spec, "chartRef"); cr["name"] != "" {
		kind, ref = cr["kind"], objRef{k.defaultNs(cr["namespace"]), cr["name"]}
	} else if _, ok := spec["chart"]; ok {
		fallback = sourceRefAt(spec, "chart", "spec", "sourceRef")
		kind, ref = "HelmChart", objRef{k.defaultNs(fallback.namespace), hr.GetNamespace() + "-" + hr.GetName()}
		if gen, _, _ := unstructured.NestedString(hr.Object, "status", "helmChart"); gen != "" {
			// "ns/name" is a HelmChart; any other source kind is written "Kind/ns/name".
			switch parts := strings.Split(gen, "/"); len(parts) {
			case 2:
				ref = objRef{parts[0], parts[1]}
			case 3:
				kind, ref = parts[0], objRef{parts[1], parts[2]}
			}
		}
	} else {
		return checks, nil
	}

	c, obj, err := k.readyCheck(ctx, schema.GroupKind{Group: fluxSourceGroup, Kind: kind}, ref.namespace, ref.name)
	if err != nil {
		return nil, err
	}
	checks = append(checks, c)
	if kind != "HelmChart" {
		return checks, nil
	}

	next := fallback
	if obj != nil {
		// A found HelmChart is authoritative, even when it names no source.
		next = sourceRefAt(obj.Object, "spec", "sourceRef")
		next.namespace = ref.namespace
	}
	if next == nil || next.name == "" {
		return checks, nil
	}
	c, _, err = k.readyCheck(ctx, schema.GroupKind{Group: fluxSourceGroup, Kind: next.kind}, k.defaultNs(next.namespace), next.name)
	if err != nil {
		return nil, err
	}
	return append(checks, c), nil
}

type sourceRef struct{ kind, namespace, name string }

func sourceRefAt(obj map[string]any, path ...string) *sourceRef {
	m, _, _ := unstructured.NestedStringMap(obj, path...)
	return &sourceRef{m["kind"], m["namespace"], m["name"]}
}

func (k *fluxChecker) defaultNs(ns string) string {
	if ns == "" {
		return k.ns
	}
	return ns
}

// valuesFrom checks that each referenced ConfigMap or Secret has its key. Only key names are read, never values.
func (k *fluxChecker) valuesFrom(ctx context.Context, hr *unstructured.Unstructured) ([]fluxCheck, error) {
	checks := []fluxCheck{}
	items, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
	dataFields := map[string][]string{"ConfigMap": {"data", "binaryData"}, "Secret": {"data", "stringData"}}
	for _, it := range items {
		m, _ := it.(map[string]any)
		c := fluxCheck{Namespace: k.ns, Key: "values.yaml"}
		c.Kind, _, _ = unstructured.NestedString(m, "kind")
		c.Name, _, _ = unstructured.NestedString(m, "name")
		if key, _, _ := unstructured.NestedString(m, "valuesKey"); key != "" {
			c.Key = key
		}
		c.Optional, _, _ = unstructured.NestedBool(m, "optional")

		obj, msg, err := k.get(ctx, schema.GroupKind{Kind: c.Kind}, c.Namespace, c.Name)
		if err != nil {
			return nil, err
		}
		missing := ""
		switch {
		case obj == nil:
			c.Message = msg
			if msg == msgNotFound {
				missing = msg
			}
		case !hasKey(obj, c.Key, dataFields[c.Kind]):
			missing = fmt.Sprintf("key %q not found", c.Key)
			c.Message = missing
		default:
			c.OK = true
		}
		c.missing = missing != ""
		if c.missing && c.Optional {
			c.OK, c.Message = true, missing+" (optional)"
		}
		checks = append(checks, c)
	}
	return checks, nil
}

func hasKey(obj *unstructured.Unstructured, key string, fields []string) bool {
	for _, f := range fields {
		if m, _, _ := unstructured.NestedMap(obj.Object, f); m != nil {
			if _, ok := m[key]; ok {
				return true
			}
		}
	}
	return false
}

func dependsOnRefs(hr *unstructured.Unstructured) []objRef {
	items, _, _ := unstructured.NestedSlice(hr.Object, "spec", "dependsOn")
	var refs []objRef
	for _, it := range items {
		m, _ := it.(map[string]any)
		name, _, _ := unstructured.NestedString(m, "name")
		ns, _, _ := unstructured.NestedString(m, "namespace")
		if ns == "" {
			ns = hr.GetNamespace()
		}
		refs = append(refs, objRef{ns, name})
	}
	return refs
}

// dependsOn checks that each dependency exists and is Ready. The readyExpr CEL expression is not evaluated.
func (k *fluxChecker) dependsOn(ctx context.Context, hr *unstructured.Unstructured) ([]fluxCheck, error) {
	checks := []fluxCheck{}
	root := objRef{hr.GetNamespace(), hr.GetName()}
	for _, d := range dependsOnRefs(hr) {
		c, obj, err := k.readyCheck(ctx, helmReleaseKind, d.namespace, d.name)
		if err != nil {
			return nil, err
		}
		if obj != nil {
			cycle, err := k.follow(ctx, []objRef{root}, d, map[objRef]bool{})
			if err != nil {
				return nil, err
			}
			if cycle != nil {
				names := make([]string, len(cycle))
				for i, r := range cycle {
					names[i] = r.String()
				}
				c.OK, c.Message = false, "dependency cycle: "+strings.Join(names, " -> ")
			}
		}
		checks = append(checks, c)
	}
	return checks, nil
}

// follow walks dependsOn depth-first and returns the cycle (first node repeated at the end) when a chain
// comes back to an object already on the path. Dependencies that cannot be read end their chain quietly;
// the direct ones are reported by their own check.
func (k *fluxChecker) follow(ctx context.Context, path []objRef, node objRef, done map[objRef]bool) ([]objRef, error) {
	if i := slices.Index(path, node); i >= 0 {
		return append(slices.Clone(path[i:]), node), nil
	}
	if done[node] {
		return nil, nil
	}
	done[node] = true
	obj, _, err := k.get(ctx, helmReleaseKind, node.namespace, node.name)
	if err != nil || obj == nil {
		return nil, err
	}
	path = append(path[:len(path):len(path)], node)
	for _, d := range dependsOnRefs(obj) {
		if cycle, err := k.follow(ctx, path, d, done); cycle != nil || err != nil {
			return cycle, err
		}
	}
	return nil, nil
}

func printFluxChecks(o *Options, w io.Writer, res fluxStatusResult) {
	r := res.Remediation
	fmt.Fprintln(w)
	if res.LastAttemptedRevision != "" || res.LastAttemptedReleaseAction != "" {
		fmt.Fprintf(w, "Last attempt:      %s\n", strings.TrimSpace(res.LastAttemptedReleaseAction+" "+res.LastAttemptedRevision))
	}
	fmt.Fprintf(w, "Remediation:       upgrade failures %d/%d, install failures %d/%d, strategy %s, remediateLastFailure %t\n",
		r.UpgradeFailures, r.UpgradeRetries, r.InstallFailures, r.InstallRetries, r.UpgradeStrategy, r.RemediateLastFailure)
	fmt.Fprintf(w, "Next:              %s\n", r.Next)

	paintOK := func(s string, ok bool) string {
		switch {
		case s == "":
			return s
		case ok:
			return o.paint(s, green)
		}
		return o.paint(s, red)
	}
	if len(res.Sources) > 0 {
		fmt.Fprintln(w)
		t := newTable(w)
		t.addRaw("SOURCE", "READY", "REVISION", "MESSAGE")
		for _, c := range res.Sources {
			t.addRaw(c.Kind+" "+c.Namespace+"/"+c.Name, paintOK(c.Ready, c.OK), c.Revision, c.Message)
		}
		t.flush()
	}
	if len(res.ValuesFrom) > 0 {
		fmt.Fprintln(w)
		t := newTable(w)
		t.addRaw("VALUES FROM", "KEY", "STATUS", "MESSAGE")
		for _, c := range res.ValuesFrom {
			status := "ok"
			switch {
			case c.OK:
			case c.missing:
				status = "missing"
			default:
				status = "failed"
			}
			t.addRaw(c.Kind+" "+c.Namespace+"/"+c.Name, c.Key, paintOK(status, c.OK), c.Message)
		}
		t.flush()
	}
	if len(res.DependsOn) > 0 {
		fmt.Fprintln(w)
		t := newTable(w)
		t.addRaw("DEPENDS ON", "READY", "MESSAGE")
		for _, c := range res.DependsOn {
			t.addRaw(c.Namespace+"/"+c.Name, paintOK(c.Ready, c.OK), c.Message)
		}
		t.flush()
	}
}
