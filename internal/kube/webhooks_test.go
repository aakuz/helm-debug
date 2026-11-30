package kube

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestWebhookMatchesRules(t *testing.T) {
	t.Parallel()
	deploy := AdmissionObject{Group: "apps", Version: "v1", Resource: "deployments", Namespaced: true}
	core := AdmissionObject{Group: "", Version: "v1", Resource: "configmaps", Namespaced: true}
	clusterRole := AdmissionObject{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
	// rule builds a rule matching deployments with the given fields overridden.
	rule := func(over obj) obj {
		r := obj{"apiGroups": []any{"apps"}, "apiVersions": []any{"v1"}, "resources": []any{"deployments"}, "operations": []any{"CREATE"}}
		for k, v := range over {
			if v == nil {
				delete(r, k)
				continue
			}
			r[k] = v
		}
		return r
	}
	tests := []struct {
		name    string
		webhook obj
		obj     AdmissionObject
		want    bool
	}{
		{"exact rule", obj{"rules": []any{rule(nil)}}, deploy, true},
		{"no rules", obj{}, deploy, false},
		{"empty rules", obj{"rules": []any{}}, deploy, false},
		{"rule not a map", obj{"rules": []any{"x"}}, deploy, false},

		{"operation UPDATE", obj{"rules": []any{rule(obj{"operations": []any{"UPDATE"}})}}, deploy, true},
		{"operation DELETE", obj{"rules": []any{rule(obj{"operations": []any{"DELETE"}})}}, deploy, true},
		{"operation wildcard", obj{"rules": []any{rule(obj{"operations": []any{"*"}})}}, deploy, true},
		{"CONNECT only", obj{"rules": []any{rule(obj{"operations": []any{"CONNECT"}})}}, deploy, false},
		{"CONNECT and CREATE", obj{"rules": []any{rule(obj{"operations": []any{"CONNECT", "CREATE"}})}}, deploy, true},
		{"no operations", obj{"rules": []any{rule(obj{"operations": nil})}}, deploy, false},

		{"apiGroups wildcard", obj{"rules": []any{rule(obj{"apiGroups": []any{"*"}})}}, deploy, true},
		{"apiGroups other", obj{"rules": []any{rule(obj{"apiGroups": []any{"batch"}})}}, deploy, false},
		{"core group", obj{"rules": []any{rule(obj{"apiGroups": []any{""}, "resources": []any{"configmaps"}})}}, core, true},
		{"core group does not match apps", obj{"rules": []any{rule(obj{"apiGroups": []any{""}})}}, deploy, false},
		{"no apiGroups", obj{"rules": []any{rule(obj{"apiGroups": nil})}}, deploy, false},

		{"resources wildcard", obj{"rules": []any{rule(obj{"resources": []any{"*"}})}}, deploy, true},
		{"resources all with subresources", obj{"rules": []any{rule(obj{"resources": []any{"*/*"}})}}, deploy, true},
		{"subresource only", obj{"rules": []any{rule(obj{"resources": []any{"deployments/status"}})}}, deploy, false},
		{"all subresources of resource", obj{"rules": []any{rule(obj{"resources": []any{"deployments/*"}})}}, deploy, false},
		{"resources other", obj{"rules": []any{rule(obj{"resources": []any{"statefulsets"}})}}, deploy, false},

		{"scope Namespaced, namespaced object", obj{"rules": []any{rule(obj{"scope": "Namespaced"})}}, deploy, true},
		{"scope Cluster, namespaced object", obj{"rules": []any{rule(obj{"scope": "Cluster"})}}, deploy, false},
		{"scope wildcard, namespaced object", obj{"rules": []any{rule(obj{"scope": "*"})}}, deploy, true},
		{"scope Cluster, cluster object", obj{"rules": []any{rule(obj{"apiGroups": []any{"*"}, "resources": []any{"*"}, "scope": "Cluster"})}}, clusterRole, true},
		{"scope Namespaced, cluster object", obj{"rules": []any{rule(obj{"apiGroups": []any{"*"}, "resources": []any{"*"}, "scope": "Namespaced"})}}, clusterRole, false},
		{"scope wildcard, cluster object", obj{"rules": []any{rule(obj{"apiGroups": []any{"*"}, "resources": []any{"*"}, "scope": "*"})}}, clusterRole, true},
		{"scope absent, cluster object", obj{"rules": []any{rule(obj{"apiGroups": []any{"*"}, "resources": []any{"*"}})}}, clusterRole, true},

		{"Exact, version differs", obj{"matchPolicy": "Exact", "rules": []any{rule(obj{"apiVersions": []any{"v1beta1"}})}}, deploy, false},
		{"Exact, version matches", obj{"matchPolicy": "Exact", "rules": []any{rule(nil)}}, deploy, true},
		{"Exact, version wildcard", obj{"matchPolicy": "Exact", "rules": []any{rule(obj{"apiVersions": []any{"*"}})}}, deploy, true},
		{"Equivalent, version differs", obj{"matchPolicy": "Equivalent", "rules": []any{rule(obj{"apiVersions": []any{"v1beta1"}})}}, deploy, true},
		{"policy absent, version differs", obj{"rules": []any{rule(obj{"apiVersions": []any{"v1beta1"}})}}, deploy, true},

		{"second of several rules matches", obj{"rules": []any{
			rule(obj{"resources": []any{"statefulsets"}}),
			rule(obj{"operations": []any{"CONNECT"}}),
			rule(obj{"operations": []any{"DELETE"}}),
		}}, deploy, true},
		{"none of several rules match", obj{"rules": []any{
			rule(obj{"resources": []any{"statefulsets"}}),
			rule(obj{"apiGroups": []any{"batch"}}),
		}}, deploy, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, notes, err := WebhookMatches(tt.webhook, tt.obj)
			if err != nil || got != tt.want || len(notes) != 0 {
				t.Errorf("WebhookMatches = %v, %v, %v; want %v, no notes, no error", got, notes, err, tt.want)
			}
		})
	}
}

