package helm

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	chart "helm.sh/helm/v4/pkg/chart/v2"
)

// UnknownKey is a user-supplied values key that the chart neither defaults nor declares in its schema.
type UnknownKey struct {
	Path string `json:"path"`
	Hint string `json:"hint,omitempty"`
}

// UnknownValues returns the unknown user keys (sorted by Path) and the top-level keys of subcharts that
// could not be checked (sorted).
//
// Subchart keys are skipped because the release record stores only the parent chart's defaults.
// Schema support is deliberately minimal: properties, patternProperties, additionalProperties and local
// $ref ("#/definitions/X", "#/$defs/X"). Anything else (allOf, oneOf, remote refs, ...) is ignored, which
// can only make a level look stricter or looser, never invent a key.
func UnknownValues(ch *chart.Chart, user map[string]any) (unknown []UnknownKey, skipped []string, err error) {
	var root any
	if len(ch.Schema) > 0 {
		if err := json.Unmarshal(ch.Schema, &root); err != nil {
			return nil, nil, fmt.Errorf("parse values.schema.json: %w", err)
		}
	}
	rootMap, _ := root.(map[string]any)
	w := &unknownWalker{root: rootMap, deps: map[string]bool{}, unknown: []UnknownKey{}}
	if ch.Metadata != nil {
		for _, d := range ch.Metadata.Dependencies {
			if d.Alias != "" {
				w.deps[d.Alias] = true
			} else {
				w.deps[d.Name] = true
			}
		}
	}
	w.walk("", user, ch.Values, w.resolve(rootMap), true)
	sort.Slice(w.unknown, func(i, j int) bool { return w.unknown[i].Path < w.unknown[j].Path })
	if w.skipped == nil {
		w.skipped = []string{}
	}
	slices.Sort(w.skipped)
	return w.unknown, w.skipped, nil
}

type unknownWalker struct {
	root    map[string]any
	deps    map[string]bool
	unknown []UnknownKey
	skipped []string
}

// resolve follows $ref chains. Resolving per lookup, not up front, lets a recursive schema keep
// resolving at every depth of user data while a pure ref loop still terminates.
func (w *unknownWalker) resolve(node any) map[string]any {
	seen := map[string]bool{}
	for {
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		ref, ok := m["$ref"].(string)
		if !ok {
			return m
		}
		if seen[ref] {
			return nil
		}
		seen[ref] = true
		node = w.lookupRef(ref)
	}
}

func (w *unknownWalker) lookupRef(ref string) any {
	for _, section := range []string{"definitions", "$defs"} {
		if name, ok := strings.CutPrefix(ref, "#/"+section+"/"); ok {
			defs, _ := w.root[section].(map[string]any)
			return defs[name]
		}
	}
	return nil
}

func (w *unknownWalker) walk(prefix string, user, defaults map[string]any, node map[string]any, top bool) {
	props, _ := node["properties"].(map[string]any)
	patterns, _ := node["patternProperties"].(map[string]any)
	rootOpen := top && allowsExtraKeys(node)
	for key, val := range user {
		if top {
			if key == "global" {
				continue
			}
			if w.deps[key] {
				w.skipped = append(w.skipped, key)
				continue
			}
		}
		path := prefix + key
		_, inDefaults := defaults[key]
		_, inProps := props[key]
		if !inDefaults && !inProps && !matchesAny(patterns, key) {
			if !rootOpen {
				w.unknown = append(w.unknown, UnknownKey{Path: path, Hint: hint(prefix, key, defaults, props)})
			}
			continue
		}
		child, ok := val.(map[string]any)
		if !ok {
			continue
		}
		childDefaults, defaultIsMap := defaults[key].(map[string]any)
		if inDefaults && (defaults[key] == nil || defaultIsMap && len(childDefaults) == 0) {
			continue
		}
		childNode := w.resolve(props[key])
		if allowsExtraKeys(childNode) {
			continue
		}
		_, hasProps := childNode["properties"]
		_, hasPatterns := childNode["patternProperties"]
		if len(childDefaults) == 0 && !hasProps && !hasPatterns {
			continue
		}
		w.walk(path+".", child, childDefaults, childNode, false)
	}
}

// allowsExtraKeys reports whether the schema node accepts arbitrary extra keys. An absent additionalProperties
// does not: JSON Schema allows extras then, but a chart that lists properties and omits it almost
// always means "these are the keys".
func allowsExtraKeys(node map[string]any) bool {
	switch ap := node["additionalProperties"].(type) {
	case bool:
		return ap
	case map[string]any:
		return true
	}
	return false
}

func matchesAny(patterns map[string]any, key string) bool {
	for p := range patterns {
		if re, err := regexp.Compile(p); err == nil && re.MatchString(key) {
			return true
		}
	}
	return false
}

// hint suggests the closest known key at the same level, as a full dotted path.
func hint(prefix, key string, defaults, props map[string]any) string {
	cands := make([]string, 0, len(defaults)+len(props))
	for k := range defaults {
		cands = append(cands, k)
	}
	for k := range props {
		if _, dup := defaults[k]; !dup {
			cands = append(cands, k)
		}
	}
	slices.Sort(cands) // sorted first, so the strict < below keeps the alphabetically first on ties
	n := len([]rune(key))
	limit := min(max(2, n/3), n-1)
	best, bestDist := "", limit+1
	for _, c := range cands {
		if d := levenshtein(key, c); d < bestDist {
			best, bestDist = c, d
		}
	}
	if best == "" {
		return ""
	}
	return prefix + best
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}
