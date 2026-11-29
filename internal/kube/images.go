package kube

import (
	"context"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var replicaSetsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}

// ListReplicaSets lists the ReplicaSets in a namespace that match a label selector.
func (c *Cluster) ListReplicaSets(ctx context.Context, namespace, selector string) ([]unstructured.Unstructured, error) {
	l, err := c.Dynamic.Resource(replicaSetsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

// splitImage splits an image reference into name, tag and digest. A colon in the first path component is a
// registry port, not a tag.
func splitImage(ref string) (name, tag, digest string) {
	if i := strings.Index(ref, "@"); i >= 0 {
		ref, digest = ref[:i], ref[i+1:]
	}
	if i := strings.LastIndex(ref, ":"); i >= 0 && !strings.Contains(ref[i:], "/") {
		ref, tag = ref[:i], ref[i+1:]
	}
	return ref, tag, digest
}

// NormalizeImage returns the canonical registry/repo[:tag][@digest] form of an image reference, so that
// references that name the same image compare equal. The registry host is case-insensitive and lower-cased;
// the repository path and the tag are case-sensitive and kept as they are. A reference with neither tag nor digest means :latest.
func NormalizeImage(ref string) string {
	name, tag, digest := splitImage(ref)
	registry, repo := "docker.io", name
	if first, rest, ok := strings.Cut(name, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		registry, repo = strings.ToLower(first), rest
	}
	switch registry {
	case "index.docker.io", "registry-1.docker.io":
		registry = "docker.io"
	}
	if registry == "docker.io" && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	if tag == "" && digest == "" {
		tag = "latest"
	}
	out := registry + "/" + repo
	if tag != "" {
		out += ":" + tag
	}
	if digest != "" {
		out += "@" + digest
	}
	return out
}

// ImageDigest extracts the digest from the imageID a kubelet reports, or "" when it reports none yet.
func ImageDigest(imageID string) string {
	if _, rest, ok := strings.Cut(imageID, "://"); ok {
		imageID = rest
	}
	if i := strings.LastIndex(imageID, "@"); i >= 0 {
		return imageID[i+1:]
	}
	if strings.HasPrefix(imageID, "sha256:") {
		return imageID
	}
	return ""
}

// RefDigest returns the digest an image reference pins, or "".
func RefDigest(ref string) string {
	_, _, d := splitImage(ref)
	return d
}

// MutableTag reports why an image reference does not identify one image: "latest tag", "no tag" or "".
// A reference with a digest is immutable.
func MutableTag(ref string) string {
	_, tag, digest := splitImage(ref)
	switch {
	case digest != "":
		return ""
	case tag == "":
		return "no tag"
	case tag == "latest":
		return "latest tag"
	}
	return ""
}
