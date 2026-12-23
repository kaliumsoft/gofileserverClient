package main

import (
	"math/rand/v2"
	"path"
	"slices"
	"strings"
	"testing"
)

func TestSelectionRules(t *testing.T) {
	cases := map[string]struct {
		rules []string
		nodes []FolderNode
		want  []string
	}{
		"nested": {nil, []FolderNode{
			{Rel: "photos", Checked: false},
			{Rel: "photos/2024", Checked: true},
			{Rel: "docs", Checked: true},
			{Rel: "docs/tmp", Checked: false},
			{Rel: "docs/tmp/keep", Checked: true},
		}, []string{"/photos", "/docs/tmp", "!/photos/2024", "!/docs/tmp/keep"}},
		"all checked":          {nil, []FolderNode{{Rel: "a", Checked: true}}, nil},
		"checked again":        {[]string{"/a", "*.tmp"}, []FolderNode{{Rel: "a", Checked: true}}, []string{"*.tmp"}},
		"special signs":        {nil, []FolderNode{{Rel: "set[12]"}, {Rel: "!in*"}}, []string{"/[!]in[*]", "/set[[]12]"}},
		"nothing to change":    {[]string{"2023"}, []FolderNode{{Rel: "2023"}, {Rel: "b", Checked: true}}, []string{"2023"}},
		"rule for every level": {[]string{"2023"}, []FolderNode{{Rel: "2023", Checked: true}}, []string{"2023", "!/2023"}},
		"root file":            {nil, []FolderNode{{Rel: "a.txt", File: true}}, []string{"/a.txt"}},
	}
	for name, c := range cases {
		if got := selectionRules(c.rules, c.nodes); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

// Whatever rules and names there are: each folder gets its checkbox state, and folders outside the changed ones keep theirs.
func TestSelectionRulesChangeOnlyTheirFolders(t *testing.T) {
	isolateConfig(t)
	random := rand.New(rand.NewPCG(1, 2))
	names := []string{"a", "b", "[x]", "x", "set[12]", "set1", "!n", "*", "q?", "c:d", "end "}
	manual := []string{"a", "!b", "*", "!*", "x/a", "!a/b", "/b", "set[12]", "/set[12]", "a/*", "!/*/a"}
	pick := func(from []string) string { return from[random.IntN(len(from))] }
	var all []string
	for _, one := range names {
		all = append(all, one)
		for _, two := range names {
			all = append(all, one+"/"+two, one+"/"+two+"/a")
		}
	}
	for round := range 2000 {
		var rules []string
		for range random.IntN(4) {
			rules = append(rules, pick(manual))
		}
		var nodes []FolderNode
		for range 1 + random.IntN(5) {
			rel := pick(all)
			if !slices.ContainsFunc(nodes, func(n FolderNode) bool { return n.Rel == rel }) {
				nodes = append(nodes, FolderNode{Rel: rel, Checked: random.IntN(2) == 0})
			}
		}
		got := selectionRules(rules, nodes)
		for _, n := range nodes {
			if excluded, _ := excludedPath(n.Rel, got); excluded == n.Checked {
				t.Fatalf("rules %q, nodes %+v: %q is wrong with %q", rules, nodes, n.Rel, got)
			}
		}
		for _, rel := range all {
			before, _ := excludedPath(rel, rules)
			after, _ := excludedPath(rel, got)
			if before != after && !slices.ContainsFunc(nodes, func(n FolderNode) bool { return rel == n.Rel || strings.HasPrefix(rel, n.Rel+"/") }) {
				t.Fatalf("rules %q, nodes %+v: %q changed with %q", rules, nodes, rel, got)
			}
		}
		if round%100 == 0 { // rules must survive being saved
			if err := (Service{}).SaveExclusions("", strings.Join(got, "\n")); err != nil {
				t.Fatal(err)
			}
			if saved, err := (Service{}).GlobalExclusions(); err != nil || saved != strings.Join(got, "\n") {
				t.Fatalf("saved %q as %q, %v", got, saved, err)
			}
		}
	}
}

func TestLiteralRuleMatchesOnlyItsName(t *testing.T) {
	isolateConfig(t)
	names := []string{"plain", "set[12]", "set1", "[^a]", "a", "!in", "*", "q?", "qq", "10:30", "end ", "end", "tab\t", "line\nbreak", `back\slash`, "back/slash", "-", "]"}
	for _, name := range names {
		if err := (Service{}).SaveExclusions("", "/"+literalRule(name)); err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		saved, err := (Service{}).GlobalExclusions()
		if err != nil {
			t.Fatal(err)
		}
		for _, other := range names {
			if got, _ := excludedPath(other, []string{saved}); got != (other == name) {
				t.Errorf("rule %q for %q: excluded %q = %v", saved, name, other, got)
			}
		}
	}
}

// reaches must agree with matching the pattern against every path below the folder.
func TestReaches(t *testing.T) {
	folders := []string{"a", "b", "a/b", "b/a", "a/b/c", "ab"}
	for _, pattern := range []string{"a", "a/b", "a/b/c", "*/b", "a/*", "a*/b/c", "*/*/*", "[ab]/x", "b/a/?", "x"} {
		for _, folder := range folders {
			want := false
			for _, below := range []string{"a", "b", "c", "x", "b/c", "a/x", "b/a", "x/x"} {
				match, _ := path.Match(pattern, folder+"/"+below)
				want = want || match
			}
			if got := reaches(pattern, folder); got != want {
				t.Errorf("reaches(%q, %q) = %v, want %v", pattern, folder, got, want)
			}
		}
	}
}
