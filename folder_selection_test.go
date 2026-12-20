package main

import (
	"slices"
	"testing"
)

func TestSelectionRules(t *testing.T) {
	nodes := []FolderNode{
		{Rel: "photos", Checked: false},
		{Rel: "photos/2024", Checked: true},
		{Rel: "docs", Checked: true},
		{Rel: "docs/tmp", Checked: false},
		{Rel: "docs/tmp/keep", Checked: true},
	}
	got := selectionRules(nodes)
	want := []string{"photos", "docs/tmp", "!photos/2024", "!docs/tmp/keep"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestSelectionRulesAllChecked(t *testing.T) {
	if got := selectionRules([]FolderNode{{Rel: "a", Checked: true}}); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}
