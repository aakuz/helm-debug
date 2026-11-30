package kube

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
)

// Notes WebhookMatches adds when it cannot decide exactly.
const (
	NoteNamespaceUnreadable = "namespace labels unreadable, assumed to match"
	NoteMatchConditions     = "matchConditions not evaluated"
)

// AdmissionObject is an object a webhook may intercept: where it lives in the API and the labels its selectors see.
type AdmissionObject struct {
	Group, Version, Resource string
	Namespaced               bool
	Labels                   map[string]string
	// SelectNamespace tells that namespaceSelector applies; the caller sets it for namespaced objects and for a
	// Namespace object (which the API server checks against its own labels), not for other cluster-scoped objects.
	SelectNamespace bool
	// NamespaceLabels are the labels namespaceSelector is evaluated against.
	NamespaceLabels map[string]string
	// NamespaceUnreadable means the labels could not be read; the selector is then assumed to match.
	NamespaceUnreadable bool
}

// WebhookMatches reports whether one entry of a webhook configuration (webhooks[] as unstructured) intercepts the
// object when Helm creates, patches or deletes it, plus notes about what could not be evaluated.
func WebhookMatches(webhook map[string]any, o AdmissionObject) (bool, []string, error) {
	exact := webhook["matchPolicy"] == "Exact"
	rules, _ := webhook["rules"].([]any)
	if !slices.ContainsFunc(rules, func(r any) bool { return ruleMatches(r, o, exact) }) {
		return false, nil, nil
	}
	var notes []string
	if sel, ok := webhook["namespaceSelector"].(map[string]any); ok && o.SelectNamespace {
		switch {
		case o.NamespaceUnreadable:
			notes = append(notes, NoteNamespaceUnreadable)
		default:
			m, err := selectorMatches(sel, o.NamespaceLabels)
			if err != nil {
				return false, nil, fmt.Errorf("namespaceSelector: %w", err)
			}
			if !m {
				return false, nil, nil
			}
		}
	}
	if sel, ok := webhook["objectSelector"].(map[string]any); ok {
		m, err := selectorMatches(sel, o.Labels)
		if err != nil {
			return false, nil, fmt.Errorf("objectSelector: %w", err)
		}
		if !m {
			return false, nil, nil
		}
	}
	if mc, _ := webhook["matchConditions"].([]any); len(mc) > 0 {
		notes = append(notes, NoteMatchConditions)
	}
	return true, notes, nil
}

func ruleMatches(rule any, o AdmissionObject, exact bool) bool {
	r, _ := rule.(map[string]any)
	has := func(key string, want ...string) bool {
		l, _ := r[key].([]any)
		return slices.ContainsFunc(l, func(v any) bool { s, _ := v.(string); return slices.Contains(want, s) })
	}
	if !has("operations", "*", "CREATE", "UPDATE", "DELETE") || !has("apiGroups", "*", o.Group) || !has("resources", "*", "*/*", o.Resource) {
		return false
	}
	// The API server also matches equivalent versions; ignoring the version unless the policy is Exact approximates that.
	if exact && !has("apiVersions", "*", o.Version) {
		return false
	}
	switch r["scope"] {
	case "Cluster":
		return !o.Namespaced
	case "Namespaced":
		return o.Namespaced
	}
	return true
}

// selectorMatches evaluates an unstructured metav1.LabelSelector; an empty selector matches everything.
func selectorMatches(sel map[string]any, set map[string]string) (bool, error) {
	var ls metav1.LabelSelector
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(sel, &ls); err != nil {
		return false, err
	}
	s, err := metav1.LabelSelectorAsSelector(&ls)
	if err != nil {
		return false, err
	}
	return s.Matches(labels.Set(set)), nil
}

// ReadyEndpoints counts the endpoints of EndpointSlices that are ready. An endpoint with no ready condition is
// ready, as the EndpointSlice API defines.
func ReadyEndpoints(endpointSlices []unstructured.Unstructured) int {
	n := 0
	for _, s := range endpointSlices {
		eps, _, _ := unstructured.NestedSlice(s.Object, "endpoints")
		for _, e := range eps {
			m, _ := e.(map[string]any)
			if ready, ok, _ := unstructured.NestedBool(m, "conditions", "ready"); !ok || ready {
				n++
			}
		}
	}
	return n
}

// CAExpiry returns the earliest NotAfter of the certificates in a base64 PEM caBundle. An empty bundle gives the
// zero time and no error.
func CAExpiry(bundle string) (time.Time, error) {
	if bundle == "" {
		return time.Time{}, nil
	}
	data, err := base64.StdEncoding.DecodeString(bundle)
	if err != nil {
		return time.Time{}, err
	}
	var earliest time.Time
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return time.Time{}, err
		}
		if earliest.IsZero() || cert.NotAfter.Before(earliest) {
			earliest = cert.NotAfter
		}
	}
	if earliest.IsZero() {
		return time.Time{}, errors.New("no certificates")
	}
	return earliest.UTC(), nil
}
