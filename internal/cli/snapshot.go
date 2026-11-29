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
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	rspb "helm.sh/helm/v4/pkg/release/v1"

	"github.com/aakuz/helm-debug/internal/helm"
	"github.com/aakuz/helm-debug/internal/kube"
)

const secretsWarning = "Warning: the snapshot contains release records and values, which may contain secrets; it is written with mode 0600"

// Part statuses in meta.json.
const (
	partOK      = "ok"
	partSkipped = "skipped"
	partError   = "error"
)

type snapshotPart struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// snapshotMeta is meta.json; it is also what -o json|yaml prints.
type snapshotMeta struct {
	HelmDebugVersion string         `json:"helmDebugVersion"`
	Time             string         `json:"time"`
	Release          string         `json:"release"`
	Namespace        string         `json:"namespace"`
	Revision         int            `json:"revision"`
	Storage          string         `json:"storage"`
	Context          string         `json:"context,omitempty"`
	Server           string         `json:"server,omitempty"`
	User             string         `json:"user,omitempty"`
	Groups           []string       `json:"groups,omitempty"`
	ShowSecrets      bool           `json:"showSecrets"`
	Parts            []snapshotPart `json:"parts"`
}

// skipReason is returned by a part that does not apply, which is not a failure.
type skipReason string

func (s skipReason) Error() string { return string(s) }

// snapshot collects everything into memory first, so that --archive needs no temporary files and a
// destination is only touched once the release is known to exist.
type snapshot struct {
	files map[string][]byte
	parts []snapshotPart
}

// part runs one independent part: its failure is recorded and the snapshot goes on.
func (s *snapshot) part(name string, fn func() error) {
	p := snapshotPart{Name: name, Status: partOK}
	if err := fn(); err != nil {
		var skip skipReason
		if errors.As(err, &skip) {
			p.Status, p.Reason = partSkipped, cleanLine(err.Error())
		} else {
			p.Status, p.Reason = partError, cleanLine(err.Error())
			s.files[name+".error.txt"] = []byte(err.Error() + "\n")
		}
	}
	s.parts = append(s.parts, p)
}

func newSnapshotCommand(o *Options) *cobra.Command {
	var outputDir, archive string
	cmd := &cobra.Command{
		Use:   "snapshot RELEASE",
		Short: "Collect the state of a release into a directory or archive to attach to a ticket",
		Long: `Collect what is needed to debug a release later or elsewhere: the release records (re-creatable with
kubectl create -f records/), history, values (user-supplied and computed), manifests with hooks, live
resources, drift, health, hooks, Flux and Argo CD status, Warning events of the release namespaces, the
pods of the release (including the pods of the Jobs of its CronJobs) with their events, and the whole logs
of their started containers (including the previous run of restarted ones). A log cut off at 1 MiB ends
with a "[helm-debug: log truncated at 1 MiB ...]" line. Flux and Argo CD are looked up by the RELEASE name
in the release namespace. meta.json records the time, versions, cluster, the user the snapshot was
taken as, and the status of every part. A part that fails gets a <part>.error.txt and the rest continues;
the exit code is 0 once the snapshot is written.

Nothing in the cluster is changed. The only non-GET call is a SelfSubjectReview, which stores nothing and
only tells who the snapshot was taken as; if it is refused the user is left out of meta.json.

The snapshot holds release records and values, which may contain secrets (Secret data in the manifests is
masked unless --show-secrets). Everything is written with mode 0600, the directory with 0700, and a
warning is printed to stderr.

The default destination is ./RELEASE-snapshot-<UTC time>. --output-dir needs a missing or empty directory;
--archive FILE writes a .tgz that must not exist yet and nothing else. -o json|yaml prints meta.json.

Permissions: those of the included commands, plus list on the release records (they are listed by label),
list on events and jobs, and pods/log.`,
		Example: `  helm-debug snapshot api -n prod
  helm upgrade ... || { helm-debug snapshot api --archive snapshot.tgz; exit 1; }`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if outputDir != "" && archive != "" {
				return errors.New("--output-dir and --archive cannot be combined")
			}
			name := args[0]
			stamp := o.Now().UTC().Format("20060102T150405Z")
			top := name + "-snapshot-" + stamp
			if outputDir == "" && archive == "" {
				outputDir = top
			}
			if err := checkDestination(outputDir, archive); err != nil {
				return err
			}
			c, err := o.NewClients(o)
			if err != nil {
				return err
			}
			rel, err := c.Store.Revision(name, c.Namespace, 0)
			if err != nil {
				return err
			}
			fmt.Fprintln(o.ErrOut, secretsWarning)

			s := &snapshot{files: map[string][]byte{}}
			s.collect(cmd, o, c, rel)
			meta := s.meta(cmd.Context(), o, c, rel)
			b, err := json.MarshalIndent(meta, "", "  ")
			if err != nil {
				return err
			}
			s.files["meta.json"] = append(b, '\n')

			dest := outputDir
			if archive != "" {
				dest = archive
				err = writeArchive(archive, top, s.files, o.Now())
			} else {
				err = writeDir(outputDir, s.files)
			}
			if err != nil {
				return err
			}
			return o.print(meta, func(w io.Writer) {
				t := newTable(w)
				t.addRaw("PART", "STATUS", "DETAIL")
				for _, p := range meta.Parts {
					t.addRaw(p.Name, p.Status, p.Reason)
				}
				t.flush()
				fmt.Fprintf(w, "\nSnapshot written to %s\n", dest)
			})
		},
	}
	cmd.Flags().StringVar(&outputDir, "output-dir", "", "Write the snapshot to this missing or empty directory (default ./RELEASE-snapshot-<time>)")
	cmd.Flags().StringVar(&archive, "archive", "", "Write the snapshot to this .tgz file, which must not exist, instead of a directory")
	return cmd
}