func TestWebhookMatchesSelectors(t *testing.T) {
	t.Parallel()
	rule := obj{"apiGroups": []any{"apps"}, "apiVersions": []any{"v1"}, "resources": []any{"deployments"}, "operations": []any{"CREATE"}}
	nsObj := AdmissionObject{Group: "apps", Version: "v1", Resource: "deployments", Namespaced: true,
		Labels: map[string]string{"app": "api", "tier": "web"}, SelectNamespace: true, NamespaceLabels: map[string]string{"team": "a"}}
	// A cluster-scoped object other than a Namespace: namespaceSelector does not apply to it.
	clusterObj := nsObj
	clusterObj.Namespaced, clusterObj.SelectNamespace, clusterObj.NamespaceLabels = false, false, nil
	unreadable := nsObj
	unreadable.NamespaceLabels, unreadable.NamespaceUnreadable = nil, true

	matchLabels := func(k, v string) obj { return obj{"matchLabels": obj{k: v}} }
	expr := func(key, op string, values ...any) obj {
		e := obj{"key": key, "operator": op}
		if values != nil {
			e["values"] = values
		}
		return obj{"matchExpressions": []any{e}}
	}
	conditions := []any{obj{"name": "n", "expression": "false"}}
	bothNotes := []string{NoteNamespaceUnreadable, NoteMatchConditions}

	tests := []struct {
		name    string
		extra   obj
		obj     AdmissionObject
		want    bool
		notes   []string
		wantErr string
	}{
		{name: "no selectors", obj: nsObj, want: true},

		{name: "namespace matchLabels match", extra: obj{"namespaceSelector": matchLabels("team", "a")}, obj: nsObj, want: true},
		{name: "namespace matchLabels differ", extra: obj{"namespaceSelector": matchLabels("team", "b")}, obj: nsObj, want: false},
		{name: "namespace empty selector matches all", extra: obj{"namespaceSelector": obj{}}, obj: nsObj, want: true},
		{name: "namespace In match", extra: obj{"namespaceSelector": expr("team", "In", "a", "b")}, obj: nsObj, want: true},
		{name: "namespace In no match", extra: obj{"namespaceSelector": expr("team", "In", "b", "c")}, obj: nsObj, want: false},
		{name: "namespace NotIn match", extra: obj{"namespaceSelector": expr("team", "NotIn", "b")}, obj: nsObj, want: true},
		{name: "namespace NotIn no match", extra: obj{"namespaceSelector": expr("team", "NotIn", "a")}, obj: nsObj, want: false},
		{name: "namespace NotIn on missing key matches", extra: obj{"namespaceSelector": expr("env", "NotIn", "prod")}, obj: nsObj, want: true},
		{name: "namespace Exists match", extra: obj{"namespaceSelector": expr("team", "Exists")}, obj: nsObj, want: true},
		{name: "namespace Exists no match", extra: obj{"namespaceSelector": expr("env", "Exists")}, obj: nsObj, want: false},
		{name: "namespace DoesNotExist match", extra: obj{"namespaceSelector": expr("env", "DoesNotExist")}, obj: nsObj, want: true},
		{name: "namespace DoesNotExist no match", extra: obj{"namespaceSelector": expr("team", "DoesNotExist")}, obj: nsObj, want: false},
		{name: "namespace labels and expressions are ANDed", extra: obj{"namespaceSelector": obj{
			"matchLabels":      obj{"team": "a"},
			"matchExpressions": []any{obj{"key": "env", "operator": "Exists"}},
		}}, obj: nsObj, want: false},
		{name: "namespace selector ignored for cluster-scoped object", extra: obj{"namespaceSelector": matchLabels("team", "b")}, obj: clusterObj, want: true},
		{name: "invalid namespace selector ignored for cluster-scoped object", extra: obj{"namespaceSelector": expr("team", "Bad", "a")}, obj: clusterObj, want: true},
		{name: "namespace unreadable assumed to match", extra: obj{"namespaceSelector": matchLabels("team", "b")}, obj: unreadable, want: true, notes: []string{NoteNamespaceUnreadable}},
		{name: "namespace unreadable without selector has no note", obj: unreadable, want: true},
		{name: "namespace unreadable, object selector differs", extra: obj{
			"namespaceSelector": matchLabels("team", "b"), "objectSelector": matchLabels("app", "x"),
		}, obj: unreadable, want: false},

		{name: "object matchLabels match", extra: obj{"objectSelector": matchLabels("app", "api")}, obj: nsObj, want: true},
		{name: "object matchLabels differ", extra: obj{"objectSelector": matchLabels("app", "x")}, obj: nsObj, want: false},
		{name: "object empty selector matches all", extra: obj{"objectSelector": obj{}}, obj: nsObj, want: true},
		{name: "object In match", extra: obj{"objectSelector": expr("tier", "In", "web")}, obj: nsObj, want: true},
		{name: "object NotIn no match", extra: obj{"objectSelector": expr("tier", "NotIn", "web")}, obj: nsObj, want: false},
		{name: "object Exists match", extra: obj{"objectSelector": expr("app", "Exists")}, obj: nsObj, want: true},
		{name: "object DoesNotExist no match", extra: obj{"objectSelector": expr("app", "DoesNotExist")}, obj: nsObj, want: false},
		{name: "object selector applies to cluster-scoped object", extra: obj{"objectSelector": matchLabels("app", "x")}, obj: clusterObj, want: false},
		{name: "both selectors match", extra: obj{
			"namespaceSelector": matchLabels("team", "a"), "objectSelector": matchLabels("app", "api"),
		}, obj: nsObj, want: true},
		{name: "namespace matches, object differs", extra: obj{
			"namespaceSelector": matchLabels("team", "a"), "objectSelector": matchLabels("app", "x"),
		}, obj: nsObj, want: false},

		{name: "match conditions note", extra: obj{"matchConditions": conditions}, obj: nsObj, want: true, notes: []string{NoteMatchConditions}},
		{name: "empty match conditions no note", extra: obj{"matchConditions": []any{}}, obj: nsObj, want: true},
		{name: "match conditions, object differs", extra: obj{"matchConditions": conditions, "objectSelector": matchLabels("app", "x")}, obj: nsObj, want: false},
		{name: "both notes", extra: obj{"namespaceSelector": matchLabels("team", "b"), "matchConditions": conditions}, obj: unreadable, want: true, notes: bothNotes},

		{name: "rules do not match, selectors not evaluated", extra: obj{
			"rules":             []any{obj{"apiGroups": []any{"batch"}, "resources": []any{"jobs"}, "operations": []any{"CREATE"}}},
			"namespaceSelector": expr("team", "Bad", "a"),
		}, obj: nsObj, want: false},
		{name: "namespace selector bad operator", extra: obj{"namespaceSelector": expr("team", "Bad", "a")}, obj: nsObj, wantErr: "namespaceSelector"},
		{name: "namespace selector In without values", extra: obj{"namespaceSelector": expr("team", "In")}, obj: nsObj, wantErr: "namespaceSelector"},
		{name: "object selector bad operator", extra: obj{"objectSelector": expr("app", "Bad", "a")}, obj: nsObj, wantErr: "objectSelector"},
		{name: "object selector wrong shape", extra: obj{"objectSelector": obj{"matchLabels": "app=api"}}, obj: nsObj, wantErr: "objectSelector"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wh := obj{"rules": []any{rule}}
			for k, v := range tt.extra {
				wh[k] = v
			}
			got, notes, err := WebhookMatches(wh, tt.obj)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || got || notes != nil {
					t.Errorf("WebhookMatches = %v, %v, %v; want false, no notes, error mentioning %q", got, notes, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want || !reflect.DeepEqual(notes, tt.notes) {
				t.Errorf("WebhookMatches = %v, %#v, %v; want %v, %#v", got, notes, err, tt.want, tt.notes)
			}
		})
	}
}

func TestReadyEndpoints(t *testing.T) {
	t.Parallel()
	slice := func(eps ...any) unstructured.Unstructured {
		return unstructured.Unstructured{Object: obj{"endpoints": eps}}
	}
	ready := func(v any) obj { return obj{"conditions": obj{"ready": v}} }
	tests := []struct {
		name   string
		slices []unstructured.Unstructured
		want   int
	}{
		{"nil slices", nil, 0},
		{"no endpoints field", []unstructured.Unstructured{{Object: obj{"kind": "EndpointSlice"}}}, 0},
		{"empty endpoints", []unstructured.Unstructured{slice()}, 0},
		{"ready true", []unstructured.Unstructured{slice(ready(true))}, 1},
		{"ready false", []unstructured.Unstructured{slice(ready(false))}, 0},
		{"ready null counts as ready", []unstructured.Unstructured{slice(ready(nil))}, 1},
		{"empty conditions count as ready", []unstructured.Unstructured{slice(obj{"conditions": obj{}})}, 1},
		{"missing conditions count as ready", []unstructured.Unstructured{slice(obj{"addresses": []any{"10.0.0.1"}})}, 1},
		{"serving without ready counts as ready", []unstructured.Unstructured{slice(obj{"conditions": obj{"serving": false}})}, 1},
		{"mixed in one slice", []unstructured.Unstructured{slice(ready(true), ready(false), ready(nil), obj{})}, 3},
		{"several slices", []unstructured.Unstructured{
			slice(ready(true), ready(false)),
			slice(),
			slice(ready(false)),
			slice(ready(true), ready(true)),
		}, 3},
		{"all not ready across slices", []unstructured.Unstructured{slice(ready(false)), slice(ready(false))}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ReadyEndpoints(tt.slices); got != tt.want {
				t.Errorf("ReadyEndpoints = %d, want %d", got, tt.want)
			}
		})
	}
}

