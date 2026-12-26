package client

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"kaliumdrive/exclusions"
	"kaliumdrive/storage"
)

type Account struct {
	ID       string `json:"id"`
	Server   string `json:"server"`
	Username string `json:"username"`
	Alias    string `json:"alias"`
}
type Mapping struct {
	ID          string   `json:"id"`
	AccountID   string   `json:"accountId"`
	Remote      string   `json:"remote"`
	RemoteLabel string   `json:"remoteLabel"`
	Local       string   `json:"local"`
	Paused      bool     `json:"paused"`
	Exclusions  []string `json:"exclusions"`
	Error       string   `json:"error"` // why the folder cannot be used, "" when it can
}

// historyErr is not nil when the folder's database cannot be read. Its exclusions are then unknown,
// so nothing may sync it or save rules from the empty list.
func (m Mapping) historyErr() error {
	if m.Error == "" {
		return nil
	}
	return errors.New(m.Error)
}

type Conflict struct {
	MappingID string `json:"mappingId"`
	Path      string `json:"path"`
	Reason    string `json:"reason"`
}
type SyncResult struct {
	MappingID string `json:"mappingId"`
	Message   string `json:"message"`
}
type SyncUpdate struct {
	MappingID string `json:"mappingId"`
	State     string `json:"state"`
	Message   string `json:"message"`
}

var SyncUpdates = mygo.NewEvent[SyncUpdate]("sync:update")
var mappingDBInit sync.Mutex

// privateDataDir returns the folder sub of the user data folder, created for the owner only.
func privateDataDir(sub string) (string, error) {
	root, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, sub)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return dir, nil
}

