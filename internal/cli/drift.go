package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/aakuz/helm-debug/internal/helm"
	"github.com/aakuz/helm-debug/internal/kube"
)

type driftRow struct {
	helm.Object
	Status  string   `json:"status"`
	Changes []string `json:"changes,omitempty"`
	Diff    string   `json:"diff,omitempty"`
	Error   string   `json:"error,omitempty"`

	Immutable *kube.ImmutableChange `json:"immutable,omitempty"`
	Ignored   []IgnoredField        `json:"ignored,omitempty"`

	// values and removed feed `drift --values`; they are not part of the structured output.
	values  map[string]any
	removed []string
}

// IgnoredField is a pointer that was left out of the comparison and why.
type IgnoredField struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type driftResult struct {
	Release   string     `json:"release"`
	Namespace string     `json:"namespace"`
	Revision  int        `json:"revision"`
	Resources []driftRow `json:"resources"`
	Warnings  []string   `json:"warnings,omitempty"`
}

func newDriftCommand(o *Options) *cobra.Command {
	var values bool
	var ignore []string
	cmd := &cobra.Command{
		Use:   "drift RELEASE",
		Short: "Compare the latest stored manifest with live objects",
		Long: `Compare fields declared by the latest release manifest with live objects.
Server metadata, status and live-only fields (defaults and controller additions)
are ignored. Lists are compared in order. Hooks are excluded.
Each drifted object is followed by a unified diff of the declared (expected) and
live fields. A drifted field that Kubernetes does not allow changing in place
is listed after the table, with the kubectl command that applies the release
value. Secret data values are masked unless --show-secrets is set; they
are then shown base64-encoded as stored (stringData is folded into data).
With --values the table is replaced by a values-like YAML document of the live
values at the drifted paths, one per drifted object. It is not mapped to chart
values keys: the manifest is already rendered, so map the fields by hand. Fields
that were removed from the live object are listed in "# removed:" comments.
--values is ignored with -o json or -o yaml. Exits with code 2 for drift.

--ignore KIND:/json/pointer removes a field from both sides before comparing,
so it appears in neither the table, the diff nor --values. KIND is matched
exactly ("*" matches any kind); the pointer is an RFC 6901 JSON pointer, where
~1 stands for / and ~0 for ~. Numeric tokens index into lists, and the element
at that position is removed on each side, so when the declared and live lists
differ in order or length (for example an injected sidecar container) it can skip
different elements; prefer pointers to map keys. Skipped fields
that exist on either side are listed after the table.
/spec/replicas of a Deployment or StatefulSet that a HorizontalPodAutoscaler
scales is skipped automatically. If the HorizontalPodAutoscalers cannot be
listed, a warning is printed and replicas are compared.`,
		Example: `  helm-debug drift web --ignore 'Deployment:/spec/replicas' --ignore '*:/metadata/annotations/sidecar.istio.io~1status'`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rules := make([]kube.IgnoreRule, len(ignore))
			for i, v := range ignore {
				var err error
				if rules[i], err = kube.ParseIgnore(v); err != nil {
					return err
				}
			}
			c, err := o.NewClients(o)
			if err != nil {
				return err
			}
			result, err := runDrift(cmd, o, c, args[0], rules)
			if err != nil {
				return err
			}
			if err := o.print(result, func(w io.Writer) {
				if values {
					printDriftValues(w, result)
					return
				}
				printDrift(o, w, result)
			}); err != nil {
				return err
			}
			var lookupErr error
			drifted := false
			for _, row := range result.Resources {
				if row.Error != "" && lookupErr == nil {
					lookupErr = fmt.Errorf("%s/%s: %s", row.Kind, row.Name, row.Error)
				}
				drifted = drifted || row.Status == "drifted" || row.Status == kube.StatusAbsent
			}
			if lookupErr != nil {
				return lookupErr
			}
			if drifted {
				return ErrProblems
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&values, "values", false, "Print the live values at drifted paths as YAML instead of the table (table output only)")
	cmd.Flags().StringArrayVar(&ignore, "ignore", nil, `Skip a field: KIND:/json/pointer (KIND "*" for any kind); repeatable`)
	return cmd
}

func runDrift(cmd *cobra.Command, o *Options, c *Clients, name string, rules []kube.IgnoreRule) (*driftResult, error) {
	rel, err := c.Store.Revision(name, c.Namespace, 0)
	if err != nil {
		return nil, err
	}
	var objects []*unstructured.Unstructured
	for _, doc := range releaseutil.SplitManifests(rel.Manifest) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(doc), &obj.Object); err != nil {
			return nil, fmt.Errorf("parsing release manifest: %w", err)
		}
		if obj.GetAPIVersion() == "" || obj.GetKind() == "" || obj.GetName() == "" {
			return nil, fmt.Errorf("release manifest object is missing apiVersion, kind or metadata.name")
		}
		objects = append(objects, obj)
	}
	sort.Slice(objects, func(i, j int) bool {
		a, b := objects[i], objects[j]
		if a.GetKind() != b.GetKind() {
			return a.GetKind() < b.GetKind()
		}
		if a.GetNamespace() != b.GetNamespace() {
			return a.GetNamespace() < b.GetNamespace()
		}
		return a.GetName() < b.GetName()
	})
	hpas, warnings := hpaTargets(cmd, c, objects, rel.Namespace)
	rows := make([]driftRow, len(objects))
	parallel(len(objects), o.Concurrency, func(i int) {
		obj := objects[i]
		row := driftRow{Object: helm.Object{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName()}}
		resolved, err := c.Cluster.Resolve(row.APIVersion, row.Kind)
		if err != nil {
			row.Status, row.Error = kube.StatusUnknownKind, err.Error()
			rows[i] = row
			return
		}
		if !resolved.Namespaced {
			row.Namespace = ""
		} else if row.Namespace == "" {
			row.Namespace = rel.Namespace
		}
		obj.SetNamespace(row.Namespace)
		live := c.Cluster.Get(cmd.Context(), resolved, row.Namespace, row.Name)
		row.Status, row.Error = live.Status, live.Error
		if live.Status == kube.StatusPresent {
			declared, liveObj := obj.Object, live.Object.Object
			objRules := rules
			if hpa, ok := hpas[row.Namespace][row.Kind+"/"+row.Name]; ok {
				objRules = append([]kube.IgnoreRule{{Kind: row.Kind, Pointer: "/spec/replicas", Reason: "managed by HPA " + hpa}}, rules...)
			}
			declared, liveObj, row.Ignored = applyIgnores(objRules, row.Kind, declared, liveObj)
			row.Changes = kube.ChangedPaths(declared, liveObj)
			row.Status = "in-sync"
			if len(row.Changes) > 0 {
				row.Status = "drifted"
				row.Immutable = kube.ImmutableChanges(row.APIVersion, row.Kind, row.Namespace, row.Name, row.Changes)
				driftDetails(o, &row, declared, liveObj)
			}
		}
		rows[i] = row
	})
	return &driftResult{Release: rel.Name, Namespace: rel.Namespace, Revision: rel.Version, Resources: rows, Warnings: warnings}, nil
}

