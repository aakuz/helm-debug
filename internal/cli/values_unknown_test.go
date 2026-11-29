package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/release/common"
	rspb "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"sigs.k8s.io/yaml"
)

// unknownChart is a chart record for --unknown tests: defaults, an optional values.schema.json and dependencies.
type unknownChart struct {
	defaults map[string]any
	schema   string
	deps     []*chart.Dependency
}

// unknownRelease stores revision version of release prod/api; a nil ch stores a record without a chart.
func unknownRelease(t *testing.T, c *cluster, version int, ch *unknownChart, user map[string]any) {
	t.Helper()
	rel := &rspb.Release{
		Name: "api", Namespace: "prod", Version: version, Config: user,
		Info: &rspb.Info{Status: common.StatusDeployed, LastDeployed: now},
	}
	if ch != nil {
		rel.Chart = &chart.Chart{
			Metadata: &chart.Metadata{Name: "api", Version: "1.0.0", Dependencies: ch.deps},
			Values:   ch.defaults,
		}
		if ch.schema != "" {
			rel.Chart.Schema = []byte(ch.schema)
		}
	}
	key := fmt.Sprintf("sh.helm.release.v1.api.v%d", version)
	if err := driver.NewSecrets(c.kube.CoreV1().Secrets("prod")).Create(key, rel); err != nil {
		t.Fatal(err)
	}
}

const unknownSecret = "hunter2-s3cr3t-value"

func apiChart() *unknownChart {
	return &unknownChart{
		defaults: map[string]any{
			"replicaCount": 1,
			"image":        map[string]any{"repository": "api", "tag": "latest"},
		},
		deps: []*chart.Dependency{{Name: "postgresql", Version: "12.0.0"}},
	}
}

// typoCluster has revision 1 with typos, a removed key and a subchart key, and a clean revision 2.
func typoCluster(t *testing.T) *cluster {
	c := newCluster(t)
	unknownRelease(t, c, 1, apiChart(), map[string]any{
		"replicaCont": 3,
		"image":       map[string]any{"tagg": unknownSecret},
		"legacyMode":  unknownSecret,
		"postgresql":  map[string]any{"auth": map[string]any{"password": unknownSecret}},
	})
	unknownRelease(t, c, 2, apiChart(), map[string]any{
		"replicaCount": 2,
		"image":        map[string]any{"tag": unknownSecret},
	})
	return c
}

// jsonEqual decodes both documents and compares them, so key order and spacing do not matter.
func jsonEqual(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("not json: %v\n%s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad want: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

const typoRev1JSON = `{"release":"api","namespace":"prod","revision":1,
	"unknown":[{"path":"image.tagg","hint":"image.tag"},{"path":"legacyMode"},{"path":"replicaCont","hint":"replicaCount"}],
	"skipped":["postgresql"]}`

func TestValuesUnknownJSON(t *testing.T) {
	t.Parallel()
	out, _, err := runValues(t, typoCluster(t), "api", "--revision", "1", "--unknown", "-o", "json")
	wantProblems(t, err, true)
	jsonEqual(t, []byte(out), typoRev1JSON)
}

func TestValuesUnknownYAML(t *testing.T) {
	t.Parallel()
	out, _, err := runValues(t, typoCluster(t), "api", "--revision", "1", "--unknown", "-o", "yaml")
	wantProblems(t, err, true)
	b, err := yaml.YAMLToJSON([]byte(out))
	if err != nil {
		t.Fatalf("not yaml: %v\n%s", err, out)
	}
	jsonEqual(t, b, typoRev1JSON)
}

func TestValuesUnknownCleanJSONHasEmptyArrays(t *testing.T) {
	t.Parallel()
	out, _, err := runValues(t, typoCluster(t), "api", "--unknown", "-o", "json")
	wantProblems(t, err, false)
	jsonEqual(t, []byte(out), `{"release":"api","namespace":"prod","revision":2,"unknown":[],"skipped":[]}`)
}

func TestValuesUnknownExitCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		user map[string]any
		want bool
	}{
		{"unknown key", map[string]any{"replicaCont": 1}, true},
		{"only skipped subchart keys", map[string]any{"postgresql": map[string]any{"x": 1}}, false},
		{"all known", map[string]any{"replicaCount": 1}, false},
		{"no user values", nil, false},
		{"global only", map[string]any{"global": map[string]any{"x": 1}}, false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			unknownRelease(t, c, 1, apiChart(), tt.user)
			_, _, err := runValues(t, c, "api", "--unknown")
			wantProblems(t, err, tt.want)
		})
	}
}

func TestValuesUnknownRevision(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		args     []string
		revision float64
		problems bool
	}{
		{"long flag picks revision 1", []string{"--revision", "1"}, 1, true},
		{"short flag picks revision 2", []string{"-r", "2"}, 2, false},
		{"default is latest", nil, 2, false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"api", "--unknown", "-o", "json"}, tt.args...)
			out, _, err := runValues(t, typoCluster(t), args...)
			wantProblems(t, err, tt.problems)
			var got struct{ Revision float64 }
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("not json: %v\n%s", err, out)
			}
			if got.Revision != tt.revision {
				t.Errorf("revision = %v, want %v", got.Revision, tt.revision)
			}
		})
	}
}