func openDB(ctx context.Context) (*sql.DB, error) {
	dir, err := privateDataDir("")
	if err != nil {
		return nil, err
	}
	db, err := storage.Open(ctx, filepath.Join(dir, "settings.db"))
	if err != nil {
		return nil, err
	}
	_, err = db.ExecContext(ctx, `PRAGMA journal_mode=WAL`)
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS accounts(id TEXT PRIMARY KEY, server TEXT NOT NULL, username TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS mappings(id TEXT PRIMARY KEY, account_id TEXT NOT NULL, remote TEXT NOT NULL, local TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS baseline(mapping_id TEXT NOT NULL, path TEXT NOT NULL, etag TEXT NOT NULL, hash TEXT NOT NULL, PRIMARY KEY(mapping_id,path))`,
		`CREATE TABLE IF NOT EXISTS conflicts(mapping_id TEXT NOT NULL,path TEXT NOT NULL,reason TEXT NOT NULL,PRIMARY KEY(mapping_id,path))`,
		`CREATE TABLE IF NOT EXISTS exclusions(mapping_id TEXT NOT NULL,path TEXT NOT NULL,PRIMARY KEY(mapping_id,path))`,
		`CREATE TABLE IF NOT EXISTS registry_state(key TEXT PRIMARY KEY,value TEXT NOT NULL)`,
	} {
		if err == nil {
			_, err = db.ExecContext(ctx, q)
		}
	}
	if err == nil {
		err = ensureColumn(ctx, db, "mappings", "paused", "INTEGER NOT NULL DEFAULT 0")
	}
	if err == nil {
		err = ensureColumn(ctx, db, "accounts", "alias", "TEXT NOT NULL DEFAULT ''")
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func openMappingDB(ctx context.Context, id string) (*sql.DB, error) {
	if b, err := hex.DecodeString(id); err != nil || len(b) != 16 {
		return nil, errors.New("invalid mapping ID")
	}
	mappingDBInit.Lock()
	defer mappingDBInit.Unlock()
	dir, err := privateDataDir("mappings")
	if err != nil {
		return nil, err
	}
	db, err := storage.Open(ctx, filepath.Join(dir, id+".sqlite3"))
	if err != nil {
		return nil, err
	}
	for _, q := range []string{
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE IF NOT EXISTS baseline(mapping_id TEXT NOT NULL, path TEXT NOT NULL, etag TEXT NOT NULL, hash TEXT NOT NULL, PRIMARY KEY(mapping_id,path))`,
		`CREATE TABLE IF NOT EXISTS conflicts(mapping_id TEXT NOT NULL,path TEXT NOT NULL,reason TEXT NOT NULL,PRIMARY KEY(mapping_id,path))`,
		`CREATE TABLE IF NOT EXISTS exclusions(mapping_id TEXT NOT NULL,path TEXT NOT NULL,PRIMARY KEY(mapping_id,path))`,
		`CREATE TABLE IF NOT EXISTS state(key TEXT PRIMARY KEY,value TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS conflict_versions(mapping_id TEXT NOT NULL,path TEXT NOT NULL,etag TEXT NOT NULL,hash TEXT NOT NULL,PRIMARY KEY(mapping_id,path))`,
		`CREATE TABLE IF NOT EXISTS filestat(mapping_id TEXT NOT NULL,path TEXT NOT NULL,size INTEGER NOT NULL,mtime INTEGER NOT NULL,hash TEXT NOT NULL,PRIMARY KEY(mapping_id,path))`,
		`CREATE TABLE IF NOT EXISTS folders(mapping_id TEXT NOT NULL,path TEXT NOT NULL,PRIMARY KEY(mapping_id,path))`,
		`CREATE TABLE IF NOT EXISTS listings(mapping_id TEXT NOT NULL,path TEXT NOT NULL,etag TEXT NOT NULL,entries TEXT NOT NULL,PRIMARY KEY(mapping_id,path))`,
	} {
		if _, err = db.ExecContext(ctx, q); err != nil {
			db.Close()
			return nil, err
		}
	}
	state, err := storage.QueryRows(ctx, db, "SELECT 1 FROM state WHERE key='legacy_migrated'")
	if err != nil {
		db.Close()
		return nil, err
	}
	if len(state) == 0 {
		if err = migrateMappingData(ctx, db, id); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

func migrateMappingData(ctx context.Context, target *sql.DB, id string) error {
	source, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer source.Close()
	statements := make([]storage.Statement, 0)
	for _, table := range []struct{ query, insert string }{
		{"SELECT mapping_id,path,etag,hash FROM baseline WHERE mapping_id=?", "INSERT OR REPLACE INTO baseline(mapping_id,path,etag,hash) VALUES(?,?,?,?)"},
		{"SELECT mapping_id,path,reason FROM conflicts WHERE mapping_id=?", "INSERT OR REPLACE INTO conflicts(mapping_id,path,reason) VALUES(?,?,?)"},
		{"SELECT mapping_id,path FROM exclusions WHERE mapping_id=? ORDER BY rowid", "INSERT OR REPLACE INTO exclusions(mapping_id,path) VALUES(?,?)"},
	} {
		rows, err := storage.QueryRows(ctx, source, table.query, id)
		if err != nil {
			return err
		}
		for _, row := range rows {
			statements = append(statements, storage.Statement{SQL: table.insert, Args: row})
		}
	}
	if len(statements) > 0 {
		if err = storage.Transaction(ctx, target, statements); err != nil {
			return err
		}
	}
	if err = storage.Transaction(ctx, source, []storage.Statement{
		{SQL: "DELETE FROM baseline WHERE mapping_id=?", Args: []any{id}},
		{SQL: "DELETE FROM conflicts WHERE mapping_id=?", Args: []any{id}},
		{SQL: "DELETE FROM exclusions WHERE mapping_id=?", Args: []any{id}},
	}); err != nil {
		return err
	}
	_, err = target.ExecContext(ctx, "INSERT OR REPLACE INTO state(key,value) VALUES('legacy_migrated','1')")
	return err
}

// getSetting reads one app setting; ok is false when it was never saved.
func getSetting(ctx context.Context, key string) (value string, ok bool, err error) {
	db, err := openDB(ctx)
	if err != nil {
		return "", false, err
	}
	defer db.Close()
	err = db.QueryRowContext(ctx, "SELECT value FROM registry_state WHERE key=?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return value, err == nil, err
}

func setSetting(ctx context.Context, key, value string) error {
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, "INSERT OR REPLACE INTO registry_state(key,value) VALUES(?,?)", key, value)
	return err
}

func ensureColumn(ctx context.Context, db *sql.DB, table, column, definition string) error {
	rows, err := storage.QueryRows(ctx, db, "PRAGMA table_info("+table+")")
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row[1].(string) == column {
			return nil
		}
	}
	_, err = db.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+column+" "+definition)
	return err
}
func newID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func accounts(ctx context.Context) ([]Account, error) {
	db, e := openDB(ctx)
	if e != nil {
		return nil, e
	}
	defer db.Close()
	r, e := storage.QueryRows(ctx, db, "SELECT id,server,username,alias FROM accounts ORDER BY username")
	if e != nil {
		return nil, e
	}
	out := make([]Account, 0, len(r))
	for _, v := range r {
		out = append(out, Account{v[0].(string), v[1].(string), v[2].(string), v[3].(string)})
	}
	return out, nil
}
func mappings(ctx context.Context) ([]Mapping, error) { return readMappings(ctx, "") }
func readMappings(ctx context.Context, id string) ([]Mapping, error) {
	db, e := openDB(ctx)
	if e != nil {
		return nil, e
	}
	defer db.Close()
	r, e := storage.QueryRows(ctx, db, `SELECT m.id,m.account_id,m.remote,m.local,m.paused,a.alias,a.server,a.username
 FROM mappings m LEFT JOIN accounts a ON a.id=m.account_id
 WHERE ?='' OR m.id=? ORDER BY m.rowid`, id, id)
	if e != nil {
		return nil, e
	}
	out := make([]Mapping, 0, len(r))
	for _, v := range r {
		m := Mapping{ID: v[0].(string), AccountID: v[1].(string), Remote: v[2].(string), Local: v[3].(string), Paused: v[4].(int64) != 0}
		m.RemoteLabel = m.Remote
		if alias, _ := v[5].(string); alias != "" {
			root, err := remoteFolderURL(Account{Server: v[6].(string), Username: v[7].(string)}, "")
			if err != nil {
				return nil, err
			}
			if m.Remote == root {
				m.RemoteLabel = alias + ":/"
			} else if suffix, ok := strings.CutPrefix(m.Remote, root+"/"); ok {
				relative, err := url.PathUnescape(suffix)
				if err != nil {
					return nil, err
				}
				m.RemoteLabel = alias + ":" + relative
			}
		}
		m.Exclusions, e = readExclusions(ctx, m.ID)
		if e != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// One damaged database must not block the other folders.
			m.Exclusions = []string{}
			m.Error = "sync history cannot be read: " + e.Error() + ". If this stays, remove the sync folder in Settings and add it again."
		}
		out = append(out, m)
	}
	return out, nil
}