// checkDestination fails early, before anything is collected.
func checkDestination(dir, archive string) error {
	if archive != "" {
		if _, err := os.Lstat(archive); err == nil {
			return fmt.Errorf("archive %s already exists", archive)
		} else if !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	entries, err := os.ReadDir(dir)
	switch {
	case os.IsNotExist(err):
		return nil
	case err != nil:
		return fmt.Errorf("output directory %s: %w", dir, err)
	case len(entries) > 0:
		return fmt.Errorf("output directory %s is not empty", dir)
	}
	return nil
}

func sortedPaths(files map[string][]byte) []string {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func writeDir(dir string, files map[string][]byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// MkdirAll leaves the mode of an existing directory alone, and the snapshot holds secrets.
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	for _, p := range sortedPaths(files) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return err
		}
		if err := writePrivateFile(full, files[p]); err != nil {
			return fmt.Errorf("writing %s: %w", full, err)
		}
	}
	return nil
}

func writeArchive(path, top string, files map[string][]byte, now time.Time) (err error) {
	// O_EXCL: the file was absent when checked, but must never be replaced.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("archive %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	zw := gzip.NewWriter(f)
	tw := tar.NewWriter(zw)
	for _, p := range sortedPaths(files) {
		h := &tar.Header{Name: top + "/" + p, Mode: 0o600, Size: int64(len(files[p])), ModTime: now, Typeflag: tar.TypeReg}
		if err = tw.WriteHeader(h); err != nil {
			break
		}
		if _, err = tw.Write(files[p]); err != nil {
			break
		}
	}
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = zw.Close()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("archive %s: %w", path, err)
	}
	return nil
}

// collect runs every part in the order they appear in meta.json.
func (s *snapshot) collect(cmd *cobra.Command, o *Options, c *Clients, rel *rspb.Release) {
	ctx := cmd.Context()
	s.part("records", func() error { return s.records(ctx, c, rel.Name) })

	cmds := []struct {
		file string
		args []string
	}{
		{"history.json", []string{"history", rel.Name}},
		{"values.json", []string{"values", rel.Name}},
		{"values-all.json", []string{"values", rel.Name, "--all"}},
		{"manifests.yaml", []string{"manifests", rel.Name, "--hooks"}},
		{"resources.json", []string{"resources", rel.Name}},
		{"drift.json", []string{"drift", rel.Name}},
		{"health.json", []string{"health", rel.Name}},
		{"hooks.json", []string{"hooks", rel.Name}},
		{"flux.json", []string{"flux", "status", rel.Name}},
		{"argo.json", []string{"argo", "resources", rel.Name}},
	}
	for _, sc := range cmds {
		part := strings.TrimSuffix(sc.file, filepath.Ext(sc.file))
		s.part(part, func() error {
			out, err := runChild(ctx, o, c, sc.file, sc.args)
			if err != nil {
				// Flux and Argo CD commands fail when the tool is not in use for this release, which is not a fault.
				if (part == "flux" || part == "argo") && toolNotInUse(part, err.Error()) {
					return skipReason(err.Error())
				}
				return err
			}
			s.files[sc.file] = out
			return nil
		})
	}

	objs := helm.Objects(rel)
	s.part("events", func() error { return s.events(ctx, c, rel, objs) })
	var pods []corev1.Pod
	s.part("pods", func() error {
		var err error
		pods, err = s.pods(cmd, c, rel, objs)
		return err
	})
	s.part("logs", func() error { return s.logs(ctx, c, pods) })
}

