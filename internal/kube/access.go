package kube

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var selfSubjectAccessReviewsGVR = schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "selfsubjectaccessreviews"}

// AccessAttributes is the question of one access review. It never names an object: Helm needs a verb on a
// kind in a namespace, and a name-less review answers exactly that.
type AccessAttributes struct {
	Namespace string // empty for cluster-scoped resources
	Verb      string
	Group     string // empty for the core group
	Resource  string
}

// AccessResult is the API server's answer to an access review.
type AccessResult struct {
	Allowed         bool
	Reason          string
	EvaluationError string
}

// CanI asks the API server whether the current user (the impersonated one, if the client impersonates) may do
// a.Verb on a.Resource. It creates a SelfSubjectAccessReview, which the API server evaluates and answers
// without persisting anything.
func (c *Cluster) CanI(ctx context.Context, a AccessAttributes) (AccessResult, error) {
	review := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SelfSubjectAccessReview",
		"spec": map[string]any{
			"resourceAttributes": map[string]any{
				"namespace": a.Namespace,
				"verb":      a.Verb,
				"group":     a.Group,
				"resource":  a.Resource,
			},
		},
	}}
	got, err := c.Dynamic.Resource(selfSubjectAccessReviewsGVR).Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return AccessResult{}, err
	}
	// Anything but an explicit true counts as denied.
	allowed, _, _ := unstructured.NestedBool(got.Object, "status", "allowed")
	reason, _, _ := unstructured.NestedString(got.Object, "status", "reason")
	evalErr, _, _ := unstructured.NestedString(got.Object, "status", "evaluationError")
	return AccessResult{Allowed: allowed, Reason: reason, EvaluationError: evalErr}, nil
}
