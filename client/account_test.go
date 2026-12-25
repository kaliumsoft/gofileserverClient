package client

import (
	"context"
	"errors"
	"github.com/egoist/mygo"
	"gofileserverclient/exclusions"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAccountAndFolderSelection(t *testing.T) {
	isolateConfig(t)
	ctx := context.Background()
	const server = "https://files.example.org"
	oldClient := davClient
	defer func() { davClient = oldClient }()
	scans := 0
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || password != "valid" {
			w.WriteHeader(401)
			return
		}
		root, depth := "/remote.php/dav/files/"+user+"/", "0"
		if r.Method == "PROPFIND" && r.Header.Get("Depth") == "0" {
			// Reachability probe before sync; not part of the listing under test.
			w.WriteHeader(207)
			w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>/</href></response></multistatus>`))
			return
		}
		if r.Header.Get("Depth") == "1" {
			if r.URL.Path == root+"my folder/" {
				if r.Method != "PROPFIND" {
					t.Fatal(r.Method)
				}
				w.WriteHeader(207)
				w.Write([]byte(`<multistatus xmlns="DAV:">
 <response><href>./</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response>
 <response><href>file</href><propstat><prop><resourcetype/></prop></propstat></response>
 <response><href>nested/deeper/</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response>
 <response><href>one%20%26%20two/</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response>
 </multistatus>`))
				return
			}
			root += "two/"
			depth = "1"
			scans++
		}
		if r.Method != "PROPFIND" || r.URL.Path != root || r.Header.Get("Depth") != depth {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(207)
		w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>./</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response></multistatus>`))
	})}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if addAccount(ctx, server, "alice", "bad") == nil {
		t.Fatal("accepted invalid password")
	}
	must(addAccount(ctx, server, "alice", "valid"))
	as, err := accounts(ctx)
	must(err)
	if len(as) != 1 {
		t.Fatal(as)
	}
	id := as[0].ID
	defer func() { deleteCredential(id) }()
	folders, err := (Service{}).RemoteFolders(id, "my folder")
	must(err)
	if len(folders) != 1 || folders[0] != "one & two" {
		t.Fatal(folders)
	}
	if _, err := (Service{}).RemoteFolders(id, "../outside"); err == nil {
		t.Fatal("browsed outside account root")
	}
	for _, name := range []string{"one", "two"} {
		must(addMapping(ctx, id, name, t.TempDir()))
	}
	ms, err := mappings(ctx)
	must(err)
	if ms[1].RemoteLabel != ms[1].Remote {
		t.Fatal("missing full URL without alias")
	}
	if (Service{}).OpenLocalFolder("missing") == nil {
		t.Fatal("opened unknown mapping")
	}
	oldID := ms[1].ID
	must((Service{}).EditAccount(id, server, "alice", "", " Home "))
	ms, err = mappings(ctx)
	must(err)
	if ms[1].ID != oldID || ms[1].RemoteLabel != "Home:two" || ms[1].Paused {
		t.Fatal(ms)
	}
	if (Service{}).EditAccount(id, server, "other", "", "Home") == nil {
		t.Fatal("identity changed without a password")
	}
	must(runCLI([]string{"sync", "--mapping", ms[1].ID}))
	if scans != 1 {
		t.Fatalf("expected one scan, got %d", scans)
	}
	db, err := openMappingDB(ctx, oldID)
	must(err)
	var listed int
	must(db.QueryRowContext(ctx, "SELECT value FROM state WHERE key='listed_files'").Scan(&listed))
	must(db.Close())
	if listed != 0 {
		t.Fatal(listed)
	}
	must(setPaused(ctx, ms[1].ID, true))
	must((Service{}).SaveExclusions(ms[1].ID, "skip"))
	result, err := (Service{}).SyncFolder(ms[1].ID)
	must(err)
	if len(result) != 1 || result[0].MappingID != ms[1].ID || result[0].Message != "Paused" {
		t.Fatal(result)
	}
	if runCLI([]string{"sync", "--mapping", "missing"}) == nil {
		t.Fatal("unknown mapping accepted")
	}
	if saveAccount(ctx, id, server, "bob", "bad", nil) == nil {
		t.Fatal("invalid edit accepted")
	}
	must(saveAccount(ctx, id, server, "bob", "valid", nil))
	as, err = accounts(ctx)
	must(err)
	id = as[0].ID
	ms, err = mappings(ctx)
	must(err)
	if len(ms) != 2 || !ms[0].Paused || ms[1].Remote != server+"/remote.php/dav/files/bob/two" || len(ms[1].Exclusions) != 1 {
		t.Fatal(ms)
	}
	old := ms[1]
	edit := (Service{}).EditMapping
	must(edit(old.ID, id, "two", old.Local))
	if edit(old.ID, id, "../outside", old.Local) == nil || edit(old.ID, id, "new", ms[0].Local) == nil {
		t.Fatal("invalid mapping edit accepted")
	}
	local := t.TempDir()
	must(edit(old.ID, id, "new folder", local))
	ms, err = mappings(ctx)
	must(err)
	if len(ms) != 2 || ms[1].ID == old.ID || !ms[1].Paused || ms[1].RemoteLabel != "Home:new folder" || ms[1].Local != local || ms[1].Remote != server+"/remote.php/dav/files/bob/new%20folder" || len(ms[1].Exclusions) != 1 || ms[1].Exclusions[0] != "skip" {
		t.Fatal(ms)
	}
	if edit(old.ID, id, "two", old.Local) == nil {
		t.Fatal("stale edit accepted")
	}
	service := Service{}
	defaults, err := service.GlobalExclusions()
	must(err)
	if !strings.Contains(defaults, "Thumbs.db") {
		t.Fatal(defaults)
	}
	must(service.SaveExclusions("", defaults+"\nreports"))
	must(service.SaveExclusions(ms[1].ID, "!reports\\final.pdf\n*.tmp\n!keep.tmp"))
	if service.SaveExclusions(ms[1].ID, `..\bad`) == nil {
		t.Fatal("invalid rule accepted")
	}
	ms, err = mappings(ctx)
	must(err)
	if strings.Join(ms[1].Exclusions, "\n") != "!reports/final.pdf\n*.tmp\n!keep.tmp" || len(ms[0].Exclusions) != 0 {
		t.Fatal(ms)
	}
	must(service.SaveExclusions("", ""))
	global, err := service.GlobalExclusions()
	must(err)
	if global != "" {
		t.Fatal(global)
	}
	must((Service{}).RemoveAccount(id, false))
	ms, err = mappings(ctx)
	must(err)
	if len(ms) != 0 {
		t.Fatal(ms)
	}
	if _, err := loadCredential(id); err == nil {
		t.Fatal("credential retained")
	}
}