// toolNotInUse matches only the messages the flux and argo commands give for a missing CRD or a missing
// object, so that any other failure (an API error that merely mentions "not found") stays an error.
func toolNotInUse(part, msg string) bool {
	if part == "flux" {
		return (strings.HasPrefix(msg, "the HelmRelease CRD (") && strings.HasSuffix(msg, ") is not installed in the cluster")) ||
			(strings.HasPrefix(msg, "helmrelease ") && strings.HasSuffix(msg, " not found"))
	}
	return msg == "the Application CRD (argoproj.io) is not installed in the cluster" ||
		(strings.HasPrefix(msg, "application ") && strings.HasSuffix(msg, " not found"))
}

// runChild runs an existing command in-process on the same clients and returns its output. ErrProblems is
// not a failure: the command found something to report, and that is the valuable output.
func runChild(ctx context.Context, o *Options, c *Clients, file string, args []string) ([]byte, error) {
	// The child root command resets the global slog default to its own (discarded) stderr.
	defer slog.SetDefault(slog.Default())
	child := *o
	var out bytes.Buffer
	child.Out, child.ErrOut = &out, io.Discard
	child.NewClients = func(*Options) (*Clients, error) { return c, nil }
	cmd := NewRootCommand(&child)
	// NewRootCommand registers flags that reset these to their defaults, so they are set afterwards.
	child.Output, child.ShowSecrets, child.Verbose = "json", o.ShowSecrets, false
	if strings.HasSuffix(file, ".yaml") {
		child.Output = "table"
	}
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(ctx); err != nil && !errors.Is(err, ErrProblems) {
		return nil, err
	}
	return out.Bytes(), nil
}

// records writes the release record objects so that kubectl create -f can re-create them.
func (s *snapshot) records(ctx context.Context, c *Clients, release string) error {
	opts := metav1.ListOptions{LabelSelector: "owner=helm,name=" + release}
	var objs []runtime.Object
	if c.Store.Driver == helm.StorageConfigMap {
		l, err := c.Store.Kube.CoreV1().ConfigMaps(c.Namespace).List(ctx, opts)
		if err != nil {
			return err
		}
		for i := range l.Items {
			l.Items[i].TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}
			objs = append(objs, &l.Items[i])
		}
	} else {
		l, err := c.Store.Kube.CoreV1().Secrets(c.Namespace).List(ctx, opts)
		if err != nil {
			return err
		}
		for i := range l.Items {
			l.Items[i].TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
			objs = append(objs, &l.Items[i])
		}
	}
	for _, obj := range objs {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return err
		}
		u := &unstructured.Unstructured{Object: m}
		for _, k := range []string{"resourceVersion", "uid", "creationTimestamp", "managedFields", "generation", "selfLink"} {
			unstructured.RemoveNestedField(m, "metadata", k)
		}
		b, err := yaml.Marshal(m)
		if err != nil {
			return err
		}
		s.files["records/"+u.GetName()+".yaml"] = b
	}
	return nil
}

func jsonFile(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	return append(b, '\n'), err
}