// applyIgnores removes the pointers of the matching rules from deep copies of
// both objects. A pointer is reported only if it existed on either side, so
// rules that matched nothing stay out of the output.
func applyIgnores(rules []kube.IgnoreRule, kind string, declared, live map[string]any) (map[string]any, map[string]any, []IgnoredField) {
	var applicable []kube.IgnoreRule
	for _, r := range rules {
		if r.Matches(kind) {
			applicable = append(applicable, r)
		}
	}
	if len(applicable) == 0 {
		return declared, live, nil
	}
	declared, live = runtime.DeepCopyJSON(declared), runtime.DeepCopyJSON(live)
	var ignored []IgnoredField
	for _, r := range applicable {
		// Both sides must be cleared, so no short-circuit.
		inDeclared, inLive := kube.RemovePointer(declared, r.Pointer), kube.RemovePointer(live, r.Pointer)
		if inDeclared || inLive {
			ignored = append(ignored, IgnoredField{Path: r.Pointer, Reason: r.Reason})
		}
	}
	return declared, live, ignored
}

// hpaTargets maps namespace -> "Kind/name" -> HPA name for the scalable
// workloads of the manifest. A namespace that cannot be listed yields a warning
// instead of an error, so drift still runs without the automatic ignore.
func hpaTargets(cmd *cobra.Command, c *Clients, objects []*unstructured.Unstructured, releaseNS string) (map[string]map[string]string, []string) {
	var namespaces []string
	seen := map[string]bool{}
	for _, obj := range objects {
		if kind := obj.GetKind(); (kind != "Deployment" && kind != "StatefulSet") || !strings.HasPrefix(obj.GetAPIVersion(), "apps/") {
			continue
		}
		ns := obj.GetNamespace()
		if ns == "" {
			ns = releaseNS
		}
		if !seen[ns] {
			seen[ns] = true
			namespaces = append(namespaces, ns)
		}
	}
	sort.Strings(namespaces)
	targets := map[string]map[string]string{}
	var warnings []string
	for _, ns := range namespaces {
		t, err := c.Cluster.HPATargets(cmd.Context(), ns)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("cannot list HorizontalPodAutoscalers in %s: %v; spec.replicas of scaled workloads is compared", ns, err))
			continue
		}
		targets[ns] = t
	}
	return targets, warnings
}

