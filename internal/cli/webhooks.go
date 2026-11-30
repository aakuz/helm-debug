package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/aakuz/helm-debug/internal/kube"
)

const (
	admissionGroup = "admissionregistration.k8s.io"

	reasonServiceNotFound = "service not found"
	reasonNoEndpoints     = "no ready endpoints"
	reasonCAExpired       = "CA expired"

	noteServiceUnreadable = "service unreadable"
	noteCAUnparsable      = "caBundle unparsable"
)

var (
	namespacesGVR     = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	servicesGVR       = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	endpointSlicesGVR = schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}
)

type webhookRow struct {
	Type               string   `json:"type"`
	Configuration      string   `json:"configuration"`
	Name               string   `json:"name"`
	FailurePolicy      string   `json:"failurePolicy"`
	TimeoutSeconds     int      `json:"timeoutSeconds"`
	Service            string   `json:"service,omitempty"`
	URL                string   `json:"url,omitempty"`
	ReadyEndpoints     *int     `json:"readyEndpoints,omitempty"`
	CAExpires          string   `json:"caExpires,omitempty"`
	InstalledByRelease bool     `json:"installedByRelease"`
	ObjectCount        int      `json:"objectCount"`
	Objects            []string `json:"objects"`
	FailClosed         bool     `json:"failClosed"`
	Reason             string   `json:"reason,omitempty"`
	Notes              []string `json:"notes,omitempty"`
}

type webhooksResult struct {
	Release   string       `json:"release"`
	Namespace string       `json:"namespace"`
	Revision  int          `json:"revision"`
	Webhooks  []webhookRow `json:"webhooks"`
}

func (r *webhooksResult) problems() bool {
	return slices.ContainsFunc(r.Webhooks, func(w webhookRow) bool { return w.FailClosed })
}

