package client

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gofileserverclient/storage"
)

// storedListing is the content of one server folder as an earlier run listed it, with the ETag its parent's list showed then.
type storedListing struct{ etag, entries string }

// listedEntry is one entry of a storedListing. The URL follows from the name.
type listedEntry struct {
	Name     string `json:"n"`
	ETag     string `json:"e,omitempty"`
	Dir      bool   `json:"d,omitempty"`
	Size     int64  `json:"s"`
	Checksum string `json:"c,omitempty"`
}

const (
	// An interrupted full listing is continued only this long after its start.
	listingResumeWindow = 24 * time.Hour
	// A listing saves its new lists after this many folders or this much time.
	listingSaveFolders = 500
	listingSaveEvery   = 10 * time.Second
)

// startListing reports whether a full listing continues an interrupted one. If not, it drops the stored lists and notes the
// start under listing_started, which stays until a full listing completes.
// Invariant: while listing_started is set, every stored list was read from the server after that time, because the table was
// emptied when it was set. So a list can be reused under an unchanged ETag, also after quick runs in between.
func startListing(ctx context.Context, db *sql.DB, id string) (bool, error) {
	var value string
	err := db.QueryRowContext(ctx, "SELECT value FROM state WHERE key='listing_started'").Scan(&value)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if started, err := strconv.ParseInt(value, 10, 64); err == nil {
		if age := time.Since(time.Unix(started, 0)); age >= 0 && age < listingResumeWindow {
			return true, nil
		}
	}
	return false, storage.Transaction(ctx, db, []storage.Statement{
		{SQL: "DELETE FROM listings WHERE mapping_id=?", Args: []any{id}},
		{SQL: "INSERT OR REPLACE INTO state(key,value) VALUES('listing_started',?)", Args: []any{time.Now().Unix()}},
	})
}

// encodeEntries packs the list of the folder rel. ok is false for a list that would not come back unchanged.
func encodeEntries(rel string, entries []remoteFile) (string, bool) {
	list := make([]listedEntry, len(entries))
	for i, r := range entries {
		// JSON would change a name that is not UTF-8.
		if path.Dir(r.Rel) != rel || !utf8.ValidString(r.Rel) {
			return "", false
		}
		list[i] = listedEntry{path.Base(r.Rel), r.ETag, r.Dir, r.Size, r.Checksum}
	}
	// The same folder has to give the same text in any order, or each run would store it again.
	slices.SortFunc(list, func(a, b listedEntry) int { return strings.Compare(a.Name, b.Name) })
	data, err := json.Marshal(list)
	return string(data), err == nil
}

// storedEntries rebuilds what listFolder returned for the folder rel. ok is false when the text cannot be used.
func storedEntries(root, rel, text string) ([]remoteFile, bool) {
	var list []listedEntry
	if json.Unmarshal([]byte(text), &list) != nil {
		return nil, false
	}
	out := make([]remoteFile, len(list))
	for i, l := range list {
		name := rel + "/" + l.Name
		target, err := childURL(root, name)
		if err != nil {
			return nil, false
		}
		if l.Dir {
			target += "/"
		}
		out[i] = remoteFile{target, name, l.ETag, l.Dir, l.Size, l.Checksum}
	}
	return out, true
}

func loadListings(ctx context.Context, db *sql.DB, id string) (map[string]storedListing, error) {
	rows, err := storage.QueryRows(ctx, db, "SELECT path,etag,entries FROM listings WHERE mapping_id=?", id)
	out := make(map[string]storedListing, len(rows))
	for _, r := range rows {
		out[r[0].(string)] = storedListing{r[1].(string), r[2].(string)}
	}
	return out, err
}

// saveListings replaces the stored folder lists with found, and writes only what differs. also runs in the same transaction.
// With stored nil, it adds found and removes nothing.
func saveListings(ctx context.Context, db *sql.DB, id string, stored, found map[string]storedListing, also ...storage.Statement) error {
	changes := also
	for rel, l := range found {
		if stored[rel] != l {
			changes = append(changes, storage.Statement{SQL: "INSERT OR REPLACE INTO listings(mapping_id,path,etag,entries) VALUES(?,?,?,?)", Args: []any{id, rel, l.etag, l.entries}})
		}
	}
	for rel := range stored {
		if _, ok := found[rel]; !ok {
			changes = append(changes, storage.Statement{SQL: "DELETE FROM listings WHERE mapping_id=? AND path=?", Args: []any{id, rel}})
		}
	}
	if len(changes) == 0 {
		return nil
	}
	return storage.Transaction(ctx, db, changes)
}
