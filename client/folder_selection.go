package client

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"time"

	"gofileserverclient/exclusions"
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
	if err := m.historyErr(); err != nil {
		return nil, err
	}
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
	entries, _, err := listFolder(ctx, davClient, *a, pwd, root, target)
	if err != nil {
		return nil, err
	}
	nodes := []FolderNode{}
	for _, r := range entries {
		parent, name := path.Split(r.Rel)
		// Only root files are listed. Files in subfolders follow their folder's selection.
		if strings.TrimSuffix(parent, "/") != rel || (!r.Dir && rel != "") {
			continue
		}
		excluded, _ := exclusions.Match(r.Rel, m.Exclusions)
		nodes = append(nodes, FolderNode{Rel: r.Rel, Name: name, Checked: !excluded, File: !r.Dir})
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

// SaveFolderSelection changes the exclusion rules so that they match the checkboxes in nodes. Rules for
// other paths, including manual ones, are kept.
// It returns the unselected folders that exist locally, so the UI can offer to trash them.
func (Service) SaveFolderSelection(mappingID string, nodes []FolderNode) ([]string, error) {
	ms, err := readMappings(context.Background(), mappingID)
	if err != nil {
		return nil, err
	}
	if len(ms) == 0 {
		return nil, errors.New("sync folder not found")
	}
	if err := ms[0].historyErr(); err != nil {
		return nil, err
	}
	rules := selectionRules(ms[0].Exclusions, nodes)
	if err := (Service{}).SaveExclusions(mappingID, strings.Join(rules, "\n")); err != nil {
		return nil, err
	}
	return unselectedLocal(ms[0].Local, nodes), nil
}

// selectionRules returns rules changed so that they give every node its checkbox state, ancestors first.
// A node that already has the right state changes nothing, so rules of folders that were not opened stay.
// Its own rules are anchored and literal: they match this one path, not the same name deeper down.
func selectionRules(rules []string, nodes []FolderNode) []string {
	rules = slices.Clone(rules)
	sorted := slices.Clone(nodes)
	slices.SortFunc(sorted, func(x, y FolderNode) int {
		dx, dy := strings.Count(x.Rel, "/"), strings.Count(y.Rel, "/")
		if dx != dy {
			return dx - dy
		}
		return strings.Compare(x.Rel, y.Rel)
	})
	for _, n := range sorted {
		right := func() bool {
			excluded, _ := exclusions.Match(n.Rel, rules)
			return excluded != n.Checked
		}
		if right() {
			continue
		}
		own := "/" + exclusions.Literal(n.Rel)
		rules = slices.DeleteFunc(rules, func(rule string) bool { return strings.TrimPrefix(rule, "!") == own })
		if right() {
			continue
		}
		if n.Checked {
			own = "!" + own
		}
		rules = append(rules, own)
	}
	return rules
}
