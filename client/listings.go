package client

import (
	"context"
	"database/sql"
	"encoding/json"
	"path"
	"slices"
	"strings"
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

// saveListings replaces the stored folder lists with found, and writes only what differs.
func saveListings(ctx context.Context, db *sql.DB, id string, stored, found map[string]storedListing) error {
	var changes []storage.Statement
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
