package exclusions

import (
	_ "embed"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

//go:embed nextcloud-exclusions.txt
var Nextcloud string

// Last match wins. A directory match applies to every descendant.
func Match(rel string, rules []string) (excluded, descend bool) {
	for i := len(rules) - 1; i >= 0; i-- {
		rule := rules[i]
		pattern, include := strings.CutPrefix(rule, "!")
		if pattern == "" {
			continue
		}
		if pattern == `Icon\r*` {
			pattern = "Icon\r*"
		}
		// A leading "/" anchors the rule to the sync folder root, so it never matches a same-named file deeper down.
		anchored := strings.HasPrefix(pattern, "/")
		pattern = strings.TrimPrefix(pattern, "/")
		rooted := anchored || strings.Contains(pattern, "/")
		if matchesSelfOrParent(pattern, rel, rooted) {
			return !include, descend
		}
		if include && (!rooted || reaches(pattern, rel)) {
			descend = true
		}
	}
	return false, false
}

// matchesSelfOrParent tries rel and then each folder above it. An unrooted pattern sees only the last name.
func matchesSelfOrParent(pattern, rel string, rooted bool) bool {
	for current := rel; current != ""; {
		cut := strings.LastIndexByte(current, '/')
		candidate := current
		if !rooted {
			candidate = current[cut+1:]
		}
		if match, _ := path.Match(pattern, candidate); match {
			return true
		}
		if cut < 0 {
			break
		}
		current = current[:cut]
	}
	return false
}

// reaches reports whether a rooted pattern can match something below the folder rel.
func reaches(pattern, rel string) bool {
	end := -1
	for range strings.Count(rel, "/") + 1 {
		next := strings.IndexByte(pattern[end+1:], '/')
		if next < 0 {
			return false // no deeper than rel itself
		}
		end += next + 1
	}
	match, _ := path.Match(pattern[:end], rel)
	return match
}

// Legacy paths never allowed colons. Keep their glob characters literal.
func Stored(value string) string {
	if rule, ok := strings.CutPrefix(value, ":"); ok {
		return rule
	}
	return Literal(value)
}

// Literal escapes a path so that a rule matches only this name. SaveExclusions splits and trims lines and
// turns "\" into "/", so a line break, a space at the end and a backslash need a pattern too.
func Literal(rel string) string {
	rule := strings.NewReplacer("!", "[!]", "*", "[*]", "?", "[?]", "[", "[[]", "\n", "?", `\`, "?").Replace(rel)
	if last, size := utf8.DecodeLastRuneInString(rule); unicode.IsSpace(last) {
		rule = rule[:len(rule)-size] + "[" + string(last) + "]"
	}
	return rule
}