func readExclusions(ctx context.Context, id string) ([]string, error) {
	db, e := openMappingDB(ctx, id)
	if e != nil {
		return nil, e
	}
	defer db.Close()
	rows, e := storage.QueryRows(ctx, db, "SELECT path FROM exclusions WHERE mapping_id=? ORDER BY rowid", id)
	if e != nil {
		return nil, e
	}
	out := make([]string, 0, len(rows))
	for _, x := range rows {
		out = append(out, exclusions.Stored(x[0].(string)))
	}
	return out, nil
}

func setPaused(ctx context.Context, id string, paused bool) error {
	db, e := openDB(ctx)
	if e != nil {
		return e
	}
	defer db.Close()
	res, e := db.ExecContext(ctx, "UPDATE mappings SET paused=? WHERE id=?", paused, id)
	if e != nil {
		return e
	}
	changed, e := res.RowsAffected()
	if e == nil && changed == 0 {
		return errors.New("sync folder not found")
	}
	if e == nil && paused {
		stopWatch(id) // it may still read the folder; resume starts a new one
	}
	return e
}

type baselineEntry struct{ Path, ETag, Hash string }

func baselineEntries(ctx context.Context, db *sql.DB, id string) ([]baselineEntry, error) {
	r, e := storage.QueryRows(ctx, db, "SELECT path,etag,hash FROM baseline WHERE mapping_id=?", id)
	if e != nil {
		return nil, e
	}
	out := make([]baselineEntry, 0, len(r))
	for _, v := range r {
		out = append(out, baselineEntry{v[0].(string), v[1].(string), v[2].(string)})
	}
	return out, nil
}
func deleteBaseline(ctx context.Context, db *sql.DB, id, rel string) error {
	_, e := db.ExecContext(ctx, "DELETE FROM baseline WHERE mapping_id=? AND path=?", id, rel)
	return e
}
func conflicts(ctx context.Context) ([]Conflict, error) {
	ms, e := mappings(ctx)
	if e != nil {
		return nil, e
	}
	out := make([]Conflict, 0)
	for _, m := range ms {
		if m.Error != "" {
			continue // the other folders are still listed
		}
		var r, acks [][]any
		db, err := openMappingDB(ctx, m.ID)
		if err == nil {
			r, err = storage.QueryRows(ctx, db, "SELECT mapping_id,path,reason FROM conflicts ORDER BY path")
			if err == nil {
				acks, err = storage.QueryRows(ctx, db, "SELECT substr(key,?),value FROM state WHERE substr(key,1,?)=?", len(ackPrefix)+1, len(ackPrefix), ackPrefix)
			}
			db.Close()
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			out = append(out, Conflict{m.ID, ".", notSyncedPrefix + "the list of conflicts cannot be read: " + err.Error()})
			continue
		}
		acked := make(map[string]string, len(acks))
		for _, v := range acks {
			acked[v[0].(string)] = v[1].(string)
		}
		for _, v := range r {
			c := Conflict{v[0].(string), v[1].(string), v[2].(string)}
			if acked[c.Path] != c.Reason {
				out = append(out, c)
			}
		}
	}
	return out, nil
}

