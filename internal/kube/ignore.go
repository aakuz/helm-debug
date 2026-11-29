package kube

import (
	"fmt"
	"strconv"
	"strings"
)

// IgnoreRule skips one JSON pointer of objects of one kind ("*" = any kind).
type IgnoreRule struct {
	Kind    string
	Pointer string
	Reason  string // "--ignore" or "managed by HPA web"
}

// ParseIgnore parses a --ignore value "KIND:POINTER". The split is at the first
// colon because annotation keys in a pointer may contain colons.
func ParseIgnore(s string) (IgnoreRule, error) {
	kind, pointer, ok := strings.Cut(s, ":")
	if !ok || kind == "" || !strings.HasPrefix(pointer, "/") {
		return IgnoreRule{}, fmt.Errorf("invalid --ignore %q: want KIND:/json/pointer", s)
	}
	return IgnoreRule{Kind: kind, Pointer: pointer, Reason: "--ignore"}, nil
}

// Matches reports whether the rule applies to objects of this kind.
func (r IgnoreRule) Matches(kind string) bool {
	return r.Kind == "*" || r.Kind == kind
}

// RemovePointer deletes the value at a JSON pointer from obj in place and reports whether it existed.
func RemovePointer(obj map[string]any, pointer string) bool {
	tokens := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	for i, t := range tokens {
		// ~1 first, so that "~01" decodes to the literal "~1" (RFC 6901).
		tokens[i] = strings.ReplaceAll(strings.ReplaceAll(t, "~1", "/"), "~0", "~")
	}
	_, removed := removeAt(obj, tokens)
	return removed
}

// removeAt returns node with the value at tokens removed. A list that lost an
// element is a new slice, so the caller must store the result back.
func removeAt(node any, tokens []string) (any, bool) {
	switch n := node.(type) {
	case map[string]any:
		child, ok := n[tokens[0]]
		if !ok {
			return node, false
		}
		if len(tokens) == 1 {
			delete(n, tokens[0])
			return n, true
		}
		next, removed := removeAt(child, tokens[1:])
		n[tokens[0]] = next
		return n, removed
	case []any:
		i, err := strconv.Atoi(tokens[0])
		if err != nil || i < 0 || i >= len(n) || tokens[0] != strconv.Itoa(i) {
			return node, false
		}
		if len(tokens) == 1 {
			return append(append([]any{}, n[:i]...), n[i+1:]...), true
		}
		next, removed := removeAt(n[i], tokens[1:])
		n[i] = next
		return n, removed
	}
	return node, false
}
