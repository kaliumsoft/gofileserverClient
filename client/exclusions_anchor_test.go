package client

import (
	"testing"

	"gofileserverclient/exclusions"
)

func TestSaveAnchoredRootFileRule(t *testing.T) {
	isolateConfig(t)
	if err := (Service{}).SaveExclusions("", "/notes.txt"); err != nil {
		t.Fatalf("anchored root file rule rejected: %v", err)
	}
	if err := (Service{}).SaveExclusions("", "/"); err == nil {
		t.Fatal("bare anchor accepted")
	}
	if err := (Service{}).SaveExclusions("", "/../etc"); err == nil {
		t.Fatal("parent path accepted")
	}
}

func TestAnchoredRootFileRule(t *testing.T) {
	rules := []string{"/notes.txt"}
	cases := map[string]bool{
		"notes.txt":     true,  // root file is excluded
		"a/notes.txt":   false, // same name in a subfolder keeps syncing
		"notes.txt.bak": false,
	}
	for rel, want := range cases {
		if got, _ := exclusions.Match(rel, rules); got != want {
			t.Errorf("excludedPath(%q) = %v, want %v", rel, got, want)
		}
	}
	if got, _ := exclusions.Match("notes.txt", []string{"notes.txt"}); !got {
		t.Error("unanchored basename rule should still match anywhere")
	}
}
