package main

import (
	"context"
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
	respond(w, 200, s.allowedProjects(r.Header))
}

func (s *service) history(w http.ResponseWriter, r *http.Request) {
	results, err := s.releaseHistory(r.Context(), r.PathValue("project"))
	writeResult(w, 200, results, err)
}

type operationError struct {
	status  int
	message string
}

func (e *operationError) Error() string { return e.message }

var storageError = &operationError{503, "storage unavailable"}

func writeResult(w http.ResponseWriter, status int, result any, err error) {
	if err != nil {
		var op *operationError
		if !errors.As(err, &op) {
			op = storageError
		}
		http.Error(w, op.message, op.status)
		return
	}
	respond(w, status, result)
}

func (s *service) releaseHistory(ctx context.Context, project string) ([]json.RawMessage, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT result FROM releases WHERE project=? ORDER BY rowid DESC", project)
	if err != nil {
		return nil, storageError
	}
	defer rows.Close()
	results := []json.RawMessage{}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, storageError
		}
		results = append(results, data)
	}
	if rows.Err() != nil {
		return nil, storageError
	}
	return results, nil
}

func (s *service) latest(w http.ResponseWriter, r *http.Request) {
	data, err := s.latestRelease(r.Context(), r.PathValue("project"))
	writeResult(w, 200, data, err)
}

func (s *service) getRelease(ctx context.Context, project, id string) (json.RawMessage, error) {
	return readRelease(s.db.QueryRowContext(ctx, "SELECT result FROM releases WHERE project=? AND id=?", project, id))
}

func (s *service) latestRelease(ctx context.Context, project string) (json.RawMessage, error) {
	return readRelease(s.db.QueryRowContext(ctx, `SELECT result FROM releases WHERE project=? AND status='completed' ORDER BY julianday(json_extract(CAST(result AS TEXT),'$.finished_at')) DESC,rowid DESC LIMIT 1`, project))
}

func readRelease(row *sql.Row) (json.RawMessage, error) {
	var data []byte
	err := row.Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &operationError{404, "release not found"}
	}
	if err != nil {
		return nil, storageError
	}
	return data, nil
}

func (s *service) confirm(w http.ResponseWriter, r *http.Request) {
	data, err := s.transition(r.Context(), r.PathValue("project"), r.PathValue("id"), "queued")
	writeResult(w, 202, data, err)
}

func (s *service) cancel(w http.ResponseWriter, r *http.Request) {
	data, err := s.transition(r.Context(), r.PathValue("project"), r.PathValue("id"), "cancelled")
	writeResult(w, 200, data, err)
}

func (s *service) transition(ctx context.Context, project, id, next string) (json.RawMessage, error) {
	// A conditional write serializes confirm/cancel with the worker's queue claim.
	var data []byte
	err := s.db.QueryRowContext(ctx, `UPDATE releases SET status=?1,
 result=CASE WHEN ?1='cancelled' THEN json_set(CAST(result AS TEXT),'$.status',?1,'$.finished_at',?4)
 ELSE json_set(CAST(result AS TEXT),'$.status',?1) END
 WHERE project=?2 AND id=?3 AND (status='pending_confirmation' OR (?1='cancelled' AND status='queued'))
 RETURNING result`, next, project, id, time.Now().UTC().Format(time.RFC3339Nano)).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		err = s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM releases WHERE project=? AND id=?)", project, id).Scan(&exists)
		if err == nil {
			if !exists {
				return nil, &operationError{404, "release not found"}
			}
			return nil, &operationError{409, "release state does not allow this action"}
		}
	}
	if err != nil {
		return nil, storageError
	}
	if next == "queued" {
		s.notifyWorker()
	}
	return data, nil
}
