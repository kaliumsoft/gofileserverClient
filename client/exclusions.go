package client

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"gofileserverclient/exclusions"
	"gofileserverclient/storage"
)

func (Service) GlobalExclusions() (string, error) {
	value, ok, err := getSetting(context.Background(), "global_exclusions")
	if err != nil {
		return "", err
	}
	if !ok {
		return strings.TrimSpace(exclusions.Nextcloud), nil
	}
	return value, nil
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
	if id == "" {
		return setSetting(ctx, "global_exclusions", strings.Join(rules, "\n"))
	}
	ms, err := readMappings(ctx, id)
	if err != nil {
		return err
	}
	if len(ms) == 0 {
		return errors.New("sync folder not found")
	}
	if err := ms[0].historyErr(); err != nil {
		return err
	}
	db, err := openMappingDB(ctx, id)
	if err != nil {
		return err
	}
	defer db.Close()
	statements := []storage.Statement{{SQL: "DELETE FROM exclusions WHERE mapping_id=?", Args: []any{id}}}
	for _, rule := range rules {
		statements = append(statements, storage.Statement{SQL: "INSERT OR REPLACE INTO exclusions(mapping_id,path) VALUES(?,?)", Args: []any{id, ":" + rule}})
	}
	if err = storage.Transaction(ctx, db, statements); err != nil {
		return fmt.Errorf("save exclusions: %w", err)
	}
	return nil
}
