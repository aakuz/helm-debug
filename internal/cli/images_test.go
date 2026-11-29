package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/release/common"
	rspb "helm.sh/helm/v4/pkg/release/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/aakuz/helm-debug/internal/helm"
)

// Fixtures for `images` (issue #53). Names carry an imgFix prefix so they do not clash with the command's own.

// imgFixKinds are served by the fake API server so the workloads resolve however the command maps kinds
// (Deployment and Job are in kinds already).
var imgFixKinds = []kindInfo{
	{schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}, "statefulsets", true},
	{schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DaemonSet"}, "daemonsets", true},
	{schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "ReplicaSet"}, "replicasets", true},
	podKind,
}

var imgFixAPIVersion = map[string]string{
	"Deployment": "apps/v1", "StatefulSet": "apps/v1", "DaemonSet": "apps/v1", "ReplicaSet": "apps/v1",
	"Job": "batch/v1", "Pod": "v1",
}

// imgFixDigest is a full sha256 digest starting with the 12 hex characters the table shows.
func imgFixDigest(prefix string) string {
	return "sha256:" + prefix + strings.Repeat("0", 64-len(prefix))
}

var (
	imgFixDigestA = imgFixDigest("aaaaaaaaaaaa")
	imgFixDigestB = imgFixDigest("bbbbbbbbbbbb")
)

// imgFixCtr is a container: in a manifest only name and image count; in a pod image is the spec image,
// statusImage (defaults to image) what the kubelet reports and digest the one in status imageID (empty: not reported).
type imgFixCtr struct {
	name, image, digest, statusImage string
}

func imgFixC(name, image, digest string) imgFixCtr {
	return imgFixCtr{name: name, image: image, digest: digest}
}

func imgFixMarshal(t *testing.T, obj map[string]any) string {
	t.Helper()
	b, err := yaml.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func imgFixSpecList(cs []imgFixCtr) []any {
	l := []any{}
	for _, c := range cs {
		l = append(l, map[string]any{"name": c.name, "image": c.image})
	}
	return l
}

// imgFixDoc is a manifest document of a workload of release prod/api with the given containers.
func imgFixDoc(t *testing.T, kind, name string, init, ctrs []imgFixCtr) string {
	t.Helper()
	podSpec := map[string]any{"containers": imgFixSpecList(ctrs)}
	if len(init) > 0 {
		podSpec["initContainers"] = imgFixSpecList(init)
	}
	spec := map[string]any{"template": map[string]any{"spec": podSpec}}
	if kind == "Pod" {
		spec = podSpec
	}
	return imgFixMarshal(t, map[string]any{
		"apiVersion": imgFixAPIVersion[kind], "kind": kind,
		"metadata": map[string]any{"name": name},
		"spec":     spec,
	})
}

// imgFixRelease stores revision version of release prod/api whose manifest is docs.
func imgFixRelease(c *cluster, version int, docs ...string) {
	c.t.Helper()
	c.release("api", "prod", version, common.StatusDeployed, "---\n"+strings.Join(docs, "---\n"))
}

// imgFixCluster is a fake cluster with revision 1 of prod/api holding docs.
func imgFixCluster(t *testing.T, docs ...string) *cluster {
	t.Helper()
	c := newCluster(t)
	c.extraKinds = imgFixKinds
	imgFixRelease(c, 1, docs...)
	return c
}

// imgFixLive adds a live workload in prod selecting pods by selector. Its template names an image no
// manifest declares: the declared image must come from the release manifest.
func imgFixLive(c *cluster, kind, name string, selector map[string]any, status map[string]any) {
	c.t.Helper()
	obj := map[string]any{
		"apiVersion": imgFixAPIVersion[kind], "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": "prod", "uid": "uid-" + name},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": selector},
			"template": map[string]any{
				"metadata": map[string]any{"labels": selector},
				"spec":     map[string]any{"containers": []any{map[string]any{"name": "app", "image": "live-template-only:0"}}},
			},
		},
	}
	if status != nil {
		obj["status"] = status
	}
	c.yaml(imgFixMarshal(c.t, obj))
}

func imgFixStatusList(cs []imgFixCtr) []any {
	l := []any{}
	for _, c := range cs {
		img := c.statusImage
		if img == "" {
			img = c.image
		}
		id := ""
		if c.digest != "" {
			id = "docker-pullable://registry.example/img@" + c.digest
		}
		l = append(l, map[string]any{
			"name": c.name, "image": img, "imageID": id, "ready": true, "restartCount": 0,
			"state": map[string]any{"running": map[string]any{"startedAt": "2026-10-18T10:00:00Z"}},
		})
	}
	return l
}

// imgFixPod adds a running pod in prod.
func imgFixPod(c *cluster, name string, labels map[string]any, init, ctrs []imgFixCtr) {
	c.t.Helper()
	spec := map[string]any{"containers": imgFixSpecList(ctrs)}
	status := map[string]any{"phase": "Running", "containerStatuses": imgFixStatusList(ctrs)}
	if len(init) > 0 {
		spec["initContainers"] = imgFixSpecList(init)
		status["initContainerStatuses"] = imgFixStatusList(init)
	}
	c.yaml(imgFixMarshal(c.t, map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": "prod", "labels": labels},
		"spec":     spec,
		"status":   status,
	}))
}

// imgFixRS adds a ReplicaSet of Deployment owner whose pods carry app and pod-template-hash hash.
func imgFixRS(c *cluster, name, owner, app, hash, revision string) {
	c.t.Helper()
	labels := map[string]any{"app": app, "pod-template-hash": hash}
	c.yaml(imgFixMarshal(c.t, map[string]any{
		"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"metadata": map[string]any{
			"name": name, "namespace": "prod", "labels": labels,
			"annotations":     map[string]any{"deployment.kubernetes.io/revision": revision},
			"ownerReferences": []any{map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": owner, "uid": "uid-" + owner, "controller": true}},
		},
		"spec": map[string]any{"selector": map[string]any{"matchLabels": labels}},
	}))
}

func imgFixApp(app string) map[string]any { return map[string]any{"app": app} }

func imgFixHashed(app, hash string) map[string]any {
	return map[string]any{"app": app, "pod-template-hash": hash}
}

func imgFixSTSPod(app, hash string) map[string]any {
	return map[string]any{"app": app, "controller-revision-hash": hash}
}

// imgFixRun runs the CLI; react, when set, installs reactors on the fake dynamic client.
func imgFixRun(t *testing.T, c *cluster, react func(*dynamicfake.FakeDynamicClient), args ...string) (string, error) {
	t.Helper()
	if react == nil {
		return run(t, c, "prod", args...)
	}
	var out, errOut bytes.Buffer
	o := NewOptions()
	o.Out, o.ErrOut, o.Now = &out, &errOut, func() time.Time { return now }
	o.NewClients = func(*Options) (*Clients, error) {
		cl := c.clients("prod")
		react(cl.Cluster.Dynamic.(*dynamicfake.FakeDynamicClient))
		return cl, nil
	}
	cmd := NewRootCommand(o)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

func imgFixFail(verb, resource, msg string) func(*dynamicfake.FakeDynamicClient) {
	return func(dc *dynamicfake.FakeDynamicClient) {
		dc.PrependReactor(verb, resource, func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New(msg)
		})
	}
}

