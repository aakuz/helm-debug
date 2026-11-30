package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/aakuz/helm-debug/internal/helm"
	"github.com/aakuz/helm-debug/internal/kube"
)

const noteLookup = "lookup calls in templates read objects that are not in the manifest; they are not checked"

var (
	// Helm reads the live object, then creates, patches (three-way merge) or deletes it.
	objectVerbs = []string{"get", "create", "patch", "delete"}
	// Helm lists and reads its release records, writes one per revision, updates the status and prunes old ones.
	recordVerbs = []string{"get", "list", "create", "update", "delete"}
)

type canIRow struct {
	Group          string   `json:"group"`
	Resource       string   `json:"resource"`
	Namespace      string   `json:"namespace"`
	ClusterScoped  bool     `json:"clusterScoped"`
	Kinds          []string `json:"kinds"`
	ReleaseRecords bool     `json:"releaseRecords"`
	Allowed        []string `json:"allowed"`
	Denied         []string `json:"denied"`
	Reasons        []string `json:"reasons,omitempty"`
}

type canIResult struct {
	Release   string    `json:"release"`
	Namespace string    `json:"namespace"`
	Revision  int       `json:"revision"`
	User      string    `json:"user,omitempty"`
	Groups    []string  `json:"groups,omitempty"`
	Rows      []canIRow `json:"rows"`
	Notes     []string  `json:"notes"`
}

func (r *canIResult) problems() bool {
	return slices.ContainsFunc(r.Rows, func(row canIRow) bool { return len(row.Denied) > 0 })
}

