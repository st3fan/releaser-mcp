package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

func (job *release) planImages(p project) {
	for _, img := range p.Images {
		job.Images = append(job.Images, releaseImage{Destination: p.Registry + "/" + img.Name + ":" + job.Version, Dockerfile: img.Dockerfile, Context: img.Context})
	}
	if len(job.Images) == 1 {
		job.Image = job.Images[0].Destination
	}
}

func (s *service) notifyWorker() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *service) listProjects(w http.ResponseWriter, r *http.Request) {
	respond(w, 200, s.allowedProjects(r))
}

func (s *service) history(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.QueryContext(r.Context(), "SELECT result FROM releases WHERE project=? ORDER BY rowid DESC", r.PathValue("project"))
	if err != nil {
		http.Error(w, "storage unavailable", 503)
		return
	}
	defer rows.Close()
	results := []json.RawMessage{}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			http.Error(w, "storage unavailable", 503)
			return
		}
		results = append(results, data)
	}
	if rows.Err() != nil {
		http.Error(w, "storage unavailable", 503)
		return
	}
	respond(w, 200, results)
}

func (s *service) latest(w http.ResponseWriter, r *http.Request) {
	var data []byte
	err := s.db.QueryRowContext(r.Context(), `SELECT result FROM releases WHERE project=? AND status='completed' ORDER BY julianday(json_extract(CAST(result AS TEXT),'$.finished_at')) DESC,rowid DESC LIMIT 1`, r.PathValue("project")).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "storage unavailable", 503)
		return
	}
	respond(w, 200, json.RawMessage(data))
}

func (s *service) confirm(w http.ResponseWriter, r *http.Request) {
	s.transition(w, r, "queued")
}

func (s *service) cancel(w http.ResponseWriter, r *http.Request) {
	s.transition(w, r, "cancelled")
}

func (s *service) transition(w http.ResponseWriter, r *http.Request, next string) {
	// A conditional write serializes confirm/cancel with the worker's queue claim.
	var data []byte
	err := s.db.QueryRowContext(r.Context(), `UPDATE releases SET status=?1,
 result=CASE WHEN ?1='cancelled' THEN json_set(CAST(result AS TEXT),'$.status',?1,'$.finished_at',?4)
 ELSE json_set(CAST(result AS TEXT),'$.status',?1) END
 WHERE project=?2 AND id=?3 AND (status='pending_confirmation' OR (?1='cancelled' AND status='queued'))
 RETURNING result`, next, r.PathValue("project"), r.PathValue("id"), time.Now().UTC().Format(time.RFC3339Nano)).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		err = s.db.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM releases WHERE project=? AND id=?)", r.PathValue("project"), r.PathValue("id")).Scan(&exists)
		if err == nil {
			if !exists {
				http.NotFound(w, r)
			} else {
				http.Error(w, "release state does not allow this action", 409)
			}
			return
		}
	}
	if err != nil {
		http.Error(w, "storage unavailable", 503)
		return
	}
	if next == "queued" {
		s.notifyWorker()
		respond(w, 202, json.RawMessage(data))
		return
	}
	respond(w, 200, json.RawMessage(data))
}