// imgFixResult is `images -o json` as the tests read it.
type imgFixResult struct {
	Release   string           `json:"release"`
	Namespace string           `json:"namespace"`
	Revision  int              `json:"revision"`
	Workloads []imgFixWorkload `json:"workloads"`
}

type imgFixWorkload struct {
	Kind       string            `json:"kind"`
	Namespace  string            `json:"namespace"`
	Name       string            `json:"name"`
	Status     string            `json:"status"`
	Warning    string            `json:"warning"`
	Error      string            `json:"error"`
	Containers []imgFixContainer `json:"containers"`
}

type imgFixContainer struct {
	Name     string        `json:"name"`
	Init     bool          `json:"init"`
	Declared string        `json:"declared"`
	Mutable  string        `json:"mutable"`
	Mismatch bool          `json:"mismatch"`
	Running  []imgFixGroup `json:"running"`
}

type imgFixGroup struct {
	Image    string `json:"image"`
	Digest   string `json:"digest"`
	Pods     int    `json:"pods"`
	Outdated int    `json:"outdated"`
	Mismatch bool   `json:"mismatch"`
}

func imgFixDecode(t *testing.T, out string) imgFixResult {
	t.Helper()
	var res imgFixResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decoding %q: %v", out, err)
	}
	return res
}

// imgFixOnly returns the single container of the single workload.
func imgFixOnly(t *testing.T, res imgFixResult) (imgFixWorkload, imgFixContainer) {
	t.Helper()
	if len(res.Workloads) != 1 || len(res.Workloads[0].Containers) != 1 {
		t.Fatalf("want one workload with one container, got %+v", res.Workloads)
	}
	return res.Workloads[0], res.Workloads[0].Containers[0]
}

func imgFixWantRunning(t *testing.T, ctr imgFixContainer, want ...imgFixGroup) {
	t.Helper()
	if len(ctr.Running) != len(want) {
		t.Fatalf("container %s running = %+v, want %+v", ctr.Name, ctr.Running, want)
	}
	for i := range want {
		if ctr.Running[i] != want[i] {
			t.Errorf("container %s running[%d] = %+v, want %+v", ctr.Name, i, ctr.Running[i], want[i])
		}
	}
}