func TestValuesUnknownFlagConflicts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		extra func(path string) []string
		want  string
	}{
		{"all", func(string) []string { return []string{"--all"} }, "--unknown cannot be combined with --all"},
		{"output-file", func(path string) []string { return []string{"--output-file", path} }, "--unknown cannot be combined with --output-file"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "values.yaml")
			args := append([]string{"api", "--unknown"}, tt.extra(path)...)
			out, _, err := runValues(t, typoCluster(t), args...)
			if err == nil || errors.Is(err, ErrProblems) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
			if strings.Contains(out, unknownSecret) {
				t.Errorf("value leaked to stdout: %s", out)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("output file must not be written with --unknown, stat err = %v", err)
			}
		})
	}
}

func TestValuesUnknownNoChart(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	unknownRelease(t, c, 1, nil, map[string]any{"a": 1})
	_, _, err := runValues(t, c, "api", "--unknown")
	if err == nil || errors.Is(err, ErrProblems) || !strings.Contains(err.Error(), "release record has no chart") {
		t.Fatalf("err = %v, want release record has no chart", err)
	}
}

func TestValuesUnknownInvalidSchema(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	ch := apiChart()
	ch.schema = `{not json`
	unknownRelease(t, c, 1, ch, map[string]any{"a": 1})
	_, _, err := runValues(t, c, "api", "--unknown")
	if err == nil || errors.Is(err, ErrProblems) || !strings.Contains(err.Error(), "parse values.schema.json") {
		t.Fatalf("err = %v, want parse values.schema.json error", err)
	}
}

func TestValuesUnknownSchemaAndAlias(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	unknownRelease(t, c, 1, &unknownChart{
		defaults: map[string]any{"replicaCount": 1},
		schema:   `{"properties":{"ingress":{"$ref":"#/definitions/ingress"}},"definitions":{"ingress":{"properties":{"enabled":{}}}}}`,
		deps:     []*chart.Dependency{{Name: "redis", Alias: "cache"}},
	}, map[string]any{
		"ingress": map[string]any{"enabled": true, "enabeld": true},
		"cache":   map[string]any{"bogus": 1},
	})
	out, _, err := runValues(t, c, "api", "--unknown", "-o", "json")
	wantProblems(t, err, true)
	jsonEqual(t, []byte(out), `{"release":"api","namespace":"prod","revision":1,
		"unknown":[{"path":"ingress.enabeld","hint":"ingress.enabled"}],"skipped":["cache"]}`)
}

// Values are never printed in --unknown mode, in any format, and no secrets warning is needed.
func TestValuesUnknownNeverPrintsValues(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
	}{
		{"table", []string{"api", "-r", "1", "--unknown"}},
		{"json", []string{"api", "-r", "1", "--unknown", "-o", "json"}},
		{"yaml", []string{"api", "-r", "1", "--unknown", "-o", "yaml"}},
		{"verbose with unknown keys", []string{"api", "-r", "1", "--unknown", "--verbose"}},
		{"verbose clean", []string{"api", "-r", "2", "--unknown", "--verbose"}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, errOut, err := runValues(t, typoCluster(t), tt.args...)
			if err != nil && !errors.Is(err, ErrProblems) {
				t.Fatalf("%v", err)
			}
			if strings.Contains(out+errOut, unknownSecret) {
				t.Errorf("value leaked:\n%s\n%s", out, errOut)
			}
			if err != nil && strings.Contains(err.Error(), unknownSecret) {
				t.Errorf("value leaked in error: %v", err)
			}
			if strings.Contains(errOut, "may contain secrets") {
				t.Errorf("unexpected secrets warning in --unknown mode: %q", errOut)
			}
		})
	}
}

func TestValuesUnknownTable(t *testing.T) {
	t.Parallel()
	out, _, err := runValues(t, typoCluster(t), "api", "--revision", "1", "--unknown")
	wantProblems(t, err, true)
	for _, want := range []string{"KEY", "HINT", "image.tagg", "legacyMode", "replicaCont", "replicaCount"} {
		if !strings.Contains(out, want) {
			t.Errorf("table lacks %q:\n%s", want, out)
		}
	}
	golden(t, out)
}

const (
	unknownNote       = "note: offline check; a key the chart defines may still be unused by its templates"
	unknownNotChecked = "not checked: postgresql (subchart defaults are not stored in the release record)"
)

func TestValuesUnknownTableClean(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		user           map[string]any
		wantNotChecked bool
	}{
		{"nothing skipped", map[string]any{"replicaCount": 2}, false},
		{"subchart skipped", map[string]any{"replicaCount": 2, "postgresql": map[string]any{"x": 1}}, true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			unknownRelease(t, c, 2, apiChart(), tt.user)
			out, _, err := runValues(t, c, "api", "--unknown")
			wantProblems(t, err, false)
			lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
			if lines[0] != "No unknown keys in api revision 2" {
				t.Errorf("first line = %q\n%s", lines[0], out)
			}
			if strings.Contains(out, "KEY") || strings.Contains(out, "HINT") {
				t.Errorf("no table header expected when clean:\n%s", out)
			}
			if !containsLine(lines, unknownNote) {
				t.Errorf("missing note line:\n%s", out)
			}
			if got := containsLine(lines, unknownNotChecked); got != tt.wantNotChecked {
				t.Errorf("not-checked line present = %v, want %v:\n%s", got, tt.wantNotChecked, out)
			}
			if !tt.wantNotChecked && strings.Contains(out, "not checked") {
				t.Errorf("unexpected not checked line:\n%s", out)
			}
		})
	}
}

func containsLine(lines []string, want string) bool {
	for _, l := range lines {
		if strings.TrimSpace(l) == want {
			return true
		}
	}
	return false
}