// events writes the Warning events of every namespace the release has objects in.
func (s *snapshot) events(ctx context.Context, c *Clients, rel *rspb.Release, objs []helm.Object) error {
	seen := map[string]bool{rel.Namespace: true}
	for _, obj := range objs {
		if obj.Namespace != "" {
			seen[obj.Namespace] = true
		}
	}
	namespaces := make([]string, 0, len(seen))
	for ns := range seen {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	events := []map[string]any{}
	var errs []error
	for _, ns := range namespaces {
		items, err := c.Cluster.ListWarningEvents(ctx, ns)
		if err != nil {
			errs = append(errs, fmt.Errorf("namespace %s: %w", ns, err))
			continue
		}
		for _, it := range items {
			events = append(events, it.Object)
		}
	}
	b, err := jsonFile(events)
	if err != nil {
		return err
	}
	s.files["events.json"] = b
	return errors.Join(errs...)
}

// workloadKinds are the objects whose pods belong to the release.
var workloadKinds = map[kindKey]schema.GroupVersionResource{
	{"apps/v1", "Deployment"}:  workloadGVR[kindKey{"apps/v1", "Deployment"}],
	{"apps/v1", "StatefulSet"}: workloadGVR[kindKey{"apps/v1", "StatefulSet"}],
	{"apps/v1", "DaemonSet"}:   workloadGVR[kindKey{"apps/v1", "DaemonSet"}],
	{"apps/v1", "ReplicaSet"}:  {Group: "apps", Version: "v1", Resource: "replicasets"},
	{"batch/v1", "Job"}:        workloadGVR[kindKey{"batch/v1", "Job"}],
	{"v1", "Pod"}:              workloadGVR[kindKey{"v1", "Pod"}],
}

// pods writes the pods of the release's workloads and hooks, with their events. Errors are collected so that
// one failing workload does not hide the pods of the others.
func (s *snapshot) pods(cmd *cobra.Command, c *Clients, rel *rspb.Release, objs []helm.Object) ([]corev1.Pod, error) {
	ctx := cmd.Context()
	found := map[string]corev1.Pod{}
	var errs []error
	for _, obj := range objs {
		ns := obj.Namespace
		if ns == "" {
			ns = rel.Namespace
		}
		if obj.APIVersion == "batch/v1" && obj.Kind == "CronJob" {
			items, err := s.cronJobPods(cmd, c, ns, obj.Name)
			if err != nil {
				errs = append(errs, fmt.Errorf("CronJob %s/%s: %w", ns, obj.Name, err))
			}
			for _, p := range items {
				found[p.Namespace+"/"+p.Name] = p
			}
			continue
		}
		gvr, ok := workloadKinds[kindKey{obj.APIVersion, obj.Kind}]
		if !ok {
			continue
		}
		live := c.Cluster.Get(ctx, kube.Resolved{GVR: gvr, Kind: obj.Kind, Namespaced: true}, ns, obj.Name)
		switch live.Status {
		case kube.StatusPresent:
		case kube.StatusError:
			errs = append(errs, fmt.Errorf("%s %s/%s: %s", obj.Kind, ns, obj.Name, live.Error))
			continue
		default:
			continue
		}
		var items []corev1.Pod
		if obj.Kind == "Pod" {
			items = podsFrom([]unstructured.Unstructured{*live.Object})
		} else {
			m, ok, _ := unstructured.NestedMap(live.Object.Object, "spec", "selector")
			if !ok {
				continue
			}
			var sel metav1.LabelSelector
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, &sel); err != nil {
				errs = append(errs, fmt.Errorf("%s %s/%s: %w", obj.Kind, ns, obj.Name, err))
				continue
			}
			var err error
			if items, err = selectorPods(cmd, c, ns, &sel); err != nil {
				errs = append(errs, fmt.Errorf("%s %s/%s: %w", obj.Kind, ns, obj.Name, err))
				continue
			}
		}
		for _, p := range items {
			found[p.Namespace+"/"+p.Name] = p
		}
	}
	keys := make([]string, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pods := make([]corev1.Pod, 0, len(keys))
	for _, k := range keys {
		p := found[k]
		p.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
		p.ManagedFields = nil
		pods = append(pods, p)
		b, err := jsonFile(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		s.files["pods/"+k+".json"] = b
		events, err := c.Cluster.ListObjectEvents(ctx, p.Namespace, "Pod", p.Name)
		if err != nil {
			errs = append(errs, fmt.Errorf("events of pod %s: %w", k, err))
			continue
		}
		list := []map[string]any{}
		for _, e := range events {
			list = append(list, e.Object)
		}
		if b, err = jsonFile(list); err != nil {
			errs = append(errs, err)
			continue
		}
		s.files["pods/"+k+".events.json"] = b
	}
	return pods, errors.Join(errs...)
}

// cronJobPods returns the pods of the Jobs a CronJob has created, found by their owner reference.
func (s *snapshot) cronJobPods(cmd *cobra.Command, c *Clients, ns, name string) ([]corev1.Pod, error) {
	jobs, err := c.Cluster.ListJobs(cmd.Context(), ns)
	if err != nil {
		return nil, fmt.Errorf("listing jobs: %w", err)
	}
	var pods []corev1.Pod
	var errs []error
	for _, j := range jobs {
		owned := false
		for _, ref := range j.GetOwnerReferences() {
			if ref.Kind == "CronJob" && ref.Name == name {
				owned = true
			}
		}
		if !owned {
			continue
		}
		m, ok, _ := unstructured.NestedMap(j.Object, "spec", "selector")
		if !ok {
			continue
		}
		var sel metav1.LabelSelector
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, &sel); err != nil {
			errs = append(errs, fmt.Errorf("job %s/%s: %w", ns, j.GetName(), err))
			continue
		}
		items, err := selectorPods(cmd, c, ns, &sel)
		if err != nil {
			errs = append(errs, fmt.Errorf("job %s/%s: %w", ns, j.GetName(), err))
			continue
		}
		pods = append(pods, items...)
	}
	return pods, errors.Join(errs...)
}

// truncatedLogMarker ends a log that hit the read limit.
const truncatedLogMarker = "[helm-debug: log truncated at 1 MiB; the end of the log is missing]"

// logs writes the whole log of every container that has started, and of the previous run when it restarted.
func (s *snapshot) logs(ctx context.Context, c *Clients, pods []corev1.Pod) error {
	if c.Logs == nil {
		return skipReason("no log reader")
	}
	var errs []error
	read := func(p corev1.Pod, container string, previous bool) {
		path := "logs/" + p.Namespace + "/" + p.Name + "/" + container
		if previous {
			path += ".previous"
		}
		text, err := c.Logs(ctx, p.Namespace, p.Name, container, 0, previous)
		if err != nil {
			s.files[path+".log.error.txt"] = []byte(err.Error() + "\n")
			errs = append(errs, fmt.Errorf("%s: %w", strings.TrimPrefix(path, "logs/"), err))
			return
		}
		content := stripUnsafe(text)
		if len(text) >= kube.MaxLogBytes {
			if !strings.HasSuffix(content, "\n") {
				content += "\n"
			}
			content += truncatedLogMarker + "\n"
		}
		s.files[path+".log"] = []byte(content)
	}
	for _, p := range pods {
		statuses := append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...)
		for _, cs := range statuses {
			if cs.State.Running == nil && cs.State.Terminated == nil && cs.RestartCount == 0 {
				continue // never started: there is no log to read
			}
			read(p, cs.Name, false)
			if cs.RestartCount > 0 {
				read(p, cs.Name, true)
			}
		}
	}
	return errors.Join(errs...)
}