// A secret store is found through the session bus. Without one, the tests keep
// passwords in their temporary directory and leave the user's key ring alone.
func TestMain(m *testing.M) {
	os.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent")
	os.Exit(m.Run())
}

func TestPastedPasswordAndRefusedLogin(t *testing.T) {
	isolateConfig(t)
	ctx := context.Background()
	const server = "https://files.example.org"
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != "token" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(207)
		w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>./</href></response></multistatus>`))
	})}
	var status *statusErr
	err := addAccount(ctx, server, "alice", "wrong")
	if !errors.As(err, &status) || status.code != 401 || !strings.Contains(err.Error(), "refused the user name or app password") {
		t.Fatal(err)
	}
	if as, err := accounts(ctx); err != nil || len(as) != 0 {
		t.Fatal(as, err)
	}
	if err := addAccount(ctx, server, "alice", " \t\r\n"); err == nil || err.Error() != "username and app password are required" {
		t.Fatal(err)
	}
	if err := addAccount(ctx, server, "alice", "  token \r\n"); err != nil {
		t.Fatal(err)
	}
	as, err := accounts(ctx)
	if err != nil || len(as) != 1 {
		t.Fatal(as, err)
	}
	id := as[0].ID
	defer deleteCredential(id)
	// A blank password in an edit keeps the stored one.
	if err := (Service{}).EditAccount(id, server, "alice", "  ", "Home"); err != nil {
		t.Fatal(err)
	}
	if password, err := loadCredential(id); err != nil || string(password) != "token" {
		t.Fatalf("stored %q: %v", password, err)
	}
	if runtime.GOOS == "linux" {
		name, err := credentialPath(id)
		if err == nil {
			_, err = os.Stat(name)
		}
		if err != nil {
			t.Fatal("tests reached the key ring of the user:", err)
		}
	}
}

func TestTransferActivity(t *testing.T) {
	var message string
	o := syncOptions{activity: func(detail string) { message = detail }}
	progress := o.transfer("Downloading", "photo.jpg", 2, 4, -1)
	if message != "photo.jpg\nDownloading at 0 B/s\n2 of 4 files" {
		t.Fatal(message)
	}
	progress(1024, 2048, true)
	if !strings.HasPrefix(message, "photo.jpg\nDownloading 1.0 KiB of 2.0 KiB at ") || !strings.HasSuffix(message, "/s\n2 of 4 files") {
		t.Fatal(message)
	}
	progress = o.transfer("Uploading", "notes.txt", 1, 1, -1)
	progress(80, -1, true)
	if strings.Contains(message, "%") || !strings.Contains(message, "Uploading 80 B at ") || !strings.HasSuffix(message, "1 of 1 files") {
		t.Fatal(message)
	}
}

func TestExclusionOrder(t *testing.T) {
	rules := strings.Split(strings.TrimSpace(exclusions.Nextcloud), "\n")
	rules = append(rules, "reports", "*.tmp", "!reports/final.pdf", "!keep.tmp", "private/keep.tmp", exclusions.Stored("!secret[1]"))
	for name, want := range map[string]bool{
		"a/.DS_Store": true, "folder/Thumbs.db": true, "dir/part.filepart": true, "notes.txt": false,
		"reports/draft.pdf": true, "reports/final.pdf": false, "dir/keep.tmp": false,
		"private/keep.tmp": true, "!secret[1]": true, "secret1": false,
	} {
		if got, _ := exclusions.Match(name, rules); got != want {
			t.Errorf("%s excluded=%t", name, got)
		}
	}
	if excluded, descend := exclusions.Match("reports", []string{"reports", "!reports/final.pdf"}); !excluded || !descend {
		t.Fatal("must inspect excluded parent")
	}
}

func TestListingProgress(t *testing.T) {
	if !strings.Contains(listingProgress(3, 10), "3 of ~10") || strings.Contains(listingProgress(3, -1), "of") || strings.Contains(listingProgress(12, 10), "of") {
		t.Fatal("incorrect listing estimate")
	}
}

func TestQueueOrder(t *testing.T) {
	q := syncQueue{running: map[string]*syncJob{"one": {server: "a"}}, waiting: []*syncJob{
		{mapping: Mapping{ID: "two"}, server: "a"},
		{mapping: Mapping{ID: "three"}, server: "b"},
		{mapping: Mapping{ID: "four"}, server: "c"},
	}}
	if q.next() != -1 {
		t.Fatal("serial queue ran a second job")
	}
	q.parallel = true
	if q.next() != 1 {
		t.Fatal("must skip busy server")
	}
	if err := q.move("four", -1); err != nil {
		t.Fatal(err)
	}
	if q.waiting[q.next()].mapping.ID != "four" {
		t.Fatal("priority ignored")
	}
	if err := q.move("four", 1); err != nil {
		t.Fatal(err)
	}
	if q.waiting[q.next()].mapping.ID != "three" {
		t.Fatal("move down ignored")
	}
	if q.move("two", -1) == nil {
		t.Fatal("moved beyond start")
	}
}

func TestStopSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	desktop.running["one"] = &syncJob{server: "a", cancel: cancel}
	desktop.waiting = []*syncJob{{mapping: Mapping{ID: "two"}, server: "a"}}
	defer func() {
		delete(desktop.running, "one")
		delete(desktop.status, "one")
		delete(desktop.status, "two")
		desktop.waiting = nil
	}()
	(Service{}).StopSync("two")
	if ctx.Err() != nil || len(desktop.waiting) != 0 {
		t.Fatal("stopping queued job affected running job")
	}
	(Service{}).StopSync("")
	if ctx.Err() == nil {
		t.Fatal("running job not canceled")
	}
}

func TestMissingFolderAndFreshDatabase(t *testing.T) {
	isolateConfig(t)
	ctx := context.Background()
	old := davClient
	defer func() { davClient = old }()
	deletes, gets := 0, 0
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(207)
			w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>./</href><propstat><prop><resourcetype><collection/></resourcetype></prop></propstat></response><response><href>file.txt</href><propstat><prop><getetag>"one"</getetag></prop></propstat></response></multistatus>`))
		case "GET":
			gets++
			w.Write([]byte("original"))
		case "DELETE":
			if r.Header.Get("If-Match") != `"one"` {
				t.Error("unconditional delete")
			}
			deletes++
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected %s", r.Method)
		}
	})}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(addAccount(ctx, "https://files.example.org", "test", "secret"))
	as, err := accounts(ctx)
	must(err)
	a := as[0]
	defer deleteCredential(a.ID)
	local := t.TempDir()
	must(addMapping(ctx, a.ID, "test", local))
	ms, err := mappings(ctx)
	must(err)
	m := ms[0]
	syncRun := func(action string) error {
		_, err := syncMappingWithOptions(ctx, m, a, syncOptions{missingAction: action})
		return err
	}
	file := filepath.Join(local, "file.txt")
	must(syncRun(""))
	if gets != 1 {
		t.Fatal("fresh mapping did not download")
	}
	must(os.Remove(file))
	if err := syncRun(""); !errors.Is(err, errMissingLocal) || deletes != 0 || gets != 1 {
		t.Fatalf("missing folder not blocked: %v", err)
	}
	desktop.status[m.ID] = SyncUpdate{m.ID, "missing", ""}
	defer delete(desktop.status, m.ID)
	must((Service{}).ResolveMissing(m.ID, "ignore"))
	_, err = desktop.enqueue(ctx, m.ID)
	must(err)
	if desktop.status[m.ID].State != "ignored" {
		t.Fatal("ignored mapping requeued")
	}
	delete(desktop.status, m.ID)
	must(syncRun("download"))
	data, err := os.ReadFile(file)
	must(err)
	if string(data) != "original" || deletes != 0 {
		t.Fatal("restore failed")
	}
	root, err := mygo.App.Path(mygo.PathUserData)
	must(err)
	dbFile := filepath.Join(root, "mappings", m.ID+".sqlite3")
	must(os.Remove(dbFile))
	must(syncRun(""))
	db, err := openMappingDB(ctx, m.ID)
	must(err)
	history, err := baselineEntries(ctx, db, m.ID)
	must(err)
	must(db.Close())
	if len(history) != 1 || history[0].Path != "file.txt" || history[0].ETag != `"one"` || history[0].Hash == "" {
		t.Fatal("identical file not adopted")
	}
	must(os.Remove(file))
	must(syncRun("remove"))
	if deletes != 1 {
		t.Fatalf("expected one approved deletion, got %d", deletes)
	}
	must(os.Remove(dbFile))
	must(os.WriteFile(file, []byte("different"), 0600))
	must(syncRun(""))
	data, err = os.ReadFile(file)
	must(err)
	cs, err := conflicts(ctx)
	must(err)
	if string(data) != "different" || len(cs) != 1 || deletes != 1 {
		t.Fatal("fresh sync overwrote a conflicting file")
	}
	must(os.Remove(file))
	must(os.Remove(dbFile))
	must(syncRun(""))
	data, err = os.ReadFile(file)
	must(err)
	if string(data) != "original" || deletes != 1 {
		t.Fatal("lost database did not trigger a fresh download")
	}
}
