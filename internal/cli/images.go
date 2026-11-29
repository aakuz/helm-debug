package cli

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/aakuz/helm-debug/internal/kube"
)

type imageGroup struct {
	Image    string `json:"image"`
	Digest   string `json:"digest"`
	Pods     int    `json:"pods"`
	Outdated int    `json:"outdated"`
	Mismatch bool   `json:"mismatch,omitempty"`
}

type imageContainer struct {
	Name     string       `json:"name"`
	Init     bool         `json:"init,omitempty"`
	Declared string       `json:"declared"`
	Mutable  string       `json:"mutable,omitempty"`
	Mismatch bool         `json:"mismatch,omitempty"`
	Running  []imageGroup `json:"running"`
}

type imageWorkload struct {
	Kind       string           `json:"kind"`
	Namespace  string           `json:"namespace"`
	Name       string           `json:"name"`
	Status     string           `json:"status"`
	Warning    string           `json:"warning,omitempty"`
	Error      string           `json:"error,omitempty"`
	Containers []imageContainer `json:"containers"`

	apiVersion string
}

type imagesResult struct {
	Release   string          `json:"release"`
	Namespace string          `json:"namespace"`
	Revision  int             `json:"revision"`
	Workloads []imageWorkload `json:"workloads"`
}

func (r *imagesResult) problems() bool {
	for _, w := range r.Workloads {
		if w.Status != kube.StatusPresent {
			return true
		}
		for _, c := range w.Containers {
			if c.Mismatch {
				return true
			}
			for _, g := range c.Running {
				if g.Outdated > 0 {
					return true
				}
			}
		}
	}
	return false
}

