package main

import (
	"context"
	"errors"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

// FolderNode is one remote subfolder shown in the folder selection tree.
// Rel is relative to the mapping's remote folder, with "/" separators.
type FolderNode struct {
	Rel     string `json:"rel"`
	Name    string `json:"name"`
	Checked bool   `json:"checked"`
	File    bool   `json:"file"` // root-level file: always synced, shown for information only
}

// RemoteSubfolders lists the direct subfolders of rel inside a mapping, with their
// current selection taken from the mapping's exclusion rules. rel "" is the mapping root.
func (Service) RemoteSubfolders(mappingID, rel string) ([]FolderNode, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ms, err := readMappings(ctx, mappingID)
	if err != nil {
		return nil, err
	}
	if len(ms) == 0 {
		return nil, errors.New("sync folder not found")
	}
	m := ms[0]
	if rel != "" {
		rel = path.Clean(strings.ReplaceAll(rel, "\\", "/"))
		if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
			return nil, errors.New("invalid folder")
		}
	}
	as, err := accounts(ctx)
	if err != nil {
		return nil, err
	}
	var a *Account
	for i := range as {
		if as[i].ID == m.AccountID {
			a = &as[i]
		}
	}
	if a == nil {
		return nil, errors.New("sync folder has no account")
	}
	pwd, err := loadCredential(a.ID)
	if err != nil {
		return nil, err
	}
	defer clear(pwd)
	root := ensureSlash(m.Remote)
	target := root
	if rel != "" { // childURL rejects an empty path; the mapping root is the base
		if target, err = childURL(root, rel); err != nil {
			return nil, err
		}
	}
	target = ensureSlash(target)
	rows, err := propfind(ctx, davClient, *a, pwd, target, "1")
	if err != nil {
		return nil, err
	}
	base, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	nodes := []FolderNode{}
	for _, row := range rows {
		prop, ok := row.prop()
		if !ok {
			return nil, errors.New("incomplete folder listing from server")
		}
		isDir := prop.Resource.Collection != nil
		child, err := base.Parse(row.Href)
		if err != nil {
			return nil, err
		}
		if sameURL(target, child.String()) {
			continue
		}
		name, err := relativeURL(target, child.String())
		if err != nil {
			return nil, err
		}
		name = strings.TrimSuffix(name, "/")
		if name == "" || strings.Contains(name, "/") {
			continue
		}
		if !isDir {
			// Only root files are listed. Files in subfolders follow their folder's selection.
			if rel == "" {
				excluded, _ := excludedPath(name, m.Exclusions)
				nodes = append(nodes, FolderNode{Rel: name, Name: name, Checked: !excluded, File: true})
			}
			continue
		}
		childRel := name
		if rel != "" {
			childRel = rel + "/" + name
		}
		excluded, _ := excludedPath(childRel, m.Exclusions)
		nodes = append(nodes, FolderNode{Rel: childRel, Name: name, Checked: !excluded})
	}
	// Root files after the folders, sorted by name.
	slices.SortFunc(nodes, func(x, y FolderNode) int {
		if x.File != y.File {
			if x.File {
				return 1
			}
			return -1
		}
		return strings.Compare(x.Rel, y.Rel)
	})
	return nodes, nil
}

// SaveFolderSelection replaces the exclusion rules for the folders in nodes. Rules for
// other paths, including manual ones, are kept. Unchecked folders are excluded; checked
// folders under an unchecked folder are re-included with "!".
// It returns the unselected folders that exist locally, so the UI can offer to trash them.
func (Service) SaveFolderSelection(mappingID string, nodes []FolderNode) ([]string, error) {
	ms, err := readMappings(context.Background(), mappingID)
	if err != nil {
		return nil, err
	}
	if len(ms) == 0 {
		return nil, errors.New("sync folder not found")
	}
	// A root file rule is anchored ("/name"); a folder rule is not. Same-named file and folder rules stay apart.
	known := map[string]bool{}
	for _, n := range nodes {
		known[ruleKey(n.Rel, n.File)] = true
	}
	var rules []string
	for _, r := range ms[0].Exclusions {
		body := strings.TrimSuffix(strings.TrimPrefix(r, "!"), "/")
		anchored := strings.HasPrefix(body, "/")
		if !known[ruleKey(strings.TrimPrefix(body, "/"), anchored)] {
			rules = append(rules, r)
		}
	}
	rules = append(rules, selectionRules(nodes)...)
	if err := (Service{}).SaveExclusions(mappingID, strings.Join(rules, "\n")); err != nil {
		return nil, err
	}
	return unselectedLocal(ms[0].Local, nodes), nil
}

func ruleKey(rel string, file bool) string {
	if file {
		return "/" + rel
	}
	return rel
}

// selectionRules turns checkbox state into exclusion rules, ancestors first.
func selectionRules(nodes []FolderNode) []string {
	sorted := slices.Clone(nodes)
	slices.SortFunc(sorted, func(x, y FolderNode) int {
		dx, dy := strings.Count(x.Rel, "/"), strings.Count(y.Rel, "/")
		if dx != dy {
			return dx - dy
		}
		return strings.Compare(x.Rel, y.Rel)
	})
	unchecked := map[string]bool{}
	for _, n := range sorted {
		if !n.Checked {
			unchecked[n.Rel] = true
		}
	}
	var rules []string
	for _, n := range sorted {
		coveredByAncestor := false
		for p := path.Dir(n.Rel); p != "." && p != "/"; p = path.Dir(p) {
			if unchecked[p] {
				coveredByAncestor = true
				break
			}
		}
		switch {
		case !n.Checked && !coveredByAncestor && n.File:
			rules = append(rules, "/"+n.Rel) // root files: anchored, so same-named files in subfolders keep syncing
		case !n.Checked && !coveredByAncestor:
			rules = append(rules, n.Rel)
		case n.Checked && coveredByAncestor:
			rules = append(rules, "!"+n.Rel)
		}
	}
	return rules
}