func newWebhooksCommand(o *Options) *cobra.Command {
	var revision int
	cmd := &cobra.Command{
		Use:   "webhooks RELEASE",
		Short: "List admission webhooks that intercept the objects of a release and find those that fail closed",
		Long: `List the validating and mutating admission webhooks that intercept the objects of a release revision
(the manifest and the hooks), and find the ones that would block Helm. For every webhook that matches at least
one object, or whose configuration the release itself installs, it shows the failure policy, timeout, target
service, the number of ready endpoints behind it and the expiry of its CA bundle.

A webhook fails closed when its failure policy is Fail and its service does not exist, has no ready endpoints
or its CA bundle has expired: every create, update or delete it matches is then rejected. Webhooks with a url
have no endpoints to check: they fail closed only on an expired CA bundle.

Matching follows the webhook rules (operations, API groups, resources, scope), namespaceSelector (against the
labels of the object's Namespace) and objectSelector (against the labels in the manifest). Limits:
matchConditions (CEL) are not evaluated, such a webhook is assumed to match; equivalent-version matching is
approximated by ignoring the version unless matchPolicy is Exact. It checks the objects of the given stored
revision (default latest), not the live ones.

Read-only: it lists the webhook configurations and EndpointSlices and gets Namespaces and Services.

Exits with code 2 when a webhook fails closed.`,
		Example: `  helm-debug webhooks backend -n prod
  helm-debug webhooks backend --revision 3
  helm-debug webhooks backend -o json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if revision < 0 {
				return fmt.Errorf("invalid revision %d: must not be negative", revision)
			}
			c, err := o.NewClients(o)
			if err != nil {
				return err
			}
			res, err := runWebhooks(cmd.Context(), o, c, args[0], revision)
			if err != nil {
				return err
			}
			if err := o.print(res, func(w io.Writer) { printWebhooks(o, w, res) }); err != nil {
				return err
			}
			if res.problems() {
				return ErrProblems
			}
			return nil
		},
	}
	cmd.Flags().IntVarP(&revision, "revision", "r", 0, "Release revision to inspect (default: latest)")
	return cmd
}

// releaseObject is an object of the revision with everything admission matching needs.
type releaseObject struct {
	id       string
	kind     string
	name     string
	ns       string // empty for cluster-scoped objects
	labels   map[string]string
	admitted kube.AdmissionObject
}

// releaseObjects parses the manifest and hooks of a revision. Unknown kinds are guessed to be namespaced, in the
// release namespace, because without the API there is no way to tell.
func releaseObjects(c *Clients, manifests []string, releaseNs string) ([]releaseObject, error) {
	var out []releaseObject
	seen := map[string]bool{}
	for _, manifest := range manifests {
		for _, doc := range releaseutil.SplitManifests(manifest) {
			obj := &unstructured.Unstructured{}
			if err := yaml.Unmarshal([]byte(doc), &obj.Object); err != nil {
				return nil, fmt.Errorf("parsing release manifest: %w", err)
			}
			if obj.GetKind() == "" || obj.GetName() == "" {
				continue
			}
			gvk := obj.GroupVersionKind()
			var resource string
			namespaced := true
			m, err := c.Cluster.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
			switch {
			case err == nil:
				resource, namespaced = m.Resource.Resource, m.Scope.Name() == meta.RESTScopeNameNamespace
			case meta.IsNoMatchError(err):
				gvr, _ := meta.UnsafeGuessKindToResource(gvk)
				resource = gvr.Resource
			default:
				return nil, fmt.Errorf("mapping %s: %w", gvk.Kind, err)
			}
			ro := releaseObject{id: obj.GetKind() + "/" + obj.GetName(), kind: obj.GetKind(), name: obj.GetName(), labels: obj.GetLabels()}
			if namespaced {
				ro.ns = obj.GetNamespace()
				if ro.ns == "" {
					ro.ns = releaseNs
				}
				ro.id = obj.GetKind() + "/" + ro.ns + "/" + obj.GetName()
			}
			ro.admitted = kube.AdmissionObject{
				Group: gvk.Group, Version: gvk.Version, Resource: resource, Namespaced: namespaced, Labels: ro.labels,
			}
			if seen[ro.id] {
				continue
			}
			seen[ro.id] = true
			out = append(out, ro)
		}
	}
	return out, nil
}

// intField reads an unstructured number, which decodes as int64 or float64, falling back to def when absent.
func intField(m map[string]any, key string, def int) int {
	switch v := m[key].(type) {
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return def
}

// webhookEnv reads what webhooks depend on and remembers it, since many webhooks share namespaces and services.
type webhookEnv struct {
	c        *Clients
	declared map[string]map[string]string // labels of Namespaces the release declares
	nsLabels map[string]nsLabels
	targets  map[string]endpointsState
}

type nsLabels struct {
	labels     map[string]string
	unreadable bool
}

// endpointsState is what is known about a webhook service.
type endpointsState struct {
	found      bool
	unreadable bool
	ready      int
}

func (e *webhookEnv) namespace(ctx context.Context, name string) (nsLabels, error) {
	if l, ok := e.nsLabels[name]; ok {
		return l, nil
	}
	l := nsLabels{}
	ns, err := e.c.Cluster.Dynamic.Resource(namespacesGVR).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		l.labels = ns.GetLabels()
	case apierrors.IsNotFound(err):
		// The API server labels every Namespace with its name, so the label holds even for one Helm has not created yet.
		l.labels = map[string]string{"kubernetes.io/metadata.name": name}
		for k, v := range e.declared[name] {
			l.labels[k] = v
		}
	case apierrors.IsForbidden(err):
		l.unreadable = true
	default:
		return l, fmt.Errorf("getting namespace %s: %w", name, err)
	}
	e.nsLabels[name] = l
	return l, nil
}

func (e *webhookEnv) service(ctx context.Context, ns, name string) (endpointsState, error) {
	key := ns + "/" + name
	if s, ok := e.targets[key]; ok {
		return s, nil
	}
	var s endpointsState
	_, err := e.c.Cluster.Dynamic.Resource(servicesGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case apierrors.IsForbidden(err):
		s.unreadable = true
	case err != nil:
		return s, fmt.Errorf("getting service %s: %w", key, err)
	default:
		s.found = true
		l, err := e.c.Cluster.Dynamic.Resource(endpointSlicesGVR).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: "kubernetes.io/service-name=" + name})
		switch {
		case apierrors.IsForbidden(err):
			s.unreadable = true
		case err != nil:
			return s, fmt.Errorf("listing endpointslices of %s: %w", key, err)
		default:
			s.ready = kube.ReadyEndpoints(l.Items)
		}
	}
	e.targets[key] = s
	return s, nil
}

func (e *webhookEnv) listConfigurations(ctx context.Context, kind string) ([]unstructured.Unstructured, error) {
	m, err := e.c.Cluster.Mapper.RESTMapping(schema.GroupKind{Group: admissionGroup, Kind: kind})
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", kind, err)
	}
	l, err := e.c.Cluster.Dynamic.Resource(m.Resource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", m.Resource.Resource, err)
	}
	return l.Items, nil
}

func runWebhooks(ctx context.Context, o *Options, c *Clients, name string, revision int) (*webhooksResult, error) {
	rel, err := c.Store.Revision(name, c.Namespace, revision)
	if err != nil {
		return nil, err
	}
	manifests := []string{rel.Manifest}
	for _, h := range rel.Hooks {
		manifests = append(manifests, h.Manifest)
	}
	objects, err := releaseObjects(c, manifests, rel.Namespace)
	if err != nil {
		return nil, err
	}
	env := &webhookEnv{
		c: c, declared: map[string]map[string]string{},
		nsLabels: map[string]nsLabels{}, targets: map[string]endpointsState{},
	}
	for _, ro := range objects {
		if ro.kind == "Namespace" && ro.admitted.Group == "" {
			env.declared[ro.name] = ro.labels
		}
	}
	res := &webhooksResult{Release: rel.Name, Namespace: rel.Namespace, Revision: rel.Version, Webhooks: []webhookRow{}}
	for _, typ := range []struct{ name, kind string }{{"validating", "ValidatingWebhookConfiguration"}, {"mutating", "MutatingWebhookConfiguration"}} {
		configs, err := env.listConfigurations(ctx, typ.kind)
		if err != nil {
			return nil, err
		}
		for _, cfg := range configs {
			installed := slices.ContainsFunc(objects, func(ro releaseObject) bool {
				return ro.kind == typ.kind && ro.name == cfg.GetName() && ro.admitted.Group == admissionGroup
			})
			entries, _, _ := unstructured.NestedSlice(cfg.Object, "webhooks")
			for _, e := range entries {
				entry, _ := e.(map[string]any)
				row, err := env.webhookRow(ctx, o.Now(), typ.name, cfg.GetName(), entry, objects, installed)
				if err != nil {
					return nil, err
				}
				if row != nil {
					res.Webhooks = append(res.Webhooks, *row)
				}
			}
		}
	}
	sort.SliceStable(res.Webhooks, func(i, j int) bool {
		a, b := res.Webhooks[i], res.Webhooks[j]
		if a.Type != b.Type {
			return a.Type < b.Type // mutating runs before validating
		}
		if a.Configuration != b.Configuration {
			return a.Configuration < b.Configuration
		}
		return a.Name < b.Name
	})
	return res, nil
}

// webhookRow evaluates one webhook entry; it returns nil when the entry is of no interest to the release.
func (e *webhookEnv) webhookRow(ctx context.Context, now time.Time, typ, config string, entry map[string]any, objects []releaseObject, installed bool) (*webhookRow, error) {
	row := &webhookRow{
		Type: typ, Configuration: config, InstalledByRelease: installed, Objects: []string{},
		FailurePolicy: "Fail", TimeoutSeconds: 10,
	}
	row.Name, _ = entry["name"].(string)
	if fp, _ := entry["failurePolicy"].(string); fp != "" {
		row.FailurePolicy = fp
	}
	row.TimeoutSeconds = intField(entry, "timeoutSeconds", 10)
	_, hasNsSelector := entry["namespaceSelector"].(map[string]any)

	var notes []string
	addNote := func(n string) {
		if !slices.Contains(notes, n) {
			notes = append(notes, n)
		}
	}
	for _, ro := range objects {
		obj := ro.admitted
		switch {
		case ro.ns != "":
			obj.SelectNamespace = true
			if hasNsSelector {
				nl, err := e.namespace(ctx, ro.ns)
				if err != nil {
					return nil, err
				}
				obj.NamespaceLabels, obj.NamespaceUnreadable = nl.labels, nl.unreadable
			}
		case ro.kind == "Namespace" && obj.Group == "":
			obj.SelectNamespace, obj.NamespaceLabels = true, ro.labels
		}
		ok, n, err := kube.WebhookMatches(entry, obj)
		if err != nil {
			return nil, fmt.Errorf("webhook %s/%s: %w", config, row.Name, err)
		}
		if ok {
			row.Objects = append(row.Objects, ro.id)
			for _, s := range n {
				addNote(s)
			}
		}
	}
	if len(row.Objects) == 0 && !installed {
		return nil, nil
	}
	sort.Strings(row.Objects)
	row.ObjectCount = len(row.Objects)

	cc, _ := entry["clientConfig"].(map[string]any)
	row.URL, _ = cc["url"].(string)
	closed := ""
	if svc, ok := cc["service"].(map[string]any); ok {
		ns, _ := svc["namespace"].(string)
		sname, _ := svc["name"].(string)
		row.Service = fmt.Sprintf("%s/%s:%d", ns, sname, intField(svc, "port", 443))
		st, err := e.service(ctx, ns, sname)
		if err != nil {
			return nil, err
		}
		switch {
		case st.unreadable:
			addNote(noteServiceUnreadable)
		case !st.found:
			zero := 0
			row.ReadyEndpoints = &zero
			closed = reasonServiceNotFound
		default:
			ready := st.ready
			row.ReadyEndpoints = &ready
			if ready == 0 {
				closed = reasonNoEndpoints
			}
		}
	}
	bundle, _ := cc["caBundle"].(string)
	if expiry, err := kube.CAExpiry(bundle); err != nil {
		addNote(noteCAUnparsable)
	} else if !expiry.IsZero() {
		row.CAExpires = expiry.Format(time.RFC3339)
		if expiry.Before(now) && closed == "" {
			closed = reasonCAExpired
		}
	}
	if row.FailurePolicy == "Fail" {
		row.FailClosed, row.Reason = closed != "", closed
	}
	if !row.FailClosed && closed == reasonServiceNotFound {
		addNote(closed)
	}
	row.Notes = notes
	return row, nil
}

func printWebhooks(o *Options, w io.Writer, res *webhooksResult) {
	fmt.Fprintf(w, "Release: %s (namespace %s, revision %d)\n\n", res.Release, res.Namespace, res.Revision)
	if len(res.Webhooks) == 0 {
		fmt.Fprintf(w, "No admission webhooks intercept the objects of release %s.\n", res.Release)
		return
	}
	t := newTable(w)
	// addRaw: the NOTE cell may stay empty, and it is the only one with spaces in it.
	t.addRaw("TYPE", "WEBHOOK", "POLICY", "TIMEOUT", "SERVICE", "READY", "CA EXPIRES", "OBJECTS", "NOTE")
	for _, wh := range res.Webhooks {
		target := wh.Service
		if target == "" {
			target = wh.URL
		}
		ready, expires := "-", "-"
		if wh.ReadyEndpoints != nil {
			ready = strconv.Itoa(*wh.ReadyEndpoints)
		}
		if len(wh.CAExpires) >= len("2006-01-02") {
			expires = wh.CAExpires[:len("2006-01-02")]
		}
		var notes []string
		if wh.FailClosed {
			notes = append(notes, o.paint("fails closed: "+wh.Reason, red))
		}
		if wh.InstalledByRelease {
			notes = append(notes, "installed by this release")
		}
		notes = append(notes, wh.Notes...)
		t.addRaw(wh.Type, wh.Configuration+"/"+wh.Name, wh.FailurePolicy, strconv.Itoa(wh.TimeoutSeconds)+"s",
			target, ready, expires, strconv.Itoa(wh.ObjectCount), strings.Join(notes, "; "))
	}
	t.flush()
}