func credentialPath(id string) (string, error) {
	if b, err := hex.DecodeString(id); err != nil || len(b) != 16 {
		return "", errors.New("invalid credential ID")
	}
	root, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "credentials", id), nil
}

func storeCredential(id string, password []byte) error {
	vault := mygo.Secrets.Service("KaliumDrive")
	if err := vault.Set(id, password); err == nil {
		return nil
	} else if !errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("secure credential storage failed: %w", err)
	}
	name, err := credentialPath(id)
	if err != nil {
		return err
	}
	dir := filepath.Dir(name)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err = os.Chmod(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".credential-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(password)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp, name); err != nil {
		return fmt.Errorf("save credential: %w", err)
	}
	return nil
}

func loadCredential(id string) ([]byte, error) {
	vault := mygo.Secrets.Service("KaliumDrive")
	password, err := vault.Get(id)
	if err == nil {
		return password, nil
	}
	if !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, mygo.ErrSecretNotFound) {
		return nil, err
	}
	legacy := mygo.Secrets.Service(oldName)
	if password, err := legacy.Get(id); err == nil {
		if vault.Set(id, password) == nil {
			_ = legacy.Delete(id)
		}
		return password, nil
	} else if !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, mygo.ErrSecretNotFound) {
		return nil, err
	}
	name, pathErr := credentialPath(id)
	if pathErr != nil {
		return nil, pathErr
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, mygo.MaxSecretSize+1))
}

func deleteCredential(id string) error {
	for _, service := range []string{oldName, "KaliumDrive"} {
		vaultErr := mygo.Secrets.Service(service).Delete(id)
		if vaultErr != nil && !errors.Is(vaultErr, errors.ErrUnsupported) && !errors.Is(vaultErr, mygo.ErrSecretNotFound) {
			return vaultErr
		}
	}
	name, err := credentialPath(id)
	if err != nil {
		return err
	}
	err = os.Remove(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// serverURL parses the server address of an account.
func serverURL(server string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(server))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("server must use an absolute HTTP or HTTPS URL")
	}
	return u, nil
}

