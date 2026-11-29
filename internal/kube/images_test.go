package kube

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// Real 64-hex digests: reference parsers reject short ones.
var (
	digestA = "sha256:" + strings.Repeat("a", 64)
	digestB = "sha256:" + strings.Repeat("b", 64)
)

func TestNormalizeImage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, ref, want string
	}{
		{"library image with tag", "nginx:1.25", "docker.io/library/nginx:1.25"},
		{"library image without tag gets latest", "nginx", "docker.io/library/nginx:latest"},
		{"docker.io library image", "docker.io/library/nginx:1.25", "docker.io/library/nginx:1.25"},
		{"index.docker.io collapses to docker.io", "index.docker.io/library/nginx:1.25", "docker.io/library/nginx:1.25"},
		{"user repo", "foo/bar", "docker.io/foo/bar:latest"},
		{"user repo with tag", "foo/bar:2", "docker.io/foo/bar:2"},
		{"custom registry", "registry.k8s.io/pause:3.10", "registry.k8s.io/pause:3.10"},
		{"custom registry without tag", "gcr.io/proj/img", "gcr.io/proj/img:latest"},
		{"registry with port", "reg:5000/a/b:1", "reg:5000/a/b:1"},
		{"registry with port without tag", "reg:5000/a/b", "reg:5000/a/b:latest"},
		{"localhost", "localhost/app", "localhost/app:latest"},
		{"localhost with port", "localhost:5000/app:dev", "localhost:5000/app:dev"},
		{"digest only gets no tag", "nginx@" + digestA, "docker.io/library/nginx@" + digestA},
		{"tag and digest", "nginx:1.25@" + digestA, "docker.io/library/nginx:1.25@" + digestA},
		{"registry with port and digest", "reg:5000/a/b@" + digestA, "reg:5000/a/b@" + digestA},
		{"registry host is lower-cased", "GCR.io/a/b:1", "gcr.io/a/b:1"},
		{"upper-case docker.io is docker hub", "Docker.io/nginx", "docker.io/library/nginx:latest"},
		{"upper-case index.docker.io collapses to docker.io", "INDEX.docker.io/library/nginx:1.25", "docker.io/library/nginx:1.25"},
		{"registry with port is lower-cased", "Reg.Example:5000/a/b:1", "reg.example:5000/a/b:1"},
		{"repository path case is kept", "gcr.io/A/b:1", "gcr.io/A/b:1"},
		{"tag case is kept", "gcr.io/a/b:V1", "gcr.io/a/b:V1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := NormalizeImage(tt.ref); got != tt.want {
				t.Errorf("NormalizeImage(%q) = %q, want %q", tt.ref, got, tt.want)
			}
		})
	}
}

func TestNormalizeImageEquivalence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a, b  string
		equal bool
	}{
		{"nginx:1.25", "docker.io/library/nginx:1.25", true},
		{"nginx:1.25", "index.docker.io/library/nginx:1.25", true},
		{"foo/bar", "docker.io/foo/bar:latest", true},
		{"nginx", "nginx:latest", true},
		{"nginx@" + digestA, "docker.io/library/nginx@" + digestA, true},
		{"nginx:1.25", "nginx:1.24", false},
		{"nginx:1.25", "foo/nginx:1.25", false},
		{"reg:5000/a/b:1", "reg/a/b:1", false},
		{"nginx@" + digestA, "nginx@" + digestB, false},
		{"nginx:1.25@" + digestA, "nginx:1.25", false},
		{"GCR.io/a/b:1", "gcr.io/a/b:1", true},
		{"gcr.io/A/b:1", "gcr.io/a/b:1", false},
	}
	for _, tt := range tests {
		t.Run(tt.a+" vs "+tt.b, func(t *testing.T) {
			t.Parallel()
			na, nb := NormalizeImage(tt.a), NormalizeImage(tt.b)
			if (na == nb) != tt.equal {
				t.Errorf("NormalizeImage(%q) = %q, NormalizeImage(%q) = %q, want equal = %v", tt.a, na, tt.b, nb, tt.equal)
			}
		})
	}
}

func TestImageDigest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, imageID, want string
	}{
		{"docker-pullable scheme", "docker-pullable://nginx@sha256:x", "sha256:x"},
		{"other scheme", "docker://sha256:x", "sha256:x"},
		{"containerd repo digest", "docker.io/library/nginx@sha256:x", "sha256:x"},
		{"registry with port", "reg:5000/a/b@sha256:x", "sha256:x"},
		{"bare digest", "sha256:x", "sha256:x"},
		{"full digest", "docker.io/library/nginx@" + digestA, digestA},
		{"not reported yet", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ImageDigest(tt.imageID); got != tt.want {
				t.Errorf("ImageDigest(%q) = %q, want %q", tt.imageID, got, tt.want)
			}
		})
	}
}

func TestMutableTag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		ref, want string
	}{
		{"nginx", "no tag"},
		{"foo/bar", "no tag"},
		{"reg:5000/a/b", "no tag"}, // the port is not a tag
		{"localhost:5000/app", "no tag"},
		{"nginx:latest", "latest tag"},
		{"docker.io/library/nginx:latest", "latest tag"},
		{"reg:5000/a/b:latest", "latest tag"},
		{"nginx:1.25", ""},
		{"reg:5000/a/b:1", ""},
		{"nginx@" + digestA, ""},
		{"nginx:latest@" + digestA, ""},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			t.Parallel()
			if got := MutableTag(tt.ref); got != tt.want {
				t.Errorf("MutableTag(%q) = %q, want %q", tt.ref, got, tt.want)
			}
		})
	}
}

var testReplicaSetsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}

func testReplicaSet(ns, name, app string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apps/v1")
	u.SetKind("ReplicaSet")
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetLabels(map[string]string{"app": app})
	return u
}

func TestListReplicaSets(t *testing.T) {
	t.Parallel()
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{testReplicaSetsGVR: "ReplicaSetList"},
		testReplicaSet("prod", "api-1", "api"),
		testReplicaSet("prod", "api-2", "api"),
		testReplicaSet("prod", "web-1", "web"),
		testReplicaSet("staging", "api-9", "api"),
	)
	items, err := (&Cluster{Dynamic: dc}).ListReplicaSets(context.Background(), "prod", "app=api")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, it := range items {
		names = append(names, it.GetName())
	}
	slices.Sort(names)
	if want := []string{"api-1", "api-2"}; !slices.Equal(names, want) {
		t.Errorf("listed %q, want %q", names, want)
	}
}

func TestListReplicaSetsReturnsAPIError(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{testReplicaSetsGVR: "ReplicaSetList"})
	dc.PrependReactor("list", "replicasets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, boom
	})
	if _, err := (&Cluster{Dynamic: dc}).ListReplicaSets(context.Background(), "prod", "app=api"); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}