// testCertPEM returns a PEM-encoded self-signed certificate that expires at notAfter.
func testCertPEM(t *testing.T, notAfter time.Time) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "webhook"},
		NotBefore:    notAfter.Add(-24 * time.Hour),
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestCAExpiry(t *testing.T) {
	t.Parallel()
	early := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	mid := time.Date(2028, 6, 15, 0, 0, 0, 0, time.UTC)
	late := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	earlyPEM, midPEM, latePEM := testCertPEM(t, early), testCertPEM(t, mid), testCertPEM(t, late)
	// The same instant as early, given in another zone: the result must still be in UTC.
	earlyOffset := testCertPEM(t, early.In(time.FixedZone("UTC+5", 5*3600)))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not a key")}))
	badCertPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not der")}))
	b64 := func(parts ...string) string {
		return base64.StdEncoding.EncodeToString([]byte(strings.Join(parts, "")))
	}

	tests := []struct {
		name    string
		bundle  string
		want    time.Time
		wantErr string
	}{
		{name: "empty bundle", bundle: "", want: time.Time{}},
		{name: "one certificate", bundle: b64(midPEM), want: mid},
		{name: "earliest first", bundle: b64(earlyPEM, midPEM, latePEM), want: early},
		{name: "earliest in the middle", bundle: b64(latePEM, earlyPEM, midPEM), want: early},
		{name: "earliest last", bundle: b64(latePEM, midPEM, earlyPEM), want: early},
		{name: "non-certificate blocks skipped", bundle: b64(keyPEM, latePEM, keyPEM, midPEM), want: mid},
		{name: "text around blocks ignored", bundle: b64("# CA bundle\n", latePEM, "trailing\n"), want: late},
		{name: "result in UTC", bundle: b64(earlyOffset), want: early},
		{name: "bad base64", bundle: "!!!", wantErr: "illegal base64"},
		{name: "raw PEM, not base64", bundle: midPEM, wantErr: "illegal base64"},
		{name: "garbage, no PEM", bundle: b64("not a cert"), wantErr: "no certificates"},
		{name: "only non-certificate blocks", bundle: b64(keyPEM), wantErr: "no certificates"},
		{name: "certificate block with bad DER", bundle: b64(midPEM, badCertPEM), wantErr: "x509"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := CAExpiry(tt.bundle)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !got.IsZero() {
					t.Errorf("CAExpiry = %v, %v; want zero time, error containing %q", got, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("CAExpiry: %v", err)
			}
			if !got.Equal(tt.want) {
				t.Errorf("CAExpiry = %v, want %v", got, tt.want)
			}
			if !got.IsZero() && got.Location() != time.UTC {
				t.Errorf("CAExpiry location = %v, want UTC", got.Location())
			}
		})
	}
}