func TestImages(t *testing.T) {
	t.Parallel()
	apiDoc := func(t *testing.T, image string) string {
		return imgFixDoc(t, "Deployment", "api", nil, []imgFixCtr{{name: "app", image: image}})
	}
	// liveAPI adds the live Deployment api and its only ReplicaSet (revision 1, hash h1).
	liveAPI := func(c *cluster) {
		imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
		imgFixRS(c, "api-h1", "api", "api", "h1", "1")
	}
	apiPod := func(c *cluster, name, image, digest string) {
		imgFixPod(c, name, imgFixHashed("api", "h1"), nil, []imgFixCtr{imgFixC("app", image, digest)})
	}
	pinned := "nginx:1.25@" + imgFixDigestA

	tests := []struct {
		name     string
		docs     func(t *testing.T) []string
		setup    func(c *cluster)
		react    func(*dynamicfake.FakeDynamicClient)
		problems bool
		check    func(t *testing.T, res imgFixResult)
	}{
		{
			name: "all pods run the declared image",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", "nginx:1.25", imgFixDigestA)
				apiPod(c, "api-2", "nginx:1.25", imgFixDigestA)
				imgFixPod(c, "web-1", imgFixApp("web"), nil, []imgFixCtr{imgFixC("app", "other:1", imgFixDigestB)}) // not selected
			},
			check: func(t *testing.T, res imgFixResult) {
				if res.Release != "api" || res.Namespace != "prod" || res.Revision != 1 {
					t.Errorf("header = %s/%s r%d", res.Namespace, res.Release, res.Revision)
				}
				w, ctr := imgFixOnly(t, res)
				if w.Kind != "Deployment" || w.Namespace != "prod" || w.Name != "api" || w.Status != "present" || w.Warning != "" || w.Error != "" {
					t.Errorf("workload = %+v", w)
				}
				if ctr.Name != "app" || ctr.Init || ctr.Declared != "nginx:1.25" || ctr.Mutable != "" || ctr.Mismatch {
					t.Errorf("container = %+v", ctr)
				}
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 2})
			},
		},
		{
			name: "pod with a different image is a mismatch",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", "nginx:1.25", imgFixDigestA)
				apiPod(c, "api-2", "nginx:1.24", imgFixDigestB)
			},
			problems: true,
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if !ctr.Mismatch {
					t.Errorf("container mismatch = false")
				}
				// Equal pod counts: sorted by image.
				imgFixWantRunning(t, ctr,
					imgFixGroup{Image: "nginx:1.24", Digest: imgFixDigestB, Pods: 1, Mismatch: true},
					imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "names equal after normalisation are not a mismatch",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", "docker.io/library/nginx:1.25", imgFixDigestA)
				apiPod(c, "api-2", "docker.io/library/nginx:1.25", imgFixDigestA)
				apiPod(c, "api-3", "index.docker.io/library/nginx:1.25", imgFixDigestA)
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if ctr.Mismatch || ctr.Mutable != "" {
					t.Errorf("container = %+v", ctr)
				}
				imgFixWantRunning(t, ctr,
					imgFixGroup{Image: "docker.io/library/nginx:1.25", Digest: imgFixDigestA, Pods: 2},
					imgFixGroup{Image: "index.docker.io/library/nginx:1.25", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "group image is the pod spec image, not the reported one",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				liveAPI(c)
				imgFixPod(c, "api-1", imgFixHashed("api", "h1"), nil,
					[]imgFixCtr{{name: "app", image: "nginx:1.25", digest: imgFixDigestA, statusImage: "docker.io/library/nginx:1.25"}})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "digest-pinned image running another digest is a mismatch",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, pinned)} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", pinned, imgFixDigestB)
			},
			problems: true,
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if !ctr.Mismatch || ctr.Declared != pinned || ctr.Mutable != "" {
					t.Errorf("container = %+v", ctr)
				}
				imgFixWantRunning(t, ctr, imgFixGroup{Image: pinned, Digest: imgFixDigestB, Pods: 1, Mismatch: true})
			},
		},
		{
			name: "digest-pinned image running that digest",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, pinned)} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", pinned, imgFixDigestA)
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: pinned, Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "digest-pinned image with no digest reported yet",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, pinned)} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", pinned, "")
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: pinned, Pods: 1})
			},
		},
		{
			name: "latest tag is mutable but not a problem",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:latest")} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", "nginx:latest", imgFixDigestA)
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if ctr.Mutable != "latest tag" || ctr.Mismatch {
					t.Errorf("container = %+v", ctr)
				}
			},
		},
		{
			name: "no tag is mutable and equals latest",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx")} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", "nginx", imgFixDigestA)
				apiPod(c, "api-2", "nginx:latest", imgFixDigestA)
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if ctr.Mutable != "no tag" || ctr.Mismatch {
					t.Errorf("container = %+v", ctr)
				}
				for _, g := range ctr.Running {
					if g.Mismatch {
						t.Errorf("group %+v is a mismatch", g)
					}
				}
			},
		},
		{
			name: "same tag with two digests is mutable but not a problem",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", "nginx:1.25", imgFixDigestB)
				apiPod(c, "api-2", "nginx:1.25", imgFixDigestA)
				apiPod(c, "api-3", "nginx:1.25", imgFixDigestB)
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if ctr.Mutable != "digests differ" || ctr.Mismatch {
					t.Errorf("container = %+v", ctr)
				}
				imgFixWantRunning(t, ctr,
					imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestB, Pods: 2},
					imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "digests of mismatched images do not make the tag mutable",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", "nginx:1.25", imgFixDigestA)
				apiPod(c, "api-2", "nginx:1.24", imgFixDigestB)
			},
			problems: true,
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if ctr.Mutable != "" {
					t.Errorf("mutable = %q, want none", ctr.Mutable)
				}
			},
		},
		{
			name: "two digests of a latest tag report both",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:latest")} },
			setup: func(c *cluster) {
				liveAPI(c)
				apiPod(c, "api-1", "nginx:latest", imgFixDigestA)
				apiPod(c, "api-2", "nginx:latest", imgFixDigestB)
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if !strings.Contains(ctr.Mutable, "digests differ") || !strings.Contains(ctr.Mutable, "latest tag") || !strings.Contains(ctr.Mutable, ", ") {
					t.Errorf("mutable = %q, want digests differ and latest tag joined with \", \"", ctr.Mutable)
				}
			},
		},
		{
			name: "statefulset pods off the update revision are not rolled out",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "StatefulSet", "db", nil, []imgFixCtr{{name: "pg", image: "postgres:16"}})}
			},
			setup: func(c *cluster) {
				imgFixLive(c, "StatefulSet", "db", imgFixApp("db"), map[string]any{"updateRevision": "db-2", "currentRevision": "db-1"})
				imgFixPod(c, "db-0", imgFixSTSPod("db", "db-2"), nil, []imgFixCtr{imgFixC("pg", "postgres:16", imgFixDigestA)})
				imgFixPod(c, "db-1", imgFixSTSPod("db", "db-1"), nil, []imgFixCtr{imgFixC("pg", "postgres:16", imgFixDigestA)})
			},
			problems: true,
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "postgres:16", Digest: imgFixDigestA, Pods: 2, Outdated: 1})
			},
		},
		{
			name: "statefulset pods on the update revision",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "StatefulSet", "db", nil, []imgFixCtr{{name: "pg", image: "postgres:16"}})}
			},
			setup: func(c *cluster) {
				imgFixLive(c, "StatefulSet", "db", imgFixApp("db"), map[string]any{"updateRevision": "db-2", "currentRevision": "db-2"})
				imgFixPod(c, "db-0", imgFixSTSPod("db", "db-2"), nil, []imgFixCtr{imgFixC("pg", "postgres:16", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "postgres:16", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "statefulset without update revision counts nothing as outdated",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "StatefulSet", "db", nil, []imgFixCtr{{name: "pg", image: "postgres:16"}})}
			},
			setup: func(c *cluster) {
				imgFixLive(c, "StatefulSet", "db", imgFixApp("db"), map[string]any{})
				imgFixPod(c, "db-0", imgFixSTSPod("db", "db-1"), nil, []imgFixCtr{imgFixC("pg", "postgres:16", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "postgres:16", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "deployment pods of an old replicaset are not rolled out",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
				imgFixRS(c, "api-old", "api", "api", "old", "1")
				imgFixRS(c, "api-new", "api", "api", "new", "2")
				imgFixRS(c, "api2-other", "api2", "api", "other", "5") // matches the selector, owned by another Deployment
				for _, p := range []struct{ name, hash string }{{"api-a", "new"}, {"api-b", "new"}, {"api-c", "old"}} {
					imgFixPod(c, p.name, imgFixHashed("api", p.hash), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
				}
			},
			problems: true,
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 3, Outdated: 1})
			},
		},
		{
			name: "replicaset revisions compare as numbers",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
				imgFixRS(c, "api-old", "api", "api", "old", "9")
				imgFixRS(c, "api-new", "api", "api", "new", "10")
				for _, p := range []struct{ name, hash string }{{"api-a", "new"}, {"api-b", "new"}, {"api-c", "old"}} {
					imgFixPod(c, p.name, imgFixHashed("api", p.hash), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
				}
			},
			problems: true,
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 3, Outdated: 1})
			},
		},
		{
			name: "deployment pods all on the newest replicaset",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
				imgFixRS(c, "api-old", "api", "api", "old", "1")
				imgFixRS(c, "api-new", "api", "api", "new", "2")
				imgFixPod(c, "api-a", imgFixHashed("api", "new"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "replicaset list error is a warning, not a problem",
			docs: func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: func(c *cluster) {
				imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
				imgFixRS(c, "api-old", "api", "api", "old", "1")
				imgFixRS(c, "api-new", "api", "api", "new", "2")
				imgFixPod(c, "api-c", imgFixHashed("api", "old"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			react: imgFixFail("list", "replicasets", "replicasets.apps is forbidden"),
			check: func(t *testing.T, res imgFixResult) {
				w, ctr := imgFixOnly(t, res)
				if w.Status != "present" || !strings.Contains(w.Warning, "forbidden") {
					t.Errorf("workload = %+v, want a warning naming the error", w)
				}
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "init containers come first and are matched in initContainerStatuses",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "Deployment", "api",
					[]imgFixCtr{{name: "migrate", image: "busybox:1.36"}},
					[]imgFixCtr{{name: "app", image: "nginx:1.25"}})}
			},
			setup: func(c *cluster) {
				liveAPI(c)
				imgFixPod(c, "api-1", imgFixHashed("api", "h1"),
					[]imgFixCtr{imgFixC("migrate", "busybox:1.36", imgFixDigestB)},
					[]imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				if len(res.Workloads) != 1 || len(res.Workloads[0].Containers) != 2 {
					t.Fatalf("want one workload with two containers, got %+v", res.Workloads)
				}
				initC, app := res.Workloads[0].Containers[0], res.Workloads[0].Containers[1]
				if initC.Name != "migrate" || !initC.Init || initC.Declared != "busybox:1.36" || initC.Mismatch {
					t.Errorf("init container = %+v", initC)
				}
				if app.Name != "app" || app.Init || app.Declared != "nginx:1.25" {
					t.Errorf("container = %+v", app)
				}
				imgFixWantRunning(t, initC, imgFixGroup{Image: "busybox:1.36", Digest: imgFixDigestB, Pods: 1})
				imgFixWantRunning(t, app, imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "init container with a different image is a mismatch",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "Deployment", "api",
					[]imgFixCtr{{name: "migrate", image: "busybox:1.36"}},
					[]imgFixCtr{{name: "app", image: "nginx:1.25"}})}
			},
			setup: func(c *cluster) {
				liveAPI(c)
				imgFixPod(c, "api-1", imgFixHashed("api", "h1"),
					[]imgFixCtr{imgFixC("migrate", "busybox:1.35", imgFixDigestB)},
					[]imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			problems: true,
			check: func(t *testing.T, res imgFixResult) {
				if len(res.Workloads) != 1 || len(res.Workloads[0].Containers) != 2 {
					t.Fatalf("want one workload with two containers, got %+v", res.Workloads)
				}
				if c := res.Workloads[0].Containers[0]; !c.Init || !c.Mismatch {
					t.Errorf("init container = %+v, want a mismatch", c)
				}
				if c := res.Workloads[0].Containers[1]; c.Mismatch {
					t.Errorf("container = %+v, want no mismatch", c)
				}
			},
		},
		{
			name:     "absent workload is a problem",
			docs:     func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup:    func(*cluster) {},
			problems: true,
			check: func(t *testing.T, res imgFixResult) {
				if len(res.Workloads) != 1 || res.Workloads[0].Status != "absent" {
					t.Fatalf("workloads = %+v, want one absent", res.Workloads)
				}
			},
		},
		{
			name:     "workload read error is a problem",
			docs:     func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup:    liveAPI,
			react:    imgFixFail("get", "deployments", `deployments.apps "api" is forbidden`),
			problems: true,
			check: func(t *testing.T, res imgFixResult) {
				if len(res.Workloads) != 1 {
					t.Fatalf("workloads = %+v", res.Workloads)
				}
				if w := res.Workloads[0]; w.Status != "error" || !strings.Contains(w.Error, "forbidden") {
					t.Errorf("workload = %+v, want status error with the error text", w)
				}
			},
		},
		{
			name:  "workload with zero pods",
			docs:  func(t *testing.T) []string { return []string{apiDoc(t, "nginx:1.25")} },
			setup: liveAPI,
			check: func(t *testing.T, res imgFixResult) {
				w, ctr := imgFixOnly(t, res)
				if w.Status != "present" || ctr.Declared != "nginx:1.25" || len(ctr.Running) != 0 {
					t.Errorf("workload = %+v", w)
				}
			},
		},
		{
			name: "pod kind is its own pod",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "Pod", "debug", nil, []imgFixCtr{{name: "main", image: "busybox:1.36"}})}
			},
			setup: func(c *cluster) {
				imgFixPod(c, "debug", imgFixApp("debug"), nil, []imgFixCtr{imgFixC("main", "busybox:1.36", imgFixDigestA)})
				imgFixPod(c, "debug-2", imgFixApp("debug"), nil, []imgFixCtr{imgFixC("main", "busybox:1.36", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				w, ctr := imgFixOnly(t, res)
				if w.Kind != "Pod" || w.Status != "present" {
					t.Errorf("workload = %+v", w)
				}
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "busybox:1.36", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "daemonset",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "DaemonSet", "agent", nil, []imgFixCtr{{name: "agent", image: "agent:2"}})}
			},
			setup: func(c *cluster) {
				imgFixLive(c, "DaemonSet", "agent", imgFixApp("agent"), nil)
				imgFixPod(c, "agent-a", imgFixApp("agent"), nil, []imgFixCtr{imgFixC("agent", "agent:2", imgFixDigestA)})
				imgFixPod(c, "agent-b", imgFixApp("agent"), nil, []imgFixCtr{imgFixC("agent", "agent:2", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "agent:2", Digest: imgFixDigestA, Pods: 2})
			},
		},
		{
			name: "job",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "Job", "migrate", nil, []imgFixCtr{{name: "migrate", image: "migrate:3"}})}
			},
			setup: func(c *cluster) {
				sel := map[string]any{"batch.kubernetes.io/controller-uid": "u1"}
				imgFixLive(c, "Job", "migrate", sel, nil)
				imgFixPod(c, "migrate-x", sel, nil, []imgFixCtr{imgFixC("migrate", "migrate:3", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "migrate:3", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "replicaset",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "ReplicaSet", "rs", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}})}
			},
			setup: func(c *cluster) {
				imgFixLive(c, "ReplicaSet", "rs", imgFixApp("rs"), nil)
				imgFixPod(c, "rs-a", imgFixApp("rs"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				imgFixWantRunning(t, ctr, imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1})
			},
		},
		{
			name: "other kinds are not listed",
			docs: func(t *testing.T) []string {
				return []string{
					apiDoc(t, "nginx:1.25"),
					"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cfg\n",
					"apiVersion: batch/v1\nkind: CronJob\nmetadata:\n  name: nightly\nspec:\n  jobTemplate:\n    spec:\n      template:\n        spec:\n          containers: [{name: n, image: \"cron:1\"}]\n",
				}
			},
			setup: liveAPI,
			check: func(t *testing.T, res imgFixResult) {
				if len(res.Workloads) != 1 || res.Workloads[0].Kind != "Deployment" {
					t.Errorf("workloads = %+v, want only Deployment/api", res.Workloads)
				}
			},
		},
		{
			name: "workloads sorted by kind then name",
			docs: func(t *testing.T) []string {
				one := []imgFixCtr{{name: "app", image: "nginx:1.25"}}
				return []string{
					imgFixDoc(t, "StatefulSet", "db", nil, one),
					imgFixDoc(t, "Deployment", "web", nil, one),
					imgFixDoc(t, "Deployment", "api", nil, one),
				}
			},
			setup:    func(*cluster) {},
			problems: true, // all absent
			check: func(t *testing.T, res imgFixResult) {
				var got []string
				for _, w := range res.Workloads {
					got = append(got, w.Kind+"/"+w.Name)
				}
				if want := "Deployment/api Deployment/web StatefulSet/db"; strings.Join(got, " ") != want {
					t.Errorf("order = %q, want %q", got, want)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := imgFixCluster(t, tt.docs(t)...)
			tt.setup(c)
			out, err := imgFixRun(t, c, tt.react, "images", "api", "-o", "json")
			wantProblems(t, err, tt.problems)
			tt.check(t, imgFixDecode(t, out))
		})
	}
}

