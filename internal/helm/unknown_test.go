package helm

import (
	"reflect"
	"strings"
	"testing"
	"time"

	chart "helm.sh/helm/v4/pkg/chart/v2"
)

func TestUnknownValues(t *testing.T) {
	t.Parallel()
	appDefaults := map[string]any{
		"replicaCount": 1,
		"image":        map[string]any{"repository": "nginx", "tag": "1.0"},
	}
	cases := []struct {
		name        string
		defaults    map[string]any
		schema      string
		deps        []*chart.Dependency
		user        map[string]any
		wantUnknown []UnknownKey
		wantSkipped []string
	}{
		{
			name:     "nil user values",
			defaults: appDefaults,
			user:     nil,
		},
		{
			name:     "all keys known",
			defaults: appDefaults,
			user:     map[string]any{"replicaCount": 3, "image": map[string]any{"tag": "2.0"}},
		},
		{
			name:        "top-level typo gets a hint",
			defaults:    appDefaults,
			user:        map[string]any{"replicaCont": 3},
			wantUnknown: []UnknownKey{{Path: "replicaCont", Hint: "replicaCount"}},
		},
		{
			name:        "removed key has no hint",
			defaults:    appDefaults,
			user:        map[string]any{"legacyMode": true},
			wantUnknown: []UnknownKey{{Path: "legacyMode"}},
		},
		{
			name:        "keys are case-sensitive",
			defaults:    appDefaults,
			user:        map[string]any{"ReplicaCount": 3},
			wantUnknown: []UnknownKey{{Path: "ReplicaCount", Hint: "replicaCount"}},
		},
		{
			name:        "nested typo reports full path and full hint path",
			defaults:    appDefaults,
			user:        map[string]any{"image": map[string]any{"tagg": "2.0"}},
			wantUnknown: []UnknownKey{{Path: "image.tagg", Hint: "image.tag"}},
		},
		{
			name:        "unknown key is not descended into",
			defaults:    appDefaults,
			user:        map[string]any{"extra": map[string]any{"deep": map[string]any{"x": 1}}},
			wantUnknown: []UnknownKey{{Path: "extra"}},
		},
		{
			name:     "results sorted by path",
			defaults: appDefaults,
			user: map[string]any{
				"zeta":  1,
				"alpha": 1,
				"image": map[string]any{"tagg": "x"},
			},
			wantUnknown: []UnknownKey{{Path: "alpha"}, {Path: "image.tagg", Hint: "image.tag"}, {Path: "zeta"}},
		},
		{
			name:     "empty map default is open",
			defaults: map[string]any{"podAnnotations": map[string]any{}},
			user:     map[string]any{"podAnnotations": map[string]any{"anything": "x", "nested": map[string]any{"y": 1}}},
		},
		{
			name:     "null default is open",
			defaults: map[string]any{"resources": nil},
			user:     map[string]any{"resources": map[string]any{"limits": map[string]any{"cpu": "1"}}},
		},
		{
			name:     "scalar default without schema is not descended",
			defaults: map[string]any{"port": 80},
			user:     map[string]any{"port": map[string]any{"whatever": 1}},
		},
		{
			name:     "lists are not descended",
			defaults: map[string]any{"tolerations": []any{map[string]any{"key": "a"}}},
			user:     map[string]any{"tolerations": []any{map[string]any{"bogus": "b"}}},
		},
		{
			name:        "schema properties make keys known and are descended without a default",
			defaults:    map[string]any{},
			schema:      `{"properties":{"replicaCount":{},"image":{"type":"object","properties":{"tag":{}}}}}`,
			user:        map[string]any{"replicaCount": 1, "image": map[string]any{"tag": "x", "tagz": "y"}},
			wantUnknown: []UnknownKey{{Path: "image.tagz", Hint: "image.tag"}},
		},
		{
			name:        "known keys are the union of default keys and schema properties",
			defaults:    map[string]any{"image": map[string]any{"tag": ""}},
			schema:      `{"properties":{"image":{"properties":{"pullPolicy":{}}}}}`,
			user:        map[string]any{"image": map[string]any{"pullPolicy": "Always", "tag": "x", "bad": 1}},
			wantUnknown: []UnknownKey{{Path: "image.bad", Hint: "image.tag"}},
		},
		{
			name:        "patternProperties make matching keys known",
			defaults:    map[string]any{},
			schema:      `{"patternProperties":{"^x-":{}}}`,
			user:        map[string]any{"x-foo": 1, "x-bar": 2, "y": 3},
			wantUnknown: []UnknownKey{{Path: "y"}},
		},
		{
			name:     "additionalProperties true opens the level",
			defaults: map[string]any{"extra": map[string]any{"a": 1}},
			schema:   `{"properties":{"extra":{"additionalProperties":true}}}`,
			user:     map[string]any{"extra": map[string]any{"b": 1}},
		},
		{
			name:     "additionalProperties schema object opens the level",
			defaults: map[string]any{"extra": map[string]any{"a": 1}},
			schema:   `{"properties":{"extra":{"additionalProperties":{"type":"string"}}}}`,
			user:     map[string]any{"extra": map[string]any{"b": "x"}},
		},
		{
			name:        "absent additionalProperties does not open the level",
			defaults:    map[string]any{"extra": map[string]any{"aa": 1}},
			schema:      `{"properties":{"extra":{"type":"object"}}}`,
			user:        map[string]any{"extra": map[string]any{"ab": 1}},
			wantUnknown: []UnknownKey{{Path: "extra.ab", Hint: "extra.aa"}},
		},
		{
			name:     "root additionalProperties true opens the top level",
			defaults: map[string]any{"a": 1},
			schema:   `{"additionalProperties":true,"properties":{"a":{}}}`,
			user:     map[string]any{"extra": 1},
		},
		{
			name:     "root additionalProperties schema object opens the top level",
			defaults: map[string]any{"a": 1},
			schema:   `{"additionalProperties":{},"properties":{"a":{}}}`,
			user:     map[string]any{"extra": 1},
		},
		{
			name:     "open root still skips dependencies and ignores global",
			defaults: map[string]any{"a": 1},
			schema:   `{"additionalProperties":true,"properties":{"a":{}}}`,
			deps:     []*chart.Dependency{{Name: "postgresql"}},
			user: map[string]any{
				"extra":      1,
				"postgresql": map[string]any{"auth": map[string]any{}},
				"global":     map[string]any{"x": 1},
			},
			wantSkipped: []string{"postgresql"},
		},
		{
			name:        "local $ref to definitions",
			defaults:    map[string]any{},
			schema:      `{"properties":{"image":{"$ref":"#/definitions/img"}},"definitions":{"img":{"properties":{"tag":{}}}}}`,
			user:        map[string]any{"image": map[string]any{"tag": "x", "tg": "y"}},
			wantUnknown: []UnknownKey{{Path: "image.tg", Hint: "image.tag"}},
		},
		{
			name:        "local $ref to $defs",
			defaults:    map[string]any{},
			schema:      `{"properties":{"image":{"$ref":"#/$defs/img"}},"$defs":{"img":{"properties":{"tag":{}}}}}`,
			user:        map[string]any{"image": map[string]any{"tag": "x", "tg": "y"}},
			wantUnknown: []UnknownKey{{Path: "image.tg", Hint: "image.tag"}},
		},
		{
			name:     "recursive $ref resolves at every level of user data",
			defaults: map[string]any{},
			schema: `{"properties":{"tree":{"$ref":"#/definitions/node"}},` +
				`"definitions":{"node":{"properties":{"child":{"$ref":"#/definitions/node"}}}}}`,
			user: map[string]any{"tree": map[string]any{"child": map[string]any{"child": map[string]any{
				"child": map[string]any{}, "bogus": 1,
			}}}},
			wantUnknown: []UnknownKey{{Path: "tree.child.child.bogus"}},
		},
		{
			name:     "dependency name and alias are skipped, sorted",
			defaults: map[string]any{},
			deps: []*chart.Dependency{
				{Name: "postgresql"},
				{Name: "redis", Alias: "cache"},
				{Name: "mongodb"},
			},
			user: map[string]any{
				"postgresql": map[string]any{"auth": map[string]any{"password": "x"}},
				"cache":      map[string]any{"bogus": 1},
				"redis":      map[string]any{"bogus": 1},
			},
			// alias wins: the dependency is addressed as "cache", so "redis" is an ordinary unknown key
			wantUnknown: []UnknownKey{{Path: "redis"}},
			wantSkipped: []string{"cache", "postgresql"},
		},
		{
			name:        "dependency key is skipped even when the parent defaults it",
			defaults:    map[string]any{"postgresql": map[string]any{"enabled": true}},
			deps:        []*chart.Dependency{{Name: "postgresql"}},
			user:        map[string]any{"postgresql": map[string]any{"enabled": false, "auth": map[string]any{}}},
			wantSkipped: []string{"postgresql"},
		},
		{
			name:     "global is ignored and not descended",
			defaults: appDefaults,
			user:     map[string]any{"global": map[string]any{"imageRegistry": "r", "anything": map[string]any{"x": 1}}},
		},
		{
			name:        "nested global is an ordinary key",
			defaults:    appDefaults,
			user:        map[string]any{"image": map[string]any{"global": 1}},
			wantUnknown: []UnknownKey{{Path: "image.global"}},
		},
		{
			name:        "hint tie-break picks the alphabetically first",
			defaults:    map[string]any{"bb": 1, "aa": 1},
			user:        map[string]any{"ab": 1},
			wantUnknown: []UnknownKey{{Path: "ab", Hint: "aa"}},
		},
		{
			name:        "hint picks the smallest distance",
			defaults:    map[string]any{"service": 1, "serviceAccount": 1},
			user:        map[string]any{"serviceAcount": 1},
			wantUnknown: []UnknownKey{{Path: "serviceAcount", Hint: "serviceAccount"}},
		},
		{
			name:        "one-letter key never gets a hint",
			defaults:    map[string]any{"ab": 1},
			user:        map[string]any{"q": 1},
			wantUnknown: []UnknownKey{{Path: "q"}},
		},
		{
			name:        "one-letter key: even distance 1 is not hinted",
			defaults:    map[string]any{"a": 1},
			user:        map[string]any{"b": 1},
			wantUnknown: []UnknownKey{{Path: "b"}},
		},
		{
			name:        "two-letter key: distance 1 is within threshold",
			defaults:    map[string]any{"aa": 1},
			user:        map[string]any{"ab": 1},
			wantUnknown: []UnknownKey{{Path: "ab", Hint: "aa"}},
		},
		{
			name:        "two-letter key: distance 2 exceeds threshold",
			defaults:    map[string]any{"cd": 1},
			user:        map[string]any{"ab": 1},
			wantUnknown: []UnknownKey{{Path: "ab"}},
		},
		{
			name:        "three-letter key: distance 2 is within threshold",
			defaults:    map[string]any{"abc": 1},
			user:        map[string]any{"axy": 1},
			wantUnknown: []UnknownKey{{Path: "axy", Hint: "abc"}},
		},
		{
			name:        "short key: distance 2 is within threshold",
			defaults:    map[string]any{"abcde": 1},
			user:        map[string]any{"abxye": 1},
			wantUnknown: []UnknownKey{{Path: "abxye", Hint: "abcde"}},
		},
		{
			name:        "short key: distance 3 exceeds threshold",
			defaults:    map[string]any{"abcde": 1},
			user:        map[string]any{"axyze": 1},
			wantUnknown: []UnknownKey{{Path: "axyze"}},
		},
		{
			name:        "long key: distance len/3 is within threshold",
			defaults:    map[string]any{"abcdefghi": 1},
			user:        map[string]any{"abcxyzghi": 1},
			wantUnknown: []UnknownKey{{Path: "abcxyzghi", Hint: "abcdefghi"}},
		},
		{
			name:        "long key: distance above len/3 exceeds threshold",
			defaults:    map[string]any{"abcdefghi": 1},
			user:        map[string]any{"abwxyzghi": 1},
			wantUnknown: []UnknownKey{{Path: "abwxyzghi"}},
		},
		{
			name:        "hint candidates include schema property names",
			defaults:    map[string]any{},
			schema:      `{"properties":{"nodeSelector":{}}}`,
			user:        map[string]any{"nodeSelecter": map[string]any{}},
			wantUnknown: []UnknownKey{{Path: "nodeSelecter", Hint: "nodeSelector"}},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ch := &chart.Chart{
				Metadata: &chart.Metadata{Name: "app", Version: "1.0.0", Dependencies: tt.deps},
				Values:   tt.defaults,
			}
			if tt.schema != "" {
				ch.Schema = []byte(tt.schema)
			}
			unknown, skipped, err := UnknownValues(ch, tt.user)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if unknown == nil || skipped == nil {
				t.Fatalf("want non-nil slices, got unknown=%#v skipped=%#v", unknown, skipped)
			}
			wantUnknown := tt.wantUnknown
			if wantUnknown == nil {
				wantUnknown = []UnknownKey{}
			}
			wantSkipped := tt.wantSkipped
			if wantSkipped == nil {
				wantSkipped = []string{}
			}
			if !reflect.DeepEqual(unknown, wantUnknown) {
				t.Errorf("unknown = %#v\nwant      %#v", unknown, wantUnknown)
			}
			if !reflect.DeepEqual(skipped, wantSkipped) {
				t.Errorf("skipped = %#v\nwant      %#v", skipped, wantSkipped)
			}
		})
	}
}

