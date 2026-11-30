package kube

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// fakeAccessClient answers every SelfSubjectAccessReview create with resp (or err) and records what it was sent.
func fakeAccessClient(t *testing.T, resp map[string]any, err error) (*dynamicfake.FakeDynamicClient, *[]clienttesting.CreateAction) {
	t.Helper()
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{})
	var seen []clienttesting.CreateAction
	dc.PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		seen = append(seen, a.(clienttesting.CreateAction))
		if err != nil {
			return true, nil, err
		}
		return true, &unstructured.Unstructured{Object: resp}, nil
	})
	return dc, &seen
}

func review(status map[string]any) map[string]any {
	obj := map[string]any{"apiVersion": "authorization.k8s.io/v1", "kind": "SelfSubjectAccessReview"}
	if status != nil {
		obj["status"] = status
	}
	return obj
}

func TestCanIResult(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		resp map[string]any
		want AccessResult
	}{
		{"allowed", review(map[string]any{"allowed": true, "reason": "RBAC: allowed by ClusterRoleBinding \"admin\""}),
			AccessResult{Allowed: true, Reason: "RBAC: allowed by ClusterRoleBinding \"admin\""}},
		{"denied", review(map[string]any{"allowed": false, "reason": "no RBAC policy matched"}),
			AccessResult{Reason: "no RBAC policy matched"}},
		{"missing status", review(nil), AccessResult{}},
		{"empty status", review(map[string]any{}), AccessResult{}},
		{"non-bool allowed", review(map[string]any{"allowed": "true"}), AccessResult{}},
		{"evaluation error passed through", review(map[string]any{"allowed": false, "evaluationError": "webhook authorizer timed out"}),
			AccessResult{EvaluationError: "webhook authorizer timed out"}},
		{"denied with reason and evaluation error", review(map[string]any{"allowed": false, "denied": true, "reason": "r", "evaluationError": "e"}),
			AccessResult{Reason: "r", EvaluationError: "e"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dc, _ := fakeAccessClient(t, tt.resp, nil)
			got, err := (&Cluster{Dynamic: dc}).CanI(context.Background(),
				AccessAttributes{Namespace: "ns", Verb: "create", Group: "apps", Resource: "deployments"})
			if err != nil {
				t.Fatalf("CanI: %v", err)
			}
			if got != tt.want {
				t.Errorf("CanI = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCanIRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		attrs AccessAttributes
		want  map[string]any
	}{
		{"namespaced, named group", AccessAttributes{Namespace: "ns", Verb: "patch", Group: "apps", Resource: "deployments"},
			map[string]any{"namespace": "ns", "verb": "patch", "group": "apps", "resource": "deployments"}},
		{"cluster-scoped", AccessAttributes{Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "clusterroles"},
			map[string]any{"namespace": "", "verb": "create", "group": "rbac.authorization.k8s.io", "resource": "clusterroles"}},
		{"core group", AccessAttributes{Namespace: "ns", Verb: "get", Resource: "secrets"},
			map[string]any{"namespace": "ns", "verb": "get", "group": "", "resource": "secrets"}},
		{"cluster-scoped core group", AccessAttributes{Verb: "list", Resource: "namespaces"},
			map[string]any{"namespace": "", "verb": "list", "group": "", "resource": "namespaces"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dc, seen := fakeAccessClient(t, review(map[string]any{"allowed": true}), nil)
			if _, err := (&Cluster{Dynamic: dc}).CanI(context.Background(), tt.attrs); err != nil {
				t.Fatalf("CanI: %v", err)
			}
			if len(*seen) != 1 {
				t.Fatalf("creates = %d, want 1", len(*seen))
			}
			a := (*seen)[0]
			wantGVR := schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "selfsubjectaccessreviews"}
			if a.GetResource() != wantGVR {
				t.Errorf("GVR = %v, want %v", a.GetResource(), wantGVR)
			}
			if a.GetNamespace() != "" {
				t.Errorf("request namespace = %q, want cluster-scoped", a.GetNamespace())
			}
			obj, ok := a.GetObject().(*unstructured.Unstructured)
			if !ok {
				t.Fatalf("created object is %T, want *unstructured.Unstructured", a.GetObject())
			}
			if obj.GetAPIVersion() != "authorization.k8s.io/v1" || obj.GetKind() != "SelfSubjectAccessReview" {
				t.Errorf("created %s %s, want authorization.k8s.io/v1 SelfSubjectAccessReview", obj.GetAPIVersion(), obj.GetKind())
			}
			if obj.GetName() != "" {
				t.Errorf("review name = %q, want none", obj.GetName())
			}
			ra, found, err := unstructured.NestedMap(obj.Object, "spec", "resourceAttributes")
			if err != nil || !found {
				t.Fatalf("spec.resourceAttributes: found=%v err=%v", found, err)
			}
			if !reflect.DeepEqual(ra, tt.want) {
				t.Errorf("resourceAttributes = %#v, want exactly %#v", ra, tt.want)
			}
			if _, hasName := ra["name"]; hasName {
				t.Errorf("resourceAttributes has name %v, want none", ra["name"])
			}
		})
	}
}

func TestCanIError(t *testing.T) {
	t.Parallel()
	boom := errors.New("forbidden: cannot create selfsubjectaccessreviews")
	dc, _ := fakeAccessClient(t, nil, boom)
	got, err := (&Cluster{Dynamic: dc}).CanI(context.Background(), AccessAttributes{Namespace: "ns", Verb: "get", Resource: "pods"})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if got != (AccessResult{}) {
		t.Errorf("result on error = %+v, want zero", got)
	}
}

func TestCanIOnlyCreates(t *testing.T) {
	t.Parallel()
	dc, _ := fakeAccessClient(t, review(map[string]any{"allowed": true}), nil)
	if _, err := (&Cluster{Dynamic: dc}).CanI(context.Background(), AccessAttributes{Namespace: "ns", Verb: "get", Resource: "pods"}); err != nil {
		t.Fatalf("CanI: %v", err)
	}
	actions := dc.Actions()
	if len(actions) != 1 {
		t.Fatalf("actions = %v, want exactly one create", actions)
	}
	if !actions[0].Matches("create", "selfsubjectaccessreviews") {
		t.Errorf("action = %s %s, want create selfsubjectaccessreviews", actions[0].GetVerb(), actions[0].GetResource().Resource)
	}
}

func TestCanICancelledContext(t *testing.T) {
	t.Parallel()
	dc, _ := fakeAccessClient(t, review(map[string]any{"allowed": true}), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The fake ignores ctx; a real client fails fast. Either way CanI must return, not block.
		_, _ = (&Cluster{Dynamic: dc}).CanI(ctx, AccessAttributes{Namespace: "ns", Verb: "get", Resource: "pods"})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("CanI did not return with a cancelled context")
	}
}