func TestImagesHooksNotListed(t *testing.T) {
	t.Parallel()
	c := imgFixCluster(t)
	hook := &rspb.Hook{
		Name: "api-migrate", Kind: "Job", Path: "api/templates/migrate.yaml",
		Events:   []rspb.HookEvent{rspb.HookPreUpgrade},
		Manifest: imgFixDoc(t, "Job", "api-migrate", nil, []imgFixCtr{{name: "m", image: "migrate:1"}}),
	}
	c.release("api", "prod", 2, common.StatusDeployed,
		imgFixDoc(t, "Deployment", "api", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}}), hook)
	imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
	out, err := run(t, c, "prod", "images", "api", "-o", "json")
	wantProblems(t, err, false)
	res := imgFixDecode(t, out)
	if len(res.Workloads) != 1 || res.Workloads[0].Kind != "Deployment" {
		t.Errorf("workloads = %+v, want only Deployment/api", res.Workloads)
	}
}

func TestImagesRevision(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		args     []string
		revision int
		problems bool
	}{
		{"latest revision by default", nil, 2, true},
		{"long flag", []string{"--revision", "1"}, 1, false},
		{"short flag", []string{"-r", "1"}, 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := imgFixCluster(t, imgFixDoc(t, "Deployment", "api", nil, []imgFixCtr{{name: "app", image: "nginx:1.24"}}))
			imgFixRelease(c, 2, imgFixDoc(t, "Deployment", "api", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}}))
			imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
			imgFixRS(c, "api-h1", "api", "api", "h1", "1")
			imgFixPod(c, "api-1", imgFixHashed("api", "h1"), nil, []imgFixCtr{imgFixC("app", "nginx:1.24", imgFixDigestA)})
			out, err := run(t, c, "prod", append([]string{"images", "api", "-o", "json"}, tt.args...)...)
			wantProblems(t, err, tt.problems)
			res := imgFixDecode(t, out)
			if res.Revision != tt.revision {
				t.Errorf("revision = %d, want %d", res.Revision, tt.revision)
			}
		})
	}
}

func TestImagesCommandErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		args     []string
		notFound bool
	}{
		{"unknown release", []string{"images", "nope"}, true},
		{"missing revision", []string{"images", "api", "--revision", "9"}, false},
		{"negative revision", []string{"images", "api", "--revision", "-1"}, false},
		{"no release argument", []string{"images"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := imgFixCluster(t, imgFixDoc(t, "Deployment", "api", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}}))
			_, err := run(t, c, "prod", tt.args...)
			if err == nil || errors.Is(err, ErrProblems) {
				t.Fatalf("want a command error, got %v", err)
			}
			if strings.Contains(err.Error(), `unknown command "images"`) {
				t.Fatalf("command not registered: %v", err)
			}
			if tt.notFound && !errors.Is(err, helm.ErrReleaseNotFound) {
				t.Fatalf("want ErrReleaseNotFound, got %v", err)
			}
		})
	}
}

// imgFixShapeCluster has one Deployment with a pod and one without.
func imgFixShapeCluster(t *testing.T) *cluster {
	t.Helper()
	one := []imgFixCtr{{name: "app", image: "nginx:1.25"}}
	c := imgFixCluster(t, imgFixDoc(t, "Deployment", "api", nil, one), imgFixDoc(t, "Deployment", "idle", nil, one))
	imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
	imgFixRS(c, "api-h1", "api", "api", "h1", "1")
	imgFixPod(c, "api-1", imgFixHashed("api", "h1"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
	imgFixLive(c, "Deployment", "idle", imgFixApp("idle"), nil)
	return c
}

// imgFixShapeJSON: warning, error, mutable, init and mismatch are omitted when empty; running is always an array.
var imgFixShapeJSON = `{"release":"api","namespace":"prod","revision":1,"workloads":[
	{"kind":"Deployment","namespace":"prod","name":"api","status":"present","containers":[
		{"name":"app","declared":"nginx:1.25","running":[{"image":"nginx:1.25","digest":"` + imgFixDigestA + `","pods":1,"outdated":0}]}]},
	{"kind":"Deployment","namespace":"prod","name":"idle","status":"present","containers":[
		{"name":"app","declared":"nginx:1.25","running":[]}]}]}`

func TestImagesJSONShape(t *testing.T) {
	t.Parallel()
	out, err := run(t, imgFixShapeCluster(t), "prod", "images", "api", "-o", "json")
	wantProblems(t, err, false)
	jsonEqual(t, []byte(out), imgFixShapeJSON)
}

func TestImagesYAMLShape(t *testing.T) {
	t.Parallel()
	out, err := run(t, imgFixShapeCluster(t), "prod", "images", "api", "-o", "yaml")
	wantProblems(t, err, false)
	j, jerr := yaml.YAMLToJSON([]byte(out))
	if jerr != nil {
		t.Fatalf("not yaml: %v\n%s", jerr, out)
	}
	jsonEqual(t, j, imgFixShapeJSON)
}

func TestImagesJSONMarksMismatchAndMutable(t *testing.T) {
	t.Parallel()
	c := imgFixCluster(t,
		imgFixDoc(t, "Deployment", "api", []imgFixCtr{{name: "migrate", image: "busybox:1.36"}}, []imgFixCtr{{name: "app", image: "nginx"}}))
	imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
	imgFixRS(c, "api-h1", "api", "api", "h1", "1")
	imgFixPod(c, "api-1", imgFixHashed("api", "h1"),
		[]imgFixCtr{imgFixC("migrate", "busybox:1.35", imgFixDigestB)}, []imgFixCtr{imgFixC("app", "nginx", imgFixDigestA)})
	out, err := run(t, c, "prod", "images", "api", "-o", "json")
	wantProblems(t, err, true)
	jsonEqual(t, []byte(out), `{"release":"api","namespace":"prod","revision":1,"workloads":[
		{"kind":"Deployment","namespace":"prod","name":"api","status":"present","containers":[
			{"name":"migrate","init":true,"declared":"busybox:1.36","mismatch":true,
			 "running":[{"image":"busybox:1.35","digest":"`+imgFixDigestB+`","pods":1,"outdated":0,"mismatch":true}]},
			{"name":"app","declared":"nginx","mutable":"no tag",
			 "running":[{"image":"nginx","digest":"`+imgFixDigestA+`","pods":1,"outdated":0}]}]}]}`)
}

// imgFixTableCluster mirrors the contract's table example: a Deployment with an outdated pod on an old
// image, a StatefulSet with a mutable image, an absent DaemonSet and a Deployment whose tag has two digests.
func imgFixTableCluster(t *testing.T) *cluster {
	t.Helper()
	c := imgFixCluster(t,
		imgFixDoc(t, "Deployment", "api", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}}),
		imgFixDoc(t, "StatefulSet", "db", nil, []imgFixCtr{{name: "pg", image: "postgres"}}),
		imgFixDoc(t, "DaemonSet", "agent", nil, []imgFixCtr{{name: "agent", image: "agent:2"}}),
		imgFixDoc(t, "Deployment", "web", nil, []imgFixCtr{{name: "app", image: "nginx:latest"}}),
	)
	current, old := imgFixDigest("0123456789ab"), imgFixDigest("ba9876543210")
	imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
	imgFixRS(c, "api-old", "api", "api", "old", "1")
	imgFixRS(c, "api-new", "api", "api", "new", "2")
	for _, name := range []string{"api-a", "api-b", "api-c"} {
		imgFixPod(c, name, imgFixHashed("api", "new"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", current)})
	}
	imgFixPod(c, "api-d", imgFixHashed("api", "old"), nil, []imgFixCtr{imgFixC("app", "nginx:1.24", old)})

	imgFixLive(c, "StatefulSet", "db", imgFixApp("db"), map[string]any{"updateRevision": "db-1"})
	for _, name := range []string{"db-0", "db-1"} {
		imgFixPod(c, name, imgFixSTSPod("db", "db-1"), nil, []imgFixCtr{imgFixC("pg", "postgres", imgFixDigestA)})
	}

	imgFixLive(c, "Deployment", "web", imgFixApp("web"), nil)
	imgFixRS(c, "web-h1", "web", "web", "h1", "1")
	imgFixPod(c, "web-a", imgFixHashed("web", "h1"), nil, []imgFixCtr{imgFixC("app", "nginx:latest", imgFixDigestA)})
	imgFixPod(c, "web-b", imgFixHashed("web", "h1"), nil, []imgFixCtr{imgFixC("app", "nginx:latest", imgFixDigestA)})
	imgFixPod(c, "web-c", imgFixHashed("web", "h1"), nil, []imgFixCtr{imgFixC("app", "nginx:latest", imgFixDigestB)})
	return c
}

func TestImagesTable(t *testing.T) {
	t.Parallel()
	out, err := run(t, imgFixTableCluster(t), "prod", "images", "api")
	wantProblems(t, err, true)
	golden(t, out)
}

// imgFixLineIndex returns the index of the first output line matching re, or -1.
func imgFixLineIndex(lines []string, re *regexp.Regexp) int {
	for i, l := range lines {
		if re.MatchString(l) {
			return i
		}
	}
	return -1
}

// TestImagesHumanOutput pins the table format independently of the golden file.
func TestImagesHumanOutput(t *testing.T) {
	t.Parallel()
	out, err := run(t, imgFixTableCluster(t), "prod", "images", "api")
	wantProblems(t, err, true)
	lines := strings.Split(out, "\n")
	if lines[0] != "Release prod/api revision 1" {
		t.Errorf("first line = %q", lines[0])
	}
	want := []string{
		`^WORKLOAD\s+CONTAINER\s+DECLARED\s+RUNNING\s+PODS\s+NOTES\s*$`,
		`^Deployment/api\s+app\s+nginx:1\.25\s+nginx:1\.25@sha256:0123456789ab\s+3\s*$`,
		`^Deployment/api\s+app\s+nginx:1\.24@sha256:ba9876543210\s+1\s+mismatch, 1 not rolled out\s*$`,
		`^StatefulSet/db\s+pg\s+postgres\s+postgres@sha256:aaaaaaaaaaaa\s+2\s+no tag\s*$`,
		`^DaemonSet/agent\s+-\s+-\s+-\s+-\s+absent\s*$`,
		`^Deployment/web\s+app\s+nginx:latest\s+nginx:latest@sha256:aaaaaaaaaaaa\s+2\s+(digests differ, latest tag|latest tag, digests differ)\s*$`,
		`^Deployment/web\s+app\s+nginx:latest@sha256:bbbbbbbbbbbb\s+1\s*$`, // mutable only on the first line
	}
	idx := map[string]int{}
	for _, w := range want {
		i := imgFixLineIndex(lines, regexp.MustCompile(w))
		if i < 0 {
			t.Errorf("no line matches %s in:\n%s", w, out)
		}
		idx[w] = i
	}
	if a, b := idx[want[1]], idx[want[2]]; a >= 0 && b >= 0 && a > b {
		t.Errorf("groups not sorted by pods desc:\n%s", out)
	}
	if strings.Contains(out, imgFixDigest("0123456789ab")) {
		t.Errorf("the table must shorten digests:\n%s", out)
	}
}

func TestImagesHumanInitZeroPodsAndWarning(t *testing.T) {
	t.Parallel()
	c := imgFixCluster(t,
		imgFixDoc(t, "Deployment", "api", []imgFixCtr{{name: "migrate", image: "busybox:1.36"}}, []imgFixCtr{{name: "app", image: "nginx:1.25"}}),
		imgFixDoc(t, "Deployment", "idle", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}}),
	)
	imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
	imgFixPod(c, "api-1", imgFixHashed("api", "h1"),
		[]imgFixCtr{imgFixC("migrate", "busybox:1.36", imgFixDigestB)}, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
	imgFixLive(c, "Deployment", "idle", imgFixApp("idle"), nil)
	out, err := imgFixRun(t, c, imgFixFail("list", "replicasets", "replicasets.apps is forbidden"), "images", "api")
	wantProblems(t, err, false)
	lines := strings.Split(out, "\n")
	for _, w := range []string{
		`^Deployment/api\s+migrate \(init\)\s+busybox:1\.36\s+busybox:1\.36@sha256:bbbbbbbbbbbb\s+1\s*$`,
		`^Deployment/api\s+app\s+nginx:1\.25\s+nginx:1\.25@sha256:aaaaaaaaaaaa\s+1\s*$`,
		`^Deployment/idle\s+app\s+nginx:1\.25\s+-\s+0\s*$`,
		`^warning: Deployment/api: .*forbidden`,
	} {
		if imgFixLineIndex(lines, regexp.MustCompile(w)) < 0 {
			t.Errorf("no line matches %s in:\n%s", w, out)
		}
	}
	initLine := imgFixLineIndex(lines, regexp.MustCompile(`^Deployment/api\s+migrate`))
	appLine := imgFixLineIndex(lines, regexp.MustCompile(`^Deployment/api\s+app`))
	if initLine > appLine {
		t.Errorf("init containers must come first:\n%s", out)
	}
	table := imgFixLineIndex(lines, regexp.MustCompile(`^Deployment/idle`))
	if warn := imgFixLineIndex(lines, regexp.MustCompile(`^warning:`)); warn >= 0 && warn < table {
		t.Errorf("warnings go after the table:\n%s", out)
	}
}

// imgFixPhasePod adds a pod in prod in the given phase; containers of a Succeeded or Failed pod are terminated.
func imgFixPhasePod(c *cluster, name, phase string, labels map[string]any, init, ctrs []imgFixCtr) {
	c.t.Helper()
	statuses := func(cs []imgFixCtr) []any {
		l := imgFixStatusList(cs)
		if phase == "Succeeded" || phase == "Failed" {
			exit := int64(0)
			if phase == "Failed" {
				exit = 137
			}
			for _, it := range l {
				m := it.(map[string]any)
				m["ready"] = false
				m["state"] = map[string]any{"terminated": map[string]any{"exitCode": exit, "reason": phase}}
			}
		}
		return l
	}
	spec := map[string]any{"containers": imgFixSpecList(ctrs)}
	status := map[string]any{"phase": phase, "containerStatuses": statuses(ctrs)}
	if phase == "Failed" {
		status["reason"] = "Evicted"
	}
	if len(init) > 0 {
		spec["initContainers"] = imgFixSpecList(init)
		status["initContainerStatuses"] = statuses(init)
	}
	c.yaml(imgFixMarshal(c.t, map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": "prod", "labels": labels},
		"spec":     spec,
		"status":   status,
	}))
}