// meta describes the snapshot. Anything the cluster will not tell is left out rather than failing.
func (s *snapshot) meta(ctx context.Context, o *Options, c *Clients, rel *rspb.Release) snapshotMeta {
	m := snapshotMeta{
		HelmDebugVersion: Version, Time: o.Now().UTC().Format(time.RFC3339), Release: rel.Name, Namespace: rel.Namespace,
		Revision: rel.Version, Storage: c.Store.Driver, Context: contextName(o), ShowSecrets: o.ShowSecrets, Parts: s.parts,
	}
	if v, err := c.Cluster.Discovery.ServerVersion(); err == nil {
		m.Server = v.GitVersion
	}
	// A SelfSubjectReview create stores nothing; it is the only way to ask the API who we are.
	if r, err := c.Store.Kube.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{}); err == nil {
		m.User, m.Groups = r.Status.UserInfo.Username, r.Status.UserInfo.Groups
	}
	return m
}

func contextName(o *Options) string {
	if o.Flags == nil {
		return ""
	}
	if o.Flags.Context != nil && *o.Flags.Context != "" {
		return *o.Flags.Context
	}
	raw, err := o.Flags.ToRawKubeConfigLoader().RawConfig()
	if err != nil {
		return ""
	}
	return raw.CurrentContext
}
