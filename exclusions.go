package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

//go:embed nextcloud-exclusions.txt
var nextcloudExclusions string

func (Service) GlobalExclusions() (string, error) {
	ctx := context.Background()
	db, err := openDB(ctx)
	if err != nil {
		return "", err
	}
	defer db.Close()
	rows, err := queryRows(ctx, db, "SELECT value FROM registry_state WHERE key='global_exclusions'")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return strings.TrimSpace(nextcloudExclusions), nil
	}
	return rows[0][0].(string), nil
}

func (Service) SaveExclusions(id, text string) error {
	rules := []string{}
	for i, line := range strings.Split(text, "\n") {
		rule := strings.TrimSpace(line)
		if rule == "" {
			continue
		}
		if rule != `Icon\r*` && rule != `!Icon\r*` {
			rule = strings.TrimSuffix(strings.ReplaceAll(rule, `\`, "/"), "/")
		}
		pattern := strings.TrimPrefix(rule, "!")
		// A leading "/" anchors the rule to the sync folder root; validate the rest.
		body := strings.TrimPrefix(pattern, "/")
		_, err := path.Match(pattern, "")
		if err != nil || body == "" || body == "." || body == ".." || strings.HasPrefix(body, "../") || path.IsAbs(body) || path.Clean(body) != body || strings.ContainsRune(pattern, 0) {
			return fmt.Errorf("invalid exclusion on line %d: %s", i+1, rule)
		}
		rules = append(rules, rule)
	}
	ctx := context.Background()
	registry, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer registry.Close()
	if id == "" {
		_, err = registry.ExecContext(ctx, "INSERT OR REPLACE INTO registry_state(key,value) VALUES('global_exclusions',?)", strings.Join(rules, "\n"))
		return err
	}
	found, err := queryRows(ctx, registry, "SELECT 1 FROM mappings WHERE id=?", id)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return errors.New("sync folder not found")
	}
	db, err := openMappingDB(ctx, id)
	if err != nil {
		return err
	}
	defer db.Close()
	statements := []statement{{SQL: "DELETE FROM exclusions WHERE mapping_id=?", Args: []any{id}}}
	for _, rule := range rules {
		statements = append(statements, statement{SQL: "INSERT OR REPLACE INTO exclusions(mapping_id,path) VALUES(?,?)", Args: []any{id, ":" + rule}})
	}
	err = transaction(ctx, db, statements)
	return err
}

// Last match wins. A directory match applies to every descendant.
func excludedPath(rel string, rules []string) (excluded, descend bool) {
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
		for current := rel; current != ""; {
			cut := strings.LastIndexByte(current, '/')
			candidate := current
			if !rooted {
				candidate = current[cut+1:]
			}
			if match, _ := path.Match(pattern, candidate); match {
				return !include, descend
			}
			if cut < 0 {
				break
			}
			current = current[:cut]
		}
		if include && (!rooted || reaches(pattern, rel)) {
			descend = true
		}
	}
	return false, false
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
func storedRule(value string) string {
	if rule, ok := strings.CutPrefix(value, ":"); ok {
		return rule
	}
	return literalRule(value)
}

// literalRule escapes a path so that a rule matches only this name. SaveExclusions splits and trims lines and
// turns "\" into "/", so a line break, a space at the end and a backslash need a pattern too.
func literalRule(rel string) string {
	rule := strings.NewReplacer("!", "[!]", "*", "[*]", "?", "[?]", "[", "[[]", "\n", "?", `\`, "?").Replace(rel)
	if last, size := utf8.DecodeLastRuneInString(rule); unicode.IsSpace(last) {
		rule = rule[:len(rule)-size] + "[" + string(last) + "]"
	}
	return rule
}
