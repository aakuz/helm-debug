package kube

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	podsGVR   = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	eventsGVR = schema.GroupVersionResource{Version: "v1", Resource: "events"}
)

// ListPods lists the pods in a namespace that match a label selector.
func (c *Cluster) ListPods(ctx context.Context, namespace, selector string) ([]unstructured.Unstructured, error) {
	l, err := c.Dynamic.Resource(podsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

// ListJobs lists the Jobs of a namespace.
func (c *Cluster) ListJobs(ctx context.Context, namespace string) ([]unstructured.Unstructured, error) {
	l, err := c.Dynamic.Resource(schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

// ListWarningEvents lists the Warning events in a namespace.
func (c *Cluster) ListWarningEvents(ctx context.Context, namespace string) ([]unstructured.Unstructured, error) {
	l, err := c.Dynamic.Resource(eventsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{FieldSelector: "type=Warning"})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

// ListEvents lists the events of every type in a namespace. There is no field selector: one list
// serves both Warning and Normal, instead of one request per type.
func (c *Cluster) ListEvents(ctx context.Context, namespace string) ([]unstructured.Unstructured, error) {
	l, err := c.Dynamic.Resource(eventsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

// ListObjectEvents lists the events of every type about one object. The selector is evaluated by the API server.
func (c *Cluster) ListObjectEvents(ctx context.Context, namespace, kind, name string) ([]unstructured.Unstructured, error) {
	sel := "involvedObject.kind=" + kind + ",involvedObject.name=" + name
	l, err := c.Dynamic.Resource(eventsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{FieldSelector: sel})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}