func TestUnknownValuesNilMetadata(t *testing.T) {
	t.Parallel()
	unknown, skipped, err := UnknownValues(&chart.Chart{Values: map[string]any{"aa": 1}}, map[string]any{"aa": 2, "ab": 1})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unknown, []UnknownKey{{Path: "ab", Hint: "aa"}}) || len(skipped) != 0 {
		t.Errorf("unknown = %#v, skipped = %#v", unknown, skipped)
	}
}

func TestUnknownValuesInvalidSchema(t *testing.T) {
	t.Parallel()
	ch := &chart.Chart{Metadata: &chart.Metadata{Name: "app"}, Schema: []byte(`{not json`)}
	_, _, err := UnknownValues(ch, map[string]any{"a": 1})
	if err == nil || !strings.Contains(err.Error(), "parse values.schema.json") {
		t.Fatalf("err = %v, want parse values.schema.json error", err)
	}
}

// A $ref chain that never reaches a schema with properties must not loop forever. What gets
// reported in that case is left to the implementation; only termination is asserted.
func TestUnknownValuesRefCycleTerminates(t *testing.T) {
	t.Parallel()
	ch := &chart.Chart{
		Metadata: &chart.Metadata{Name: "app"},
		Schema: []byte(`{"properties":{"loop":{"$ref":"#/definitions/a"},"self":{"$ref":"#/definitions/s"}},` +
			`"definitions":{"a":{"$ref":"#/definitions/b"},"b":{"$ref":"#/definitions/a"},"s":{"$ref":"#/definitions/s"}}}`),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = UnknownValues(ch, map[string]any{
			"loop": map[string]any{"x": 1},
			"self": map[string]any{"y": 1},
		})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("UnknownValues did not return: $ref cycle not guarded")
	}
}

func TestLevenshtein(t *testing.T) {
	t.Parallel()
	cases := []struct {
		a, b string
		want int
	}{
		{"", "", 0},
		{"abc", "", 3},
		{"", "abc", 3},
		{"abc", "abc", 0},
		{"a", "A", 1},
		{"kitten", "sitting", 3},
		{"flaw", "lawn", 2},
		{"replicaCont", "replicaCount", 1},
		{"tagg", "tag", 1},
		{"ab", "ba", 2},
	}
	for _, tt := range cases {
		t.Run(tt.a+"_"+tt.b, func(t *testing.T) {
			t.Parallel()
			if got := levenshtein(tt.a, tt.b); got != tt.want {
				t.Errorf("levenshtein(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
			}
			if got := levenshtein(tt.b, tt.a); got != tt.want {
				t.Errorf("levenshtein(%q, %q) = %d, want %d (not symmetric)", tt.b, tt.a, got, tt.want)
			}
		})
	}
}