func newImagesCommand(o *Options) *cobra.Command {
	var revision int
	cmd := &cobra.Command{
		Use:   "images RELEASE",
		Short: "Compare declared images with the images and digests of running pods",
		Long: `Compare the images a release revision declares with what its pods run. For every Deployment,
StatefulSet, DaemonSet, ReplicaSet, Job and Pod of the revision manifest (hooks are not listed) it takes the
declared init containers and containers, finds the pods of the live workload and groups them by the image
in the pod spec and the digest the kubelet reports for it. CronJobs are out of scope: their pods belong to
Jobs created later.

Images are compared after normalisation: nginx:1.25, docker.io/library/nginx:1.25 and
index.docker.io/library/nginx:1.25 are the same image, and no tag means :latest. A group is a mismatch when
its image differs from the declared one, or, when the declared image pins a digest, when it runs another
digest.

A container is flagged as mutable (not a problem by itself) when its declared tag is latest, when it has no
tag, or when pods running the declared image carry more than one digest.

Pods that are not rolled out are counted per group: for a StatefulSet those whose controller-revision-hash is
not the update revision, for a Deployment those that do not belong to the newest ReplicaSet of the
Deployment. If the ReplicaSets cannot be listed, this check is skipped and a warning is printed. Other kinds
are not checked.

Read-only: it reads workloads (get) and lists pods and ReplicaSets.

Exits with code 2 when a workload is absent or unreadable, a container is a mismatch or a pod is not rolled out.`,
		Example: `  helm-debug images backend -n prod
  helm-debug images backend --revision 3
  helm-debug images backend -o json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if revision < 0 {
				return fmt.Errorf("invalid revision %d: must not be negative", revision)
			}
			c, err := o.NewClients(o)
			if err != nil {
				return err
			}
			res, err := runImages(cmd, o, c, args[0], revision)
			if err != nil {
				return err
			}
			if err := o.print(res, func(w io.Writer) { printImages(o, w, res) }); err != nil {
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

var imageWorkloadKinds = map[kindKey]bool{
	{"apps/v1", "Deployment"}: true, {"apps/v1", "StatefulSet"}: true, {"apps/v1", "DaemonSet"}: true,
	{"apps/v1", "ReplicaSet"}: true, {"batch/v1", "Job"}: true, {"v1", "Pod"}: true,
}

// declaredContainers returns the init containers and then the containers of a manifest workload.
func declaredContainers(obj *unstructured.Unstructured) []imageContainer {
	path := []string{"spec", "template", "spec"}
	if obj.GetKind() == "Pod" {
		path = []string{"spec"}
	}
	var out []imageContainer
	for _, f := range []struct {
		field string
		init  bool
	}{{"initContainers", true}, {"containers", false}} {
		list, _, _ := unstructured.NestedSlice(obj.Object, append(slices.Clone(path), f.field)...)
		for _, it := range list {
			m, _ := it.(map[string]any)
			name, _ := m["name"].(string)
			image, _ := m["image"].(string)
			if name != "" {
				out = append(out, imageContainer{Name: name, Init: f.init, Declared: image, Running: []imageGroup{}})
			}
		}
	}
	return out
}

func runImages(cmd *cobra.Command, o *Options, c *Clients, name string, revision int) (*imagesResult, error) {
	rel, err := c.Store.Revision(name, c.Namespace, revision)
	if err != nil {
		return nil, err
	}
	res := &imagesResult{Release: rel.Name, Namespace: rel.Namespace, Revision: rel.Version, Workloads: []imageWorkload{}}
	for _, doc := range releaseutil.SplitManifests(rel.Manifest) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(doc), &obj.Object); err != nil {
			return nil, fmt.Errorf("parsing release manifest: %w", err)
		}
		if _, ok := imageWorkloadKinds[kindKey{obj.GetAPIVersion(), obj.GetKind()}]; !ok || obj.GetName() == "" {
			continue
		}
		ns := obj.GetNamespace()
		if ns == "" {
			ns = rel.Namespace
		}
		res.Workloads = append(res.Workloads, imageWorkload{
			Kind: obj.GetKind(), Namespace: ns, Name: obj.GetName(), apiVersion: obj.GetAPIVersion(),
			Containers: declaredContainers(obj),
		})
	}
	sort.SliceStable(res.Workloads, func(i, j int) bool {
		a, b := res.Workloads[i], res.Workloads[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	parallel(len(res.Workloads), o.Concurrency, func(i int) { fillImages(cmd, c, &res.Workloads[i]) })
	return res, nil
}

// fillImages reads the live workload and its pods and fills in the running groups of its containers.
func fillImages(cmd *cobra.Command, c *Clients, w *imageWorkload) {
	ctx := cmd.Context()
	resolved, err := c.Cluster.Resolve(w.apiVersion, w.Kind)
	if err != nil {
		w.Status, w.Error = kube.StatusError, err.Error()
		return
	}
	live := c.Cluster.Get(ctx, resolved, w.Namespace, w.Name)
	w.Status, w.Error = live.Status, live.Error
	if live.Status != kube.StatusPresent {
		return
	}
	var pods []corev1.Pod
	if w.Kind == "Pod" {
		var p corev1.Pod
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object.Object, &p); err != nil {
			w.Status, w.Error = kube.StatusError, err.Error()
			return
		}
		pods = []corev1.Pod{p}
	} else if sel, ok, _ := unstructured.NestedMap(live.Object.Object, "spec", "selector"); ok {
		var ls metav1.LabelSelector
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(sel, &ls); err != nil {
			w.Status, w.Error = kube.StatusError, err.Error()
			return
		}
		pods, err = selectorPods(cmd, c, w.Namespace, &ls)
		if err != nil {
			w.Status, w.Error = kube.StatusError, err.Error()
			return
		}
		if slices.Contains([]string{"Deployment", "StatefulSet", "DaemonSet", "ReplicaSet"}, w.Kind) {
			// Pods that finished or were evicted are not part of the rollout.
			pods = slices.DeleteFunc(pods, func(p corev1.Pod) bool {
				return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
			})
		}
		outdated := func(corev1.Pod) bool { return false }
		switch w.Kind {
		case "StatefulSet":
			if rev, _, _ := unstructured.NestedString(live.Object.Object, "status", "updateRevision"); rev != "" {
				outdated = func(p corev1.Pod) bool { return p.Labels["controller-revision-hash"] != rev }
			}
		case "Deployment":
			hash, err := newestHash(cmd, c, w, &ls)
			if err != nil {
				w.Warning = fmt.Sprintf("listing ReplicaSets: %v; not rolled out pods not checked", err)
			} else if hash != "" {
				outdated = func(p corev1.Pod) bool { return p.Labels["pod-template-hash"] != hash }
			}
		}
		groupPods(w, pods, outdated)
		return
	}
	groupPods(w, pods, func(corev1.Pod) bool { return false })
}

// newestHash returns the pod-template-hash of the newest ReplicaSet owned by the Deployment, or "" if none.
func newestHash(cmd *cobra.Command, c *Clients, w *imageWorkload, ls *metav1.LabelSelector) (string, error) {
	s, err := metav1.LabelSelectorAsSelector(ls)
	if err != nil {
		return "", fmt.Errorf("invalid selector: %w", err)
	}
	items, err := c.Cluster.ListReplicaSets(cmd.Context(), w.Namespace, s.String())
	if err != nil {
		return "", err
	}
	best, hash := -1, ""
	for _, rs := range items {
		owned := slices.ContainsFunc(rs.GetOwnerReferences(), func(r metav1.OwnerReference) bool {
			return r.Kind == "Deployment" && r.Name == w.Name
		})
		rev, err := strconv.Atoi(rs.GetAnnotations()["deployment.kubernetes.io/revision"])
		if !owned || err != nil {
			continue
		}
		if rev > best {
			best, hash = rev, rs.GetLabels()["pod-template-hash"]
		}
	}
	return hash, nil
}

// groupPods fills the running groups of every declared container of w from the pods.
func groupPods(w *imageWorkload, pods []corev1.Pod, outdated func(corev1.Pod) bool) {
	for ci := range w.Containers {
		ctr := &w.Containers[ci]
		declared := kube.NormalizeImage(ctr.Declared)
		pinned := kube.RefDigest(ctr.Declared)
		type key struct{ image, digest string }
		groups := map[key]*imageGroup{}
		for _, p := range pods {
			specs, statuses := p.Spec.Containers, p.Status.ContainerStatuses
			if ctr.Init {
				specs, statuses = p.Spec.InitContainers, p.Status.InitContainerStatuses
			}
			si := slices.IndexFunc(specs, func(s corev1.Container) bool { return s.Name == ctr.Name })
			var image, digest string
			if si >= 0 {
				image = specs[si].Image
			}
			if st := slices.IndexFunc(statuses, func(s corev1.ContainerStatus) bool { return s.Name == ctr.Name }); si >= 0 && st >= 0 {
				digest = kube.ImageDigest(statuses[st].ImageID)
			}
			k := key{image, digest}
			g := groups[k]
			if g == nil {
				g = &imageGroup{Image: k.image, Digest: k.digest}
				groups[k] = g
			}
			g.Pods++
			if outdated(p) {
				g.Outdated++
			}
		}
		digests := map[string]bool{}
		for _, g := range groups {
			same := kube.NormalizeImage(g.Image) == declared
			g.Mismatch = !same || pinned != "" && g.Digest != "" && g.Digest != pinned
			ctr.Mismatch = ctr.Mismatch || g.Mismatch
			if same && g.Digest != "" {
				digests[g.Digest] = true
			}
			ctr.Running = append(ctr.Running, *g)
		}
		sort.Slice(ctr.Running, func(i, j int) bool {
			a, b := ctr.Running[i], ctr.Running[j]
			if a.Pods != b.Pods {
				return a.Pods > b.Pods
			}
			if a.Image != b.Image {
				return a.Image < b.Image
			}
			return a.Digest < b.Digest
		})
		var mutable []string
		if len(digests) > 1 {
			mutable = append(mutable, "digests differ")
		}
		if m := kube.MutableTag(ctr.Declared); m != "" {
			mutable = append(mutable, m)
		}
		ctr.Mutable = strings.Join(mutable, ", ")
	}
}

// shortDigest keeps sha256: and the first 12 hex characters.
func shortDigest(d string) string {
	if algo, hex, ok := strings.Cut(d, ":"); ok && len(hex) > 12 {
		return algo + ":" + hex[:12]
	}
	return d
}

func printImages(o *Options, w io.Writer, res *imagesResult) {
	fmt.Fprintf(w, "Release %s/%s revision %d\n\n", res.Namespace, res.Release, res.Revision)
	t := newTable(w)
	// addRaw: add() would turn the blank DECLARED and NOTES cells into dashes.
	row := t.addRaw
	row("WORKLOAD", "CONTAINER", "DECLARED", "RUNNING", "PODS", "NOTES")
	var warnings []string
	for _, wl := range res.Workloads {
		id := wl.Kind + "/" + wl.Name
		if wl.Warning != "" {
			warnings = append(warnings, fmt.Sprintf("%s %s: %s", o.paint("warning:", yellow), id, wl.Warning))
		}
		if wl.Status != kube.StatusPresent {
			note := wl.Status
			if wl.Error != "" {
				note += ": " + wl.Error
			}
			row(id, "-", "-", "-", "-", o.paint(note, red))
			continue
		}
		for _, c := range wl.Containers {
			name := c.Name
			if c.Init {
				name += " (init)"
			}
			running := c.Running
			if len(running) == 0 {
				running = []imageGroup{{}}
			}
			for gi, g := range running {
				declared, mutable := "", ""
				if gi == 0 {
					declared, mutable = c.Declared, o.paint(c.Mutable, yellow)
				}
				image, pods := "-", "0"
				if g.Pods > 0 {
					image, pods = g.Image, strconv.Itoa(g.Pods)
					if image == "" {
						image = "(missing)"
					}
					if g.Digest != "" {
						image += "@" + shortDigest(g.Digest)
					}
				}
				var notes []string
				if g.Mismatch {
					notes = append(notes, o.paint("mismatch", red))
				}
				if g.Outdated > 0 {
					notes = append(notes, fmt.Sprintf("%d not rolled out", g.Outdated))
				}
				if c.Mutable != "" && gi == 0 {
					notes = append(notes, mutable)
				}
				cols := []string{id, name, declared, image, pods}
				if len(notes) > 0 {
					cols = append(cols, strings.Join(notes, ", "))
				}
				row(cols...)
			}
		}
	}
	t.flush()
	if len(warnings) > 0 {
		fmt.Fprintln(w)
		for _, s := range warnings {
			fmt.Fprintln(w, s)
		}
	}
}
