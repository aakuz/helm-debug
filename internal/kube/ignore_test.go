package kube

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestParseIgnore(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		in          string
		wantKind    string
		wantPointer string
		wantErr     bool
	}{
		{name: "kind and pointer", in: "Deployment:/spec/replicas", wantKind: "Deployment", wantPointer: "/spec/replicas"},
		{name: "any kind", in: "*:/metadata/labels/app", wantKind: "*", wantPointer: "/metadata/labels/app"},
		{name: "colon inside pointer splits at the first colon", in: "*:/metadata/annotations/a:b", wantKind: "*", wantPointer: "/metadata/annotations/a:b"},
		{name: "escaped pointer kept as written", in: "*:/metadata/annotations/sidecar.istio.io~1status", wantKind: "*", wantPointer: "/metadata/annotations/sidecar.istio.io~1status"},
		{name: "root key pointer", in: "ConfigMap:/", wantKind: "ConfigMap", wantPointer: "/"},
		{name: "no colon", in: "Deployment/spec/replicas", wantErr: true},
		{name: "empty kind", in: ":/spec/replicas", wantErr: true},
		{name: "pointer without leading slash", in: "Deployment:spec/replicas", wantErr: true},
		{name: "empty pointer", in: "Deployment:", wantErr: true},
		{name: "empty value", in: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseIgnore(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseIgnore(%q) = %+v, want an error", tt.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseIgnore(%q): %v", tt.in, err)
			}
			if got.Kind != tt.wantKind || got.Pointer != tt.wantPointer {
				t.Errorf("ParseIgnore(%q) = kind %q pointer %q, want kind %q pointer %q", tt.in, got.Kind, got.Pointer, tt.wantKind, tt.wantPointer)
			}
		})
	}
}

func TestIgnoreRuleMatches(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		ruleKind string
		kind     string
		want     bool
	}{
		{"same kind", "Deployment", "Deployment", true},
		{"other kind", "Deployment", "StatefulSet", false},
		{"case-sensitive", "deployment", "Deployment", false},
		{"star matches any kind", "*", "ConfigMap", true},
		{"star matches cluster-scoped kind", "*", "ClusterRole", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := IgnoreRule{Kind: tt.ruleKind, Pointer: "/spec/replicas"}
			if got := r.Matches(tt.kind); got != tt.want {
				t.Errorf("IgnoreRule{Kind: %q}.Matches(%q) = %v, want %v", tt.ruleKind, tt.kind, got, tt.want)
			}
		})
	}
}