func saveAccount(ctx context.Context, id, server, username, password string, alias *string) error {
	password = strings.TrimSpace(password) // a copied app password often carries a space or line break
	u, e := serverURL(server)
	if e != nil {
		return e
	}
	if strings.TrimSpace(username) == "" || (password == "" && id == "") {
		return errors.New("username and app password are required")
	}
	freshID, e := newID()
	if e != nil {
		return e
	}
	a := Account{ID: freshID, Server: strings.TrimRight(u.String(), "/"), Username: strings.TrimSpace(username)}
	if alias != nil {
		a.Alias = strings.TrimSpace(*alias)
		if strings.ContainsAny(a.Alias, ":\r\n") {
			return errors.New("alias cannot contain a colon or line break")
		}
	}
	if password == "" {
		if alias == nil {
			return errors.New("app password required")
		}
		db, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer db.Close()
		result, err := db.ExecContext(ctx, "UPDATE accounts SET alias=? WHERE id=? AND server=? AND username=?", a.Alias, id, a.Server, a.Username)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err == nil && changed == 0 {
			return errors.New("enter an app password to change server or username")
		}
		return err
	}
	root, e := remoteFolderURL(a, "")
	if e != nil {
		return e
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rows, e := propfind(check, davClient, a, []byte(password), root+"/", "0")
	if e != nil {
		var status *statusErr
		if errors.As(e, &status) && status.code == http.StatusUnauthorized {
			return fmt.Errorf("account verification failed: the server refused the user name or app password; the app password must belong to that user name: %w", e)
		}
		return fmt.Errorf("account verification failed: %w", e)
	}
	if len(rows) == 0 || rows[0].Href == "" {
		return errors.New("server did not return a WebDAV folder")
	}
	a.Username = serverSpelling(root, rows[0].Href, a.Username)
	return changeAccount(ctx, id, &a, password, alias == nil)
}

// serverSpelling returns the user name as href writes it, when only upper and lower case differ from root.
// goFileServer ignores case at login but answers with the stored name, and every later path must match that.
func serverSpelling(root, href, username string) string {
	segments := func(s string) []string {
		u, err := url.Parse(s)
		if err != nil {
			return nil
		}
		parts := strings.Split(strings.TrimSuffix(u.EscapedPath(), "/"), "/")
		for i, part := range parts {
			parts[i], _ = url.PathUnescape(part) // EscapedPath has only valid escapes
		}
		return parts
	}
	want, got := segments(root), segments(href)
	last := len(want) - 1
	if len(got) != len(want) || !slices.Equal(want[:last], got[:last]) || !strings.EqualFold(want[last], got[last]) {
		return username
	}
	return got[last]
}

func removeAccount(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("account ID required")
	}
	return changeAccount(ctx, id, nil, "", false)
}

// serverLocks has one RWMutex per server URL. Syncs hold the read side while they run.
// Account edits and removals take the write side, so they wait only for syncs on that server.
var serverLocks sync.Map

func serverLock(server string) *sync.RWMutex {
	l, _ := serverLocks.LoadOrStore(server, &sync.RWMutex{})
	return l.(*sync.RWMutex)
}

// mappingLock returns the lock a sync holds while it runs one folder.
func mappingLock(id string) *sync.Mutex {
	l, _ := mappingLocks.LoadOrStore(id, &sync.Mutex{})
	return l.(*sync.Mutex)
}

// mappingMu serializes registry writes. Adds take only this lock, so they work while syncs run.
var mappingMu sync.Mutex