func printDrift(o *Options, w io.Writer, result *driftResult) {
	fmt.Fprintf(w, "Release %s/%s revision %d\n\n", result.Namespace, result.Release, result.Revision)
	t := newTable(w)
	t.add("KIND", "NAMESPACE", "NAME", "STATUS", "CHANGED FIELDS")
	for _, row := range result.Resources {
		t.add(row.Kind, row.Namespace, o.paint(row.Name, name), o.paint(row.Status, statusColor(row.Status)), strings.Join(row.Changes, ", "))
	}
	t.flush()
	var immutable []immutableEntry
	for _, row := range result.Resources {
		if row.Immutable != nil {
			immutable = append(immutable, immutableEntry{row.APIVersion, row.Kind, row.Namespace, row.Name, row.Immutable})
		}
	}
	printImmutable(w, "Immutable fields (the live value differs from the release and Kubernetes does not allow changing it in place):", immutable)
	printIgnored(w, result)
	for _, row := range result.Resources {
		if row.Diff == "" {
			continue
		}
		ns := ""
		if row.Namespace != "" {
			ns = row.Namespace + "/"
		}
		fmt.Fprintf(w, "\n--- %s %s%s (%s)\n%s", row.Kind, ns, o.paint(row.Name, name), o.paint(row.Status, statusColor(row.Status)), o.paintDiff(row.Diff))
	}
	for _, row := range result.Resources {
		if row.Error != "" {
			fmt.Fprintf(w, "\nerror: %s/%s: %s\n", row.Kind, row.Name, row.Error)
		}
	}
	for _, warning := range result.Warnings {
		fmt.Fprintf(w, "\n%s %s\n", o.paint("warning:", yellow), warning)
	}
}

func printIgnored(w io.Writer, result *driftResult) {
	first := true
	for _, row := range result.Resources {
		ref := row.Kind + " " + row.Name
		if row.Namespace != "" {
			ref = row.Kind + " " + row.Namespace + "/" + row.Name
		}
		for _, ig := range row.Ignored {
			if first {
				fmt.Fprint(w, "\nIgnored fields:\n")
				first = false
			}
			fmt.Fprintf(w, "  %s %s (%s)\n", ref, ig.Path, ig.Reason)
		}
	}
}

// driftDetails fills the diff and the live values of a drifted row. Secret data
// is masked unless --show-secrets is set.
func driftDetails(o *Options, row *driftRow, expected, live map[string]any) {
	want, got := kube.Project(expected, live)
	secret := row.Kind == "Secret" && !o.ShowSecrets
	row.values, row.removed = liveValues(kube.Normalize(live), row.Changes)
	if data, ok := row.values["data"].(map[string]any); ok && secret {
		for k := range data {
			data[k] = "<masked>"
		}
	}
	if secret {
		maskSecret(want, got)
	}
	var err error
	if row.Diff, err = yamlDiff(want, got); err != nil {
		row.Error = err.Error()
	}
}

// yamlDiff renders a unified diff of two projected objects as YAML.
func yamlDiff(want, got map[string]any) (string, error) {
	wantText, err := yaml.Marshal(want)
	if err != nil {
		return "", err
	}
	gotText, err := yaml.Marshal(got)
	if err != nil {
		return "", err
	}
	return unifiedDiff(string(wantText), string(gotText)), nil
}

// liveValues builds nested maps holding the live value at every changed JSON
// pointer. A path through a list yields the whole list. Paths that no longer
// exist in the live object are returned separately.
func liveValues(live map[string]any, paths []string) (values map[string]any, removed []string) {
	values = map[string]any{}
	for _, path := range paths {
		node, dst := live, values
		tokens := strings.Split(strings.TrimPrefix(path, "/"), "/")
		for i, token := range tokens {
			key := strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
			child, exists := node[key]
			if !exists {
				removed = append(removed, path)
				break
			}
			next, isMap := child.(map[string]any)
			if i == len(tokens)-1 || !isMap {
				dst[key] = child
				break
			}
			sub, ok := dst[key].(map[string]any)
			if !ok {
				sub = map[string]any{}
				dst[key] = sub
			}
			node, dst = next, sub
		}
	}
	return values, removed
}

func printDriftValues(w io.Writer, result *driftResult) {
	first := true
	for _, row := range result.Resources {
		drifted := row.Status == "drifted"
		if !drifted && row.Status != kube.StatusAbsent && row.Error == "" {
			continue
		}
		if !first {
			fmt.Fprintln(w, "---")
		}
		first = false
		ref := row.Kind + " " + row.Name
		if row.Namespace != "" {
			ref = row.Kind + " " + row.Namespace + "/" + row.Name
		}
		if !drifted {
			if row.Error != "" {
				fmt.Fprintf(w, "# error: %s: %s\n", ref, row.Error)
			} else {
				fmt.Fprintf(w, "# absent: %s\n", ref)
			}
			continue
		}
		fmt.Fprintf(w, "# %s\n", ref)
		for _, path := range row.removed {
			fmt.Fprintf(w, "# removed: %s\n", path)
		}
		if len(row.values) > 0 {
			b, _ := yaml.Marshal(row.values)
			fmt.Fprint(w, string(b))
		}
	}
	if first {
		fmt.Fprintln(w, "# No drifted objects")
	}
}