func TestRemovePointer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		obj     func() map[string]any
		pointer string
		want    bool
		wantObj map[string]any
	}{
		{
			name:    "top-level key",
			obj:     func() map[string]any { return map[string]any{"a": "1", "b": "2"} },
			pointer: "/a",
			want:    true,
			wantObj: map[string]any{"b": "2"},
		},
		{
			name: "nested map keeps siblings",
			obj: func() map[string]any {
				return map[string]any{"spec": map[string]any{"replicas": int64(3), "paused": false}}
			},
			pointer: "/spec/replicas",
			want:    true,
			wantObj: map[string]any{"spec": map[string]any{"paused": false}},
		},
		{
			name: "whole subtree",
			obj: func() map[string]any {
				return map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{"x": "y"}}, "replicas": int64(1)}}
			},
			pointer: "/spec/template",
			want:    true,
			wantObj: map[string]any{"spec": map[string]any{"replicas": int64(1)}},
		},
		{
			name: "~1 escapes a slash",
			obj: func() map[string]any {
				return map[string]any{"metadata": map[string]any{"annotations": map[string]any{"sidecar.istio.io/status": "{}", "keep": "v"}}}
			},
			pointer: "/metadata/annotations/sidecar.istio.io~1status",
			want:    true,
			wantObj: map[string]any{"metadata": map[string]any{"annotations": map[string]any{"keep": "v"}}},
		},
		{
			name:    "~0 escapes a tilde",
			obj:     func() map[string]any { return map[string]any{"data": map[string]any{"a~b": "1", "a/b": "2"}} },
			pointer: "/data/a~0b",
			want:    true,
			wantObj: map[string]any{"data": map[string]any{"a/b": "2"}},
		},
		{
			name:    "~01 is a literal ~1, not a slash",
			obj:     func() map[string]any { return map[string]any{"data": map[string]any{"a~1b": "1", "a/b": "2"}} },
			pointer: "/data/a~01b",
			want:    true,
			wantObj: map[string]any{"data": map[string]any{"a/b": "2"}},
		},
		{
			name: "list index removes the element",
			obj: func() map[string]any {
				return map[string]any{"spec": map[string]any{"containers": []any{
					map[string]any{"name": "app"}, map[string]any{"name": "sidecar"}, map[string]any{"name": "last"},
				}}}
			},
			pointer: "/spec/containers/1",
			want:    true,
			wantObj: map[string]any{"spec": map[string]any{"containers": []any{
				map[string]any{"name": "app"}, map[string]any{"name": "last"},
			}}},
		},
		{
			name: "field inside a list element",
			obj: func() map[string]any {
				return map[string]any{"spec": map[string]any{"containers": []any{
					map[string]any{"name": "app", "image": "app:v1"},
				}}}
			},
			pointer: "/spec/containers/0/image",
			want:    true,
			wantObj: map[string]any{"spec": map[string]any{"containers": []any{
				map[string]any{"name": "app"},
			}}},
		},
		{
			name:    "numeric token on a map is a key",
			obj:     func() map[string]any { return map[string]any{"data": map[string]any{"0": "zero", "1": "one"}} },
			pointer: "/data/0",
			want:    true,
			wantObj: map[string]any{"data": map[string]any{"1": "one"}},
		},
		{
			name:    "root slash is the empty key",
			obj:     func() map[string]any { return map[string]any{"": "empty", "a": "1"} },
			pointer: "/",
			want:    true,
			wantObj: map[string]any{"a": "1"},
		},
		{
			name:    "root slash without an empty key",
			obj:     func() map[string]any { return map[string]any{"a": "1"} },
			pointer: "/",
			want:    false,
			wantObj: map[string]any{"a": "1"},
		},
		{
			name:    "missing leaf",
			obj:     func() map[string]any { return map[string]any{"spec": map[string]any{"paused": true}} },
			pointer: "/spec/replicas",
			want:    false,
			wantObj: map[string]any{"spec": map[string]any{"paused": true}},
		},
		{
			name:    "missing parent",
			obj:     func() map[string]any { return map[string]any{"data": map[string]any{"k": "v"}} },
			pointer: "/spec/replicas",
			want:    false,
			wantObj: map[string]any{"data": map[string]any{"k": "v"}},
		},
		{
			name:    "path through a scalar",
			obj:     func() map[string]any { return map[string]any{"spec": "text"} },
			pointer: "/spec/replicas",
			want:    false,
			wantObj: map[string]any{"spec": "text"},
		},
		{
			name:    "list index out of range",
			obj:     func() map[string]any { return map[string]any{"items": []any{"a"}} },
			pointer: "/items/3",
			want:    false,
			wantObj: map[string]any{"items": []any{"a"}},
		},
		{
			name:    "non-numeric token on a list",
			obj:     func() map[string]any { return map[string]any{"items": []any{"a"}} },
			pointer: "/items/name",
			want:    false,
			wantObj: map[string]any{"items": []any{"a"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			obj := tt.obj()
			if got := RemovePointer(obj, tt.pointer); got != tt.want {
				t.Errorf("RemovePointer(%q) = %v, want %v", tt.pointer, got, tt.want)
			}
			if !reflect.DeepEqual(obj, tt.wantObj) {
				t.Errorf("after RemovePointer(%q):\n got %#v\nwant %#v", tt.pointer, obj, tt.wantObj)
			}
		})
	}
}

var testHPAGVR = schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}

func testHPA(ns, name, apiVersion, kind, target string) *unstructured.Unstructured {
	ref := map[string]any{"kind": kind, "name": target}
	if apiVersion != "" {
		ref["apiVersion"] = apiVersion
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     map[string]any{"scaleTargetRef": ref, "minReplicas": int64(1), "maxReplicas": int64(5)},
	}}
}

func TestHPATargets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		hpas []runtime.Object
		want map[string]string
	}{
		{
			name: "deployment and statefulset targets",
			hpas: []runtime.Object{
				testHPA("prod", "web", "apps/v1", "Deployment", "web"),
				testHPA("prod", "db-hpa", "apps/v1", "StatefulSet", "db"),
			},
			want: map[string]string{"Deployment/web": "web", "StatefulSet/db": "db-hpa"},
		},
		{
			name: "any apps version and empty apiVersion",
			hpas: []runtime.Object{
				testHPA("prod", "old", "apps/v1beta2", "Deployment", "legacy"),
				testHPA("prod", "bare", "", "Deployment", "bare"),
			},
			want: map[string]string{"Deployment/legacy": "old", "Deployment/bare": "bare"},
		},
		{
			name: "non-apps targets are skipped",
			hpas: []runtime.Object{
				testHPA("prod", "rollout", "argoproj.io/v1alpha1", "Rollout", "web"),
				testHPA("prod", "fake-deploy", "example.com/v1", "Deployment", "web"),
				testHPA("prod", "web", "apps/v1", "Deployment", "web"),
			},
			want: map[string]string{"Deployment/web": "web"},
		},
		{
			name: "other namespaces are not listed",
			hpas: []runtime.Object{
				testHPA("staging", "web", "apps/v1", "Deployment", "web"),
			},
			want: map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				testHPAGVR: "HorizontalPodAutoscalerList",
			}, tt.hpas...)
			got, err := (&Cluster{Dynamic: dc}).HPATargets(context.Background(), "prod")
			if err != nil {
				t.Fatal(err)
			}
			if len(got) == 0 && len(tt.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("HPATargets = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHPATargetsReturnsAPIError(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		testHPAGVR: "HorizontalPodAutoscalerList",
	})
	dc.PrependReactor("list", "horizontalpodautoscalers", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, boom
	})
	if _, err := (&Cluster{Dynamic: dc}).HPATargets(context.Background(), "prod"); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}