func changeAccount(ctx context.Context, id string, next *Account, password string, preserveAlias bool) error {
	mappingMu.Lock()
	defer mappingMu.Unlock()
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	var statements []storage.Statement
	var previous []string
	var moved [][2]string // old and new ID of the folders
	if id != "" {
		r, err := storage.QueryRows(ctx, db, "SELECT server,username,alias FROM accounts WHERE id=?", id)
		if err != nil {
			return err
		}
		if len(r) == 0 {
			return errors.New("account does not exist")
		}
		old := Account{id, r[0][0].(string), r[0][1].(string), r[0][2].(string)}
		// Only syncs on this account's server block the change.
		lock := serverLock(old.Server)
		if !lock.TryLock() {
			return errSyncRunning
		}
		defer lock.Unlock()
		if next != nil && preserveAlias {
			next.Alias = old.Alias
		}
		if next != nil && old.Server == next.Server && old.Username == next.Username {
			if err := storeCredential(id, []byte(password)); err != nil {
				return err
			}
			_, err = db.ExecContext(ctx, "UPDATE accounts SET alias=? WHERE id=?", next.Alias, id)
			return err
		}
		rows, err := storage.QueryRows(ctx, db, "SELECT id FROM mappings WHERE account_id=?", id)
		if err != nil {
			return err
		}
		for _, row := range rows {
			previous = append(previous, row[0].(string))
		}
		if next == nil {
			statements = append(statements, storage.Statement{SQL: "DELETE FROM mappings WHERE account_id=?", Args: []any{id}})
		} else {
			oldRoot, err := remoteFolderURL(old, "")
			if err != nil {
				return err
			}
			newRoot, err := remoteFolderURL(*next, "")
			if err != nil {
				return err
			}
			// A different remote must never inherit deletion history.
			for _, mid := range previous {
				ms, err := readMappings(ctx, mid)
				if err != nil {
					return err
				}
				if len(ms) != 1 {
					return errors.New("mapping changed during edit")
				}
				m := ms[0]
				if err := m.historyErr(); err != nil {
					return fmt.Errorf("%s: %w", m.RemoteLabel, err)
				}
				suffix, ok := strings.CutPrefix(m.Remote, oldRoot)
				if !ok || (suffix != "" && !strings.HasPrefix(suffix, "/")) {
					return errors.New("mapping outside account root")
				}
				fresh, err := newID()
				if err != nil {
					return err
				}
				statements = append(statements, replacementStatements(m, fresh, next.ID, newRoot+suffix, m.Local)...)
				moved = append(moved, [2]string{mid, fresh})
			}
		}
		statements = append(statements, storage.Statement{SQL: "DELETE FROM accounts WHERE id=?", Args: []any{id}})
	}
	if next != nil {
		if err = storeCredential(next.ID, []byte(password)); err != nil {
			return err
		}
		statements = append(statements, storage.Statement{SQL: "INSERT INTO accounts(id,server,username,alias) VALUES(?,?,?,?)", Args: []any{next.ID, next.Server, next.Username, next.Alias}})
	}
	if err = storage.Transaction(ctx, db, statements); err != nil {
		if next != nil {
			return errors.Join(err, deleteCredential(next.ID))
		}
		return err
	}
	for _, mid := range previous {
		stopWatch(mid)
	}
	for _, ids := range moved {
		carryFileStats(ctx, ids[0], ids[1])
	}
	if id != "" {
		if err := deleteCredential(id); err != nil {
			return fmt.Errorf("account change saved but old credential %s could not be removed: %w", id, err)
		}
	}
	return nil
}

func addMapping(ctx context.Context, accountID, remotePath, local string) error {
	_, err := saveMapping(ctx, "", accountID, remotePath, local)
	return err
}

func replacementStatements(m Mapping, fresh, accountID, remote, local string) []storage.Statement {
	var statements []storage.Statement
	statements = append(statements, storage.Statement{SQL: "UPDATE mappings SET id=?,account_id=?,remote=?,local=?,paused=1 WHERE id=?", Args: []any{fresh, accountID, remote, local, m.ID}})
	for _, x := range m.Exclusions {
		statements = append(statements, storage.Statement{SQL: "INSERT INTO exclusions(mapping_id,path) VALUES(?,?)", Args: []any{fresh, ":" + x}})
	}
	return statements
}

// carryFileStats copies the hash cache to the new ID of a folder that kept its local path, so a first sync with another
// server need not read the unchanged files again. Nothing else moves: history from another server could delete files.
// Call it only after the registry change is saved: opening the new database earlier would leave out the exclusions.
// It is only a cache, so a failure or an interruption just means that files are read again.
func carryFileStats(ctx context.Context, from, to string) {
	source, err := openMappingDB(ctx, from)
	if err != nil {
		return
	}
	defer source.Close()
	rows, err := storage.QueryRows(ctx, source, "SELECT path,size,mtime,hash FROM filestat WHERE mapping_id=?", from)
	if err != nil || len(rows) == 0 {
		return
	}
	target, err := openMappingDB(ctx, to)
	if err != nil {
		return
	}
	defer target.Close()
	statements := make([]storage.Statement, len(rows))
	for i, row := range rows {
		statements[i] = storage.Statement{SQL: "INSERT OR IGNORE INTO filestat(mapping_id,path,size,mtime,hash) VALUES(?,?,?,?,?)", Args: append([]any{to}, row...)}
	}
	_ = storage.Transaction(ctx, target, statements)
}

