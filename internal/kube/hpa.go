package kube

import (
	"context"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var hpaGVR = schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}

// HPATargets lists HorizontalPodAutoscalers in namespace and maps "Kind/name" of each apps/* scale target
// to the HPA name.
func (c *Cluster) HPATargets(ctx context.Context, namespace string) (map[string]string, error) {
	l, err := c.Dynamic.Resource(hpaGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	targets := map[string]string{}
	for _, hpa := range l.Items {
		ref, _, _ := unstructured.NestedMap(hpa.Object, "spec", "scaleTargetRef")
		apiVersion, _ := ref["apiVersion"].(string)
		kind, _ := ref["kind"].(string)
		name, _ := ref["name"].(string)
		// An empty apiVersion is accepted: the API requires it, but fixtures and old objects omit it.
		if group, _, _ := strings.Cut(apiVersion, "/"); apiVersion != "" && group != "apps" {
			continue
		}
		targets[kind+"/"+name] = hpa.GetName()
	}
	return targets, nil
}
