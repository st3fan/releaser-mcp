package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/mod/semver"
	_ "modernc.org/sqlite"
)

type release struct {
	ID       string     `json:"id"`
	Project  string     `json:"project"`
	Commit   string     `json:"commit"`
	Version  string     `json:"version"`
	Tag      string     `json:"tag"`
	Image    string     `json:"image"`
	Status   string     `json:"status"`
	Digest   string     `json:"digest,omitempty"`
	Error    string     `json:"error,omitempty"`
	Created  time.Time  `json:"created_at"`
	Started  *time.Time `json:"started_at,omitempty"`
	Finished *time.Time `json:"finished_at,omitempty"`
}

type service struct {
	registry registryCredentials
	db       *sql.DB
	projects map[string]project
	scopes   map[[32]byte][]string
	wake     chan struct{}
}

func (s *service) authorized(r *http.Request, id string) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return false
	}
	key := sha256.Sum256([]byte(token))
	for hash, projects := range s.scopes {
		if subtle.ConstantTimeCompare(hash[:], key[:]) == 1 {
			for _, p := range projects {
				if p == id {
					return true
				}
			}
		}
	}
	return false
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

var sha = regexp.MustCompile(`^[0-9a-f]{40}$`)

func validVersion(v string) bool {
	return len(v) <= 128 && versionTag.MatchString(v) && semver.IsValid("v"+v)
}

var versionTag = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+[0-9A-Za-z.-]*$`)

func (s *service) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("project")
		if !s.authorized(r, id) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "authorized project token required", 401)
			return
		}
		next(w, r)
	}
}

func (s *service) get(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("project")
	var data []byte
	err := s.db.QueryRowContext(r.Context(), "SELECT result FROM releases WHERE project=? AND id=?", id, r.PathValue("id")).Scan(&data)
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

func (s *service) prepare(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("project")
	var req struct {
		Ref, Version string
		Confirm      *bool
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid release request", 400)
		return
	}
	if req.Confirm == nil || *req.Confirm || !validVersion(req.Version) || (req.Ref != "HEAD" && !sha.MatchString(req.Ref)) {
		http.Error(w, "expected ref (HEAD or full commit), Docker-compatible semantic version and confirm=false", 400)
		return
	}
	p := s.projects[id]
	commit := req.Ref
	if commit == "HEAD" {
		out, err := git("", "ls-remote", "--exit-code", "--heads", p.Repository, "refs/heads/"+p.Branch)
		fields := strings.Fields(out)
		if err != nil || len(fields) != 2 || !sha.MatchString(fields[0]) {
			http.Error(w, "could not resolve configured branch", 502)
			return
		}
		commit = fields[0]
	}
	job := release{ID: uuid.NewString(), Project: id, Commit: commit, Version: req.Version, Tag: "v" + req.Version, Image: p.Registry + "/" + p.Images[0].Name + ":" + req.Version, Created: time.Now().UTC(), Status: "queued"}
	data, _ := json.Marshal(job)
	plan, _ := json.Marshal(p)
	result, err := s.db.ExecContext(r.Context(), "INSERT INTO releases(id,project,version,result,plan,status) VALUES(?,?,?,?,?,'queued') ON CONFLICT(project,version) DO NOTHING", job.ID, id, req.Version, data, plan)
	if err != nil {
		http.Error(w, "storage unavailable", 503)
		return
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		http.Error(w, "release version already exists", 409)
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	w.Header().Set("Location", fmt.Sprintf("/projects/%s/releases/%s", id, job.ID))
	respond(w, 202, job)
}

func (s *service) save(job release) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("UPDATE releases SET result=?,status=? WHERE id=?", data, job.Status, job.ID)
	return err
}

func (s *service) work() error {
	for {
		var job release
		var p project
		var data, plan []byte
		err := s.db.QueryRow("SELECT result,plan FROM releases WHERE status='queued' ORDER BY rowid LIMIT 1").Scan(&data, &plan)
		if errors.Is(err, sql.ErrNoRows) {
			<-s.wake
			continue
		}
		if err != nil {
			return err
		}
		if err = json.Unmarshal(data, &job); err != nil {
			return err
		}
		if err = json.Unmarshal(plan, &p); err != nil {
			return err
		}
		start := time.Now().UTC()
		job.Started = &start
		job.Status = "building"
		if err = s.save(job); err != nil {
			return err
		}
		err = s.execute(&job, p)
		end := time.Now().UTC()
		job.Finished = &end
		job.Status = "completed"
		if err != nil {
			job.Status = "failed"
			job.Error = err.Error()
		}
		if err = s.save(job); err != nil {
			return err
		}
	}
}

func main() {
	dir := os.Getenv("CONFIG_DIR")
	if dir == "" {
		dir = "/config"
	}
	cfg, projects, err := load(dir)
	if err != nil {
		log.Fatal(err)
	}
	registry, err := registryFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	// A second controller sharing this database must not claim jobs or mark live work interrupted.
	lock, err := os.OpenFile(cfg.Database+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		log.Fatal(err)
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		log.Fatal("could not acquire exclusive release database lock")
	}
	db, err := sql.Open("sqlite", cfg.Database)
	if err != nil {
		log.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS releases(id TEXT PRIMARY KEY, project TEXT NOT NULL, version TEXT NOT NULL, result BLOB NOT NULL, plan BLOB NOT NULL,status TEXT NOT NULL, UNIQUE(project,version))`)
	if err != nil {
		log.Fatal(err)
	}
	// Preserve partial outcomes and never replay an ambiguous external push automatically.
	_, err = db.Exec(`UPDATE releases SET status='interrupted',result=json_set(CAST(result AS TEXT),'$.status','interrupted','$.error','inspect registry and Git before retrying') WHERE status IN ('building','publishing')`)
	if err != nil {
		log.Fatal(err)
	}
	s := service{registry: registry, db: db, projects: projects, scopes: map[[32]byte][]string{}, wake: make(chan struct{}, 1)}
	for env, ids := range cfg.Tokens {
		s.scopes[sha256.Sum256([]byte(os.Getenv(env)))] = ids
	}
	go func() { log.Fatal(s.work()) }()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /projects/{project}/releases", s.requireToken(s.prepare))
	mux.HandleFunc("GET /projects/{project}/releases/{id}", s.requireToken(s.get))
	srv := http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	log.Fatal(srv.ListenAndServe())
}