func saveMapping(ctx context.Context, editing, accountID, remotePath, local string) (string, error) {
	mappingMu.Lock()
	defer mappingMu.Unlock()
	// Adding a folder touches no running sync, so only edits wait, and only for their own folder.
	if editing != "" {
		unlock, err := tryLockMapping(editing)
		if err != nil {
			return "", err
		}
		defer unlock()
	}
	abs, e := filepath.Abs(strings.TrimSpace(local))
	if e != nil || strings.TrimSpace(local) == "" {
		return "", errors.New("choose a valid local folder")
	}
	if info, er := os.Stat(abs); er == nil && !info.IsDir() {
		return "", errors.New("local path is not a folder")
	}
	if info, er := os.Lstat(abs); er == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("local sync folder cannot be a symbolic link")
	}
	dataDir, e := mygo.App.Path(mygo.PathUserData)
	if e != nil {
		return "", e
	}
	dataDir, e = filepath.Abs(dataDir)
	if e != nil {
		return "", e
	}
	// Compare real locations: a symbolic link in any existing ancestor can point into app data.
	realAbs, e := resolveExisting(abs)
	if e != nil {
		return "", e
	}
	realData, e := resolveExisting(dataDir)
	if e != nil {
		return "", e
	}
	if overlapsAny(dataDir, []string{abs}) || overlapsAny(realData, []string{realAbs}) {
		return "", errors.New("local sync folder cannot contain or be inside app data")
	}
	all, e := mappings(ctx)
	if e != nil {
		return "", e
	}
	var old *Mapping
	for _, m := range all {
		if m.ID == editing {
			old = &m
			continue
		}
		other, _ := resolveExisting(m.Local)
		if other == "" {
			other = m.Local
		}
		if overlapsAny(realAbs, []string{other}) {
			return "", errors.New("local sync folders cannot overlap")
		}
	}
	acc, e := accounts(ctx)
	if e != nil {
		return "", e
	}
	if editing != "" && old == nil {
		return "", errors.New("sync folder not found")
	}
	if old != nil {
		if err := old.historyErr(); err != nil {
			return "", err // the edit would drop the exclusions
		}
	}
	var found *Account
	for _, a := range acc {
		if a.ID == accountID {
			found = &a
		}
	}
	if found == nil {
		return "", errors.New("account does not exist")
	}
	remote, e := remoteFolderURL(*found, remotePath)
	if e != nil {
		return "", e
	}
	id, e := newID()
	if e != nil {
		return "", e
	}
	db, e := openDB(ctx)
	if e != nil {
		return "", e
	}
	defer db.Close()
	if old != nil {
		if old.AccountID == accountID && old.Remote == remote && old.Local == abs {
			return editing, nil
		}
		e = storage.Transaction(ctx, db, replacementStatements(*old, id, accountID, remote, abs))
		if e == nil {
			stopWatch(editing)
			if old.Local == abs {
				carryFileStats(ctx, editing, id)
			}
		}
		return id, e
	}
	_, e = db.ExecContext(ctx, "INSERT INTO mappings(id,account_id,remote,local) VALUES(?,?,?,?)", id, accountID, remote, abs)
	return id, e
}

// resolveExisting resolves symbolic links in the longest existing prefix of p and re-appends the rest.
func resolveExisting(p string) (string, error) {
	rest := ""
	for cur := p; ; {
		if _, err := os.Lstat(cur); err == nil {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			return filepath.Join(real, rest), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p, nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func remoteFolderURL(account Account, relative string) (string, error) {
	relative = strings.TrimSpace(strings.ReplaceAll(relative, "\\", "/"))
	if strings.ContainsRune(relative, 0) || path.IsAbs(relative) {
		return "", errors.New("remote folder must be a relative path from the account root")
	}
	relative = path.Clean(relative)
	if relative == "." {
		relative = ""
	}
	if relative == ".." || strings.HasPrefix(relative, "../") {
		return "", errors.New("remote folder must stay inside the account root")
	}
	u, err := url.Parse(account.Server)
	if err != nil {
		return "", err
	}
	escaped := strings.TrimRight(u.EscapedPath(), "/") + "/remote.php/dav/files/" + url.PathEscape(account.Username)
	decoded, err := url.PathUnescape(escaped)
	if err != nil {
		return "", err
	}
	u.Path, u.RawPath = decoded, escaped
	root := u.String() + "/"
	if relative == "" {
		return strings.TrimRight(root, "/"), nil
	}
	return childURL(root, relative)
}