// TestImagesPodWithoutDeclaredContainer: a pod of the workload that lacks a declared container is not dropped,
// it is a running group with no image and no digest, a mismatch.
func TestImagesPodWithoutDeclaredContainer(t *testing.T) {
	t.Parallel()
	app2Doc := func(t *testing.T) []string {
		return []string{imgFixDoc(t, "Deployment", "api", nil, []imgFixCtr{{name: "app2", image: "nginx:1.26"}})}
	}
	initDoc := func(t *testing.T) []string {
		return []string{imgFixDoc(t, "Deployment", "api",
			[]imgFixCtr{{name: "migrate", image: "busybox:1.36"}},
			[]imgFixCtr{{name: "app", image: "nginx:1.25"}})}
	}
	// twoRS adds the live Deployment api with ReplicaSets h1 (revision 1) and h2 (revision 2, newest).
	twoRS := func(c *cluster) {
		imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
		imgFixRS(c, "api-h1", "api", "api", "h1", "1")
		imgFixRS(c, "api-h2", "api", "api", "h2", "2")
	}
	tests := []struct {
		name  string
		docs  func(t *testing.T) []string
		setup func(c *cluster)
		check func(t *testing.T, res imgFixResult)
	}{
		{
			name: "container missing from an outdated pod",
			docs: app2Doc,
			setup: func(c *cluster) {
				twoRS(c)
				imgFixPod(c, "api-1", imgFixHashed("api", "h1"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if ctr.Name != "app2" || !ctr.Mismatch {
					t.Errorf("container = %+v, want app2 with a mismatch", ctr)
				}
				imgFixWantRunning(t, ctr, imgFixGroup{Pods: 1, Outdated: 1, Mismatch: true})
			},
		},
		{
			name: "container missing from a pod on the newest replicaset",
			docs: app2Doc,
			setup: func(c *cluster) {
				twoRS(c)
				imgFixPod(c, "api-1", imgFixHashed("api", "h2"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if !ctr.Mismatch {
					t.Errorf("container = %+v, want a mismatch", ctr)
				}
				imgFixWantRunning(t, ctr, imgFixGroup{Pods: 1, Mismatch: true})
			},
		},
		{
			name: "missing pods group apart from pods running the container",
			docs: app2Doc,
			setup: func(c *cluster) {
				twoRS(c)
				imgFixPod(c, "api-1", imgFixHashed("api", "h2"), nil, []imgFixCtr{imgFixC("app2", "nginx:1.26", imgFixDigestA)})
				imgFixPod(c, "api-2", imgFixHashed("api", "h2"), nil, []imgFixCtr{imgFixC("app2", "nginx:1.26", imgFixDigestA)})
				imgFixPod(c, "api-3", imgFixHashed("api", "h1"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestB)})
			},
			check: func(t *testing.T, res imgFixResult) {
				_, ctr := imgFixOnly(t, res)
				if !ctr.Mismatch {
					t.Errorf("container = %+v, want a mismatch", ctr)
				}
				imgFixWantRunning(t, ctr,
					imgFixGroup{Image: "nginx:1.26", Digest: imgFixDigestA, Pods: 2},
					imgFixGroup{Pods: 1, Outdated: 1, Mismatch: true})
			},
		},
		{
			name: "init container missing from a pod",
			docs: initDoc,
			setup: func(c *cluster) {
				twoRS(c)
				imgFixPod(c, "api-1", imgFixHashed("api", "h1"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				if len(res.Workloads) != 1 || len(res.Workloads[0].Containers) != 2 {
					t.Fatalf("want one workload with two containers, got %+v", res.Workloads)
				}
				initC, app := res.Workloads[0].Containers[0], res.Workloads[0].Containers[1]
				if initC.Name != "migrate" || !initC.Init || !initC.Mismatch {
					t.Errorf("init container = %+v, want migrate with a mismatch", initC)
				}
				imgFixWantRunning(t, initC, imgFixGroup{Pods: 1, Outdated: 1, Mismatch: true})
				if app.Mismatch {
					t.Errorf("container = %+v, want no mismatch", app)
				}
				imgFixWantRunning(t, app, imgFixGroup{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1, Outdated: 1})
			},
		},
		{
			name: "init container declared as a regular container in the pod is missing",
			docs: initDoc,
			setup: func(c *cluster) {
				twoRS(c)
				imgFixPod(c, "api-1", imgFixHashed("api", "h2"), nil, []imgFixCtr{
					imgFixC("migrate", "busybox:1.36", imgFixDigestB), imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			check: func(t *testing.T, res imgFixResult) {
				if len(res.Workloads) != 1 || len(res.Workloads[0].Containers) != 2 {
					t.Fatalf("want one workload with two containers, got %+v", res.Workloads)
				}
				initC := res.Workloads[0].Containers[0]
				if !initC.Init || !initC.Mismatch {
					t.Errorf("init container = %+v, want a mismatch", initC)
				}
				imgFixWantRunning(t, initC, imgFixGroup{Pods: 1, Mismatch: true})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := imgFixCluster(t, tt.docs(t)...)
			tt.setup(c)
			out, err := run(t, c, "prod", "images", "api", "-o", "json")
			wantProblems(t, err, true)
			tt.check(t, imgFixDecode(t, out))
		})
	}
}

func TestImagesHumanMissingContainer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		init []imgFixCtr
		ctrs []imgFixCtr
		want string
	}{
		{
			name: "container",
			ctrs: []imgFixCtr{{name: "app2", image: "nginx:1.26"}},
			want: `^Deployment/api\s+app2\s+nginx:1\.26\s+\(missing\)\s+1\s+.*mismatch`,
		},
		{
			name: "init container",
			init: []imgFixCtr{{name: "migrate", image: "busybox:1.36"}},
			ctrs: []imgFixCtr{{name: "app", image: "nginx:1.25"}},
			want: `^Deployment/api\s+migrate \(init\)\s+busybox:1\.36\s+\(missing\)\s+1\s+.*mismatch`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := imgFixCluster(t, imgFixDoc(t, "Deployment", "api", tt.init, tt.ctrs))
			imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
			imgFixRS(c, "api-h1", "api", "api", "h1", "1")
			imgFixPod(c, "api-1", imgFixHashed("api", "h1"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			out, err := run(t, c, "prod", "images", "api")
			wantProblems(t, err, true)
			if imgFixLineIndex(strings.Split(out, "\n"), regexp.MustCompile(tt.want)) < 0 {
				t.Errorf("no line matches %s in:\n%s", tt.want, out)
			}
		})
	}
}

// TestImagesFinishedPods: Succeeded and Failed pods (e.g. evicted pods of an old ReplicaSet) are ignored for
// controllers that keep pods running; for Job and Pod a finished pod is the result and still counts.
func TestImagesFinishedPods(t *testing.T) {
	t.Parallel()
	apiDoc := func(t *testing.T) []string {
		return []string{imgFixDoc(t, "Deployment", "api", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}})}
	}
	// liveAPI adds the live Deployment api with ReplicaSets old (revision 1) and new (revision 2) and one
	// running pod of the new one.
	liveAPI := func(c *cluster) {
		imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
		imgFixRS(c, "api-old", "api", "api", "old", "1")
		imgFixRS(c, "api-new", "api", "api", "new", "2")
		imgFixPod(c, "api-a", imgFixHashed("api", "new"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
	}
	tests := []struct {
		name     string
		docs     func(t *testing.T) []string
		setup    func(c *cluster)
		problems bool
		want     []imgFixGroup
	}{
		{
			name: "deployment ignores evicted and succeeded pods of an old replicaset",
			docs: apiDoc,
			setup: func(c *cluster) {
				liveAPI(c)
				imgFixPhasePod(c, "api-x", "Failed", imgFixHashed("api", "old"), nil, []imgFixCtr{imgFixC("app", "nginx:1.24", imgFixDigestB)})
				imgFixPhasePod(c, "api-y", "Succeeded", imgFixHashed("api", "old"), nil, []imgFixCtr{imgFixC("app", "nginx:1.24", imgFixDigestB)})
			},
			want: []imgFixGroup{{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1}},
		},
		{
			name: "deployment ignores a finished pod of the newest replicaset",
			docs: apiDoc,
			setup: func(c *cluster) {
				liveAPI(c)
				imgFixPhasePod(c, "api-x", "Failed", imgFixHashed("api", "new"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
			},
			want: []imgFixGroup{{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1}},
		},
		{
			name: "deployment does not report a container missing from a finished pod",
			docs: apiDoc,
			setup: func(c *cluster) {
				liveAPI(c)
				imgFixPhasePod(c, "api-x", "Failed", imgFixHashed("api", "old"), nil, []imgFixCtr{imgFixC("legacy", "legacy:1", imgFixDigestB)})
			},
			want: []imgFixGroup{{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1}},
		},
		{
			name: "deployment with only finished pods has no running groups",
			docs: apiDoc,
			setup: func(c *cluster) {
				imgFixLive(c, "Deployment", "api", imgFixApp("api"), nil)
				imgFixRS(c, "api-new", "api", "api", "new", "1")
				imgFixPhasePod(c, "api-x", "Failed", imgFixHashed("api", "new"), nil, []imgFixCtr{imgFixC("app", "nginx:1.24", imgFixDigestB)})
			},
			want: []imgFixGroup{},
		},
		{
			name: "statefulset ignores finished pods",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "StatefulSet", "api", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}})}
			},
			setup: func(c *cluster) {
				imgFixLive(c, "StatefulSet", "api", imgFixApp("api"), map[string]any{"updateRevision": "api-2"})
				imgFixPod(c, "api-0", imgFixSTSPod("api", "api-2"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
				imgFixPhasePod(c, "api-x", "Failed", imgFixSTSPod("api", "api-1"), nil, []imgFixCtr{imgFixC("app", "nginx:1.24", imgFixDigestB)})
			},
			want: []imgFixGroup{{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1}},
		},
		{
			name: "daemonset ignores finished pods",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "DaemonSet", "api", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}})}
			},
			setup: func(c *cluster) {
				imgFixLive(c, "DaemonSet", "api", imgFixApp("api"), nil)
				imgFixPod(c, "api-a", imgFixApp("api"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
				imgFixPhasePod(c, "api-x", "Failed", imgFixApp("api"), nil, []imgFixCtr{imgFixC("app", "nginx:1.24", imgFixDigestB)})
			},
			want: []imgFixGroup{{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1}},
		},
		{
			name: "replicaset ignores finished pods",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "ReplicaSet", "api", nil, []imgFixCtr{{name: "app", image: "nginx:1.25"}})}
			},
			setup: func(c *cluster) {
				imgFixLive(c, "ReplicaSet", "api", imgFixApp("api"), nil)
				imgFixPod(c, "api-a", imgFixApp("api"), nil, []imgFixCtr{imgFixC("app", "nginx:1.25", imgFixDigestA)})
				imgFixPhasePod(c, "api-x", "Succeeded", imgFixApp("api"), nil, []imgFixCtr{imgFixC("app", "nginx:1.24", imgFixDigestB)})
			},
			want: []imgFixGroup{{Image: "nginx:1.25", Digest: imgFixDigestA, Pods: 1}},
		},
		{
			name: "job counts a completed pod",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "Job", "api", nil, []imgFixCtr{{name: "app", image: "migrate:3"}})}
			},
			setup: func(c *cluster) {
				sel := map[string]any{"batch.kubernetes.io/controller-uid": "u1"}
				imgFixLive(c, "Job", "api", sel, nil)
				imgFixPhasePod(c, "api-x", "Succeeded", sel, nil, []imgFixCtr{imgFixC("app", "migrate:3", imgFixDigestA)})
			},
			want: []imgFixGroup{{Image: "migrate:3", Digest: imgFixDigestA, Pods: 1}},
		},
		{
			name: "job counts a failed pod with another image",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "Job", "api", nil, []imgFixCtr{{name: "app", image: "migrate:3"}})}
			},
			setup: func(c *cluster) {
				sel := map[string]any{"batch.kubernetes.io/controller-uid": "u1"}
				imgFixLive(c, "Job", "api", sel, nil)
				imgFixPhasePod(c, "api-x", "Failed", sel, nil, []imgFixCtr{imgFixC("app", "migrate:2", imgFixDigestB)})
			},
			problems: true,
			want:     []imgFixGroup{{Image: "migrate:2", Digest: imgFixDigestB, Pods: 1, Mismatch: true}},
		},
		{
			name: "pod kind counts its completed pod",
			docs: func(t *testing.T) []string {
				return []string{imgFixDoc(t, "Pod", "api", nil, []imgFixCtr{{name: "app", image: "busybox:1.36"}})}
			},
			setup: func(c *cluster) {
				imgFixPhasePod(c, "api", "Succeeded", imgFixApp("api"), nil, []imgFixCtr{imgFixC("app", "busybox:1.36", imgFixDigestA)})
			},
			want: []imgFixGroup{{Image: "busybox:1.36", Digest: imgFixDigestA, Pods: 1}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := imgFixCluster(t, tt.docs(t)...)
			tt.setup(c)
			out, err := run(t, c, "prod", "images", "api", "-o", "json")
			wantProblems(t, err, tt.problems)
			w, ctr := imgFixOnly(t, imgFixDecode(t, out))
			if w.Status != "present" || ctr.Mismatch != tt.problems {
				t.Errorf("workload = %+v, want present with container mismatch = %v", w, tt.problems)
			}
			imgFixWantRunning(t, ctr, tt.want...)
		})
	}
}