func newCanICommand(o *Options) *cobra.Command {
	var revision int
	cmd := &cobra.Command{
		Use:   "can-i RELEASE",
		Short: "Check that the current user may do everything Helm needs to install, upgrade or uninstall a release",
		Long: `Check whether the current user has the permissions Helm needs for a release revision, and name the verbs
that are denied. It looks at every object of the revision (the manifest and the hooks) and at the release records.

For every object kind it checks get (Helm reads the live object), create, patch (Helm patches objects on
upgrade) and delete (uninstall and removal of objects dropped from the chart). For the release records, the
Secrets (or ConfigMaps with the configmap driver) in the release namespace, it checks get, list, create,
update and delete. A kind that is not served by the cluster is resolved from the CustomResourceDefinition the
release itself ships; otherwise the resource name is guessed and a note says so.

Limits: lookup calls in templates read objects that are not in the manifest, so they cannot be known and are
not checked. Only the verbs of applying the manifest are checked: --wait, --wait-for-jobs and hooks also watch
objects (list, watch), and --force-replace uses update.

To check another user, use the global kubectl flags --as and --as-group: they make the whole client impersonate
that user, so the answers are theirs. Impersonation itself needs the impersonate permission, and the
impersonated user must be able to read the release records, since they are read as that user too.

The checks are SelfSubjectAccessReviews: the API server only evaluates them, they change nothing in the
cluster. Every distinct (resource, namespace, verb) is asked once.

Exits with code 2 when any verb is denied.`,
		Example: `  helm-debug can-i api -n prod
  helm-debug can-i api -n prod --revision 3
  helm-debug can-i api -n prod --as system:serviceaccount:ci:deployer
  helm-debug can-i api -n prod -o json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if revision < 0 {
				return fmt.Errorf("invalid revision %d: must not be negative", revision)
			}
			c, err := o.NewClients(o)
			if err != nil {
				return err
			}
			res, err := runCanI(cmd.Context(), o, c, args[0], revision)
			if err != nil {
				return err
			}
			if err := o.print(res, func(w io.Writer) { printCanI(o, w, res) }); err != nil {
				return err
			}
			if res.problems() {
				return ErrProblems
			}
			return nil
		},
	}
	cmd.Flags().IntVarP(&revision, "revision", "r", 0, "Release revision to check (default: latest)")
	return cmd
}

// canIKey identifies a row: objects of one resource in one namespace.
type canIKey struct {
	group, resource, namespace string
	records                    bool
}

type canIBuilder struct {
	clusterScoped map[canIKey]bool
	kinds         map[canIKey][]string
}

func (b *canIBuilder) add(k canIKey, kind string, clusterScoped bool) {
	b.clusterScoped[k] = clusterScoped
	if !slices.Contains(b.kinds[k], kind) {
		b.kinds[k] = append(b.kinds[k], kind)
	}
}

// crdKind is the resource name and scope a CustomResourceDefinition in the manifests gives to its kind.
type crdKind struct {
	plural        string
	clusterScoped bool
}

func parseDocs(manifests []string) ([]*unstructured.Unstructured, error) {
	var objs []*unstructured.Unstructured
	for _, manifest := range manifests {
		for _, doc := range releaseutil.SplitManifests(manifest) {
			obj := &unstructured.Unstructured{}
			if err := yaml.Unmarshal([]byte(doc), &obj.Object); err != nil {
				return nil, fmt.Errorf("parsing release manifest: %w", err)
			}
			if obj.GetKind() == "" || obj.GetName() == "" {
				continue
			}
			objs = append(objs, obj)
		}
	}
	return objs, nil
}

func runCanI(ctx context.Context, o *Options, c *Clients, name string, revision int) (*canIResult, error) {
	rel, err := c.Store.Revision(name, c.Namespace, revision)
	if err != nil {
		return nil, err
	}
	manifests := []string{rel.Manifest}
	for _, h := range rel.Hooks {
		manifests = append(manifests, h.Manifest)
	}
	objs, err := parseDocs(manifests)
	if err != nil {
		return nil, err
	}
	// A CRD shipped by the release tells the resource name of its kind even when the cluster does not serve it yet.
	crds := map[string]crdKind{}
	for _, obj := range objs {
		if obj.GetKind() != "CustomResourceDefinition" || obj.GroupVersionKind().Group != "apiextensions.k8s.io" {
			continue
		}
		group, _, _ := unstructured.NestedString(obj.Object, "spec", "group")
		kind, _, _ := unstructured.NestedString(obj.Object, "spec", "names", "kind")
		plural, _, _ := unstructured.NestedString(obj.Object, "spec", "names", "plural")
		scope, _, _ := unstructured.NestedString(obj.Object, "spec", "scope")
		if group != "" && kind != "" && plural != "" {
			crds[group+"/"+kind] = crdKind{plural: plural, clusterScoped: scope == "Cluster"}
		}
	}

	b := &canIBuilder{clusterScoped: map[canIKey]bool{}, kinds: map[canIKey][]string{}}
	notServed := map[string]bool{}
	for _, obj := range objs {
		gvk := obj.GroupVersionKind()
		var resource string
		clusterScoped := false
		m, err := c.Cluster.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		switch {
		case err == nil:
			resource, clusterScoped = m.Resource.Resource, m.Scope.Name() != meta.RESTScopeNameNamespace
		case meta.IsNoMatchError(err):
			if crd, ok := crds[gvk.Group+"/"+gvk.Kind]; ok {
				resource, clusterScoped = crd.plural, crd.clusterScoped
				break
			}
			gvr, _ := meta.UnsafeGuessKindToResource(gvk)
			resource = gvr.Resource
			notServed[fmt.Sprintf("%s (%s) is not served by the cluster; resource name guessed", gvk.Kind, gvk.Group)] = true
		default:
			return nil, fmt.Errorf("mapping %s: %w", gvk.Kind, err)
		}
		ns := ""
		if !clusterScoped {
			if ns = obj.GetNamespace(); ns == "" {
				ns = rel.Namespace
			}
		}
		b.add(canIKey{group: gvk.Group, resource: resource, namespace: ns}, gvk.Kind, clusterScoped)
	}
	recordsResource := "secrets"
	if c.Store.Driver == helm.StorageConfigMap {
		recordsResource = "configmaps"
	}
	// The records live where they were read from, which differs from the release namespace with e.g. Flux storageNamespace.
	records := canIKey{resource: recordsResource, namespace: c.Namespace, records: true}
	b.clusterScoped[records] = false

	keys := make([]canIKey, 0, len(b.clusterScoped))
	for k := range b.clusterScoped {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(x, y canIKey) int {
		switch {
		case x.records != y.records:
			if x.records {
				return 1
			}
			return -1
		case b.clusterScoped[x] != b.clusterScoped[y]:
			if b.clusterScoped[x] {
				return -1
			}
			return 1
		}
		return cmp.Or(strings.Compare(x.group, y.group), strings.Compare(x.resource, y.resource), strings.Compare(x.namespace, y.namespace))
	})

	// Rows of one resource and namespace share reviews, e.g. a Secret in the manifest and the Secret release records.
	cache := map[kube.AccessAttributes]kube.AccessResult{}
	res := &canIResult{Release: rel.Name, Namespace: rel.Namespace, Revision: rel.Version, Rows: []canIRow{}}
	if o.Flags.Impersonate != nil {
		res.User = *o.Flags.Impersonate
	}
	if o.Flags.ImpersonateGroup != nil {
		res.Groups = *o.Flags.ImpersonateGroup
	}
	for _, k := range keys {
		row := canIRow{
			Group: k.group, Resource: k.resource, Namespace: k.namespace, ClusterScoped: b.clusterScoped[k],
			Kinds: slices.Sorted(slices.Values(b.kinds[k])), ReleaseRecords: k.records,
			Allowed: []string{}, Denied: []string{},
		}
		if row.Kinds == nil {
			row.Kinds = []string{}
		}
		verbs := objectVerbs
		if k.records {
			verbs = recordVerbs
		}
		for _, verb := range verbs {
			a := kube.AccessAttributes{Namespace: k.namespace, Verb: verb, Group: k.group, Resource: k.resource}
			r, ok := cache[a]
			if !ok {
				if r, err = c.Cluster.CanI(ctx, a); err != nil {
					return nil, fmt.Errorf("checking %s on %s (group %q, namespace %q): %w", verb, k.resource, k.group, k.namespace, err)
				}
				cache[a] = r
			}
			if r.Allowed {
				row.Allowed = append(row.Allowed, verb)
				continue
			}
			row.Denied = append(row.Denied, verb)
			for _, reason := range []string{r.Reason, r.EvaluationError} {
				if reason != "" && !slices.Contains(row.Reasons, reason) {
					row.Reasons = append(row.Reasons, reason)
				}
			}
		}
		res.Rows = append(res.Rows, row)
	}
	res.Notes = append([]string{noteLookup}, slices.Sorted(maps.Keys(notServed))...)
	return res, nil
}

func printCanI(o *Options, w io.Writer, res *canIResult) {
	fmt.Fprintf(w, "Release: %s (namespace %s, revision %d)\n", res.Release, res.Namespace, res.Revision)
	if res.User != "" || len(res.Groups) > 0 {
		as := []string{"As:"}
		if res.User != "" {
			as = append(as, res.User)
		}
		if len(res.Groups) > 0 {
			as = append(as, "(groups: "+strings.Join(res.Groups, ",")+")")
		}
		fmt.Fprintln(w, strings.Join(as, " "))
	}
	fmt.Fprintln(w)
	t := newTable(w)
	t.addRaw("RESOURCE", "NAMESPACE", "SCOPE", "KINDS", "DENIED")
	for _, row := range res.Rows {
		resource := row.Resource
		if row.Group != "" {
			resource += "." + row.Group
		}
		scope, kinds := "namespaced", strings.Join(row.Kinds, ",")
		if row.ClusterScoped {
			scope = "cluster"
		}
		if row.ReleaseRecords {
			kinds = "(records)"
		}
		denied := "-"
		if len(row.Denied) > 0 {
			denied = o.paint(strings.Join(row.Denied, ","), red)
		}
		t.add(resource, row.Namespace, scope, kinds, denied)
	}
	t.flush()
	if !res.problems() {
		fmt.Fprintln(w, o.paint("All verbs Helm needs are allowed.", green))
	}
	fmt.Fprintln(w)
	for _, n := range res.Notes {
		fmt.Fprintf(w, "note: %s\n", n)
	}
}
