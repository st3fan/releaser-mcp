package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The worker may have claimed a queued row before a cancellation arrives.
// Exercise both orderings against persisted state, without timing a Docker build.
func TestCancelQueuedRelease(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE releases(project TEXT,id TEXT,status TEXT,result TEXT);
 INSERT INTO releases VALUES('demo','queued','queued','{"status":"queued"}'),
 ('demo','claimed','building','{"status":"building"}');`)
	if err != nil {
		t.Fatal(err)
	}
	s := service{db: db}
	for _, tc := range []struct {
		id    string
		code  int
		state string
	}{{"queued", 200, "cancelled"}, {"claimed", 409, "building"}} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.SetPathValue("project", "demo")
		req.SetPathValue("id", tc.id)
		res := httptest.NewRecorder()
		s.cancel(res, req)
		if res.Code != tc.code {
			t.Errorf("%s: status %d", tc.id, res.Code)
		}
		var state, visible string
		err = db.QueryRow(`SELECT status,json_extract(result,'$.status') FROM releases WHERE id=?`, tc.id).Scan(&state, &visible)
		if err != nil || state != tc.state || visible != state {
			t.Fatalf("%s: state=%s visible=%s err=%v", tc.id, state, visible, err)
		}
	}
}
