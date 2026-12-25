package client

import (
	"net/http"
	"testing"
)

func TestAcknowledgeProblem(t *testing.T) {
	r := newRig(t)
	const refused = "not synced: the server answered 403 Forbidden"
	const failed = "not synced: the server answered 500 Internal Server Error"
	r.write("a.txt", "a")
	r.write("b.txt", "b")
	refuse := func(status int) {
		a, b := answer("PUT", "a.txt", status), answer("PUT", "b.txt", 403)
		r.dav.onRequest(func(w http.ResponseWriter, q *http.Request, p string) bool { return a(w, q, p) || b(w, q, p) })
		r.mustSync()
	}
	refuse(403)
	r.wantConflicts("a.txt: "+refused, "b.txt: "+refused)

	r.check((Service{}).AcknowledgeProblems(r.m.ID, []string{"a.txt"}, refused))
	r.wantConflicts("b.txt: " + refused)
	refuse(403) // the same error stays hidden; every read opens the database again
	r.wantConflicts("b.txt: " + refused)

	refuse(500)
	r.wantConflicts("a.txt: "+failed, "b.txt: "+refused)
	refuse(403) // the acknowledged text returns after another one
	r.wantConflicts("a.txt: "+refused, "b.txt: "+refused)

	// It goes with its message when the folder selection forgets the path.
	r.check((Service{}).AcknowledgeProblems(r.m.ID, []string{"a.txt"}, refused))
	r.check(forgetHistory(t.Context(), r.m.ID, []string{"a.txt"}))
	refuse(403)
	r.wantConflicts("a.txt: "+refused, "b.txt: "+refused)

	// An acknowledgement ends when the path has synced.
	r.check((Service{}).AcknowledgeProblems(r.m.ID, []string{"a.txt", "b.txt"}, refused))
	r.wantConflicts()
	r.dav.onRequest(nil)
	r.mustSync()
	db, err := openMappingDB(t.Context(), r.m.ID)
	r.check(err)
	defer db.Close()
	var left int
	r.check(db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM state WHERE substr(key,1,4)=?", ackPrefix).Scan(&left))
	if left != 0 {
		t.Fatalf("%d acknowledgements left", left)
	}
}

func TestAcknowledgeProblemRefusesConflicts(t *testing.T) {
	r := newRig(t)
	if err := (Service{}).AcknowledgeProblems(r.m.ID, []string{"a.txt"}, "remote file already exists"); err == nil {
		t.Fatal("a conflict was acknowledged")
	}
}
