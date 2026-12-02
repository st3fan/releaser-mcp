package main

import (
	"context"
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
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/mod/semver"
	_ "modernc.org/sqlite"
)

type releaseImage struct {
	Destination   string `json:"destination"`
	Dockerfile    string `json:"dockerfile"`
	Context       string `json:"context"`
	Digest        string `json:"digest,omitempty"`
	BuildMillis   *int64 `json:"build_ms,omitempty"`
	PublishMillis *int64 `json:"publish_ms,omitempty"`
}

type release struct {
	PreviousTag string         `json:"previous_tag,omitempty"`
	Images      []releaseImage `json:"images,omitempty"`
	Ref         string         `json:"ref,omitempty"`
	Branch      string         `json:"branch,omitempty"`

	ID       string     `json:"id"`
	Project  string     `json:"project"`
	Commit   string     `json:"commit"`
	Version  string     `json:"version"`
	Tag      string     `json:"tag"`
	Image    string     `json:"image,omitempty"`
	Status   string     `json:"status"`
	Digest   string     `json:"digest,omitempty"`
	Error    string     `json:"error,omitempty"`
	Created  time.Time  `json:"created_at"`
	Started  *time.Time `json:"started_at,omitempty"`
	Finished *time.Time `json:"finished_at,omitempty"`
}

type service struct {
	buildConcurrency int
	registry         registryCredentials
	db               *sql.DB
	projects         map[string]project
	scopes           map[[32]byte][]string
	wake             chan struct{}
}

func (s *service) allowedProjects(headers http.Header) []string {
	token, ok := strings.CutPrefix(headers.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil
	}
	key := sha256.Sum256([]byte(token))
	for hash, projects := range s.scopes {
		if subtle.ConstantTimeCompare(hash[:], key[:]) == 1 {
			return projects
		}
	}
	return nil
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
		allowed := s.allowedProjects(r.Header)
		if len(allowed) == 0 || (id != "" && !slices.Contains(allowed, id)) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "authorized project token required", 401)
			return
		}
		next(w, r)
	}
}

func (s *service) get(w http.ResponseWriter, r *http.Request) {
	data, err := s.getRelease(r.Context(), r.PathValue("project"), r.PathValue("id"))
	writeResult(w, 200, data, err)
}

type prepareArgs struct {
	Ref     string `json:"ref" jsonschema:"Remote default branch HEAD or a full commit SHA."`
	Version string `json:"version" jsonschema:"A new Docker-compatible semantic version."`
	Confirm *bool  `json:"confirm,omitempty" jsonschema:"Defaults to true. Set false only to queue unattended publication immediately."`
}

func (s *service) prepare(w http.ResponseWriter, r *http.Request) {
	var req prepareArgs
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid release request", 400)
		return
	}
	id := r.PathValue("project")
	job, err := s.prepareRelease(r.Context(), id, req)
	if err != nil {
		writeResult(w, 0, nil, err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/projects/%s/releases/%s", id, job.ID))
	log.Printf("release prepared id=%q project=%q tag=%q status=%q", job.ID, job.Project, job.Tag, job.Status)
	if job.Status == "queued" {
		respond(w, 202, job)
		return
	}
	respond(w, 201, job)
}

func (s *service) prepareRelease(ctx context.Context, id string, req prepareArgs) (*release, error) {
	if !validVersion(req.Version) || (req.Ref != "HEAD" && !sha.MatchString(req.Ref)) {
		return nil, &operationError{400, "expected ref (HEAD or full commit), Docker-compatible semantic version"}
	}
	p := s.projects[id]
	if err := p.checkGitHubPAT(); err != nil {
		return nil, &operationError{503, err.Error()}
	}
	commit := req.Ref
	if commit == "HEAD" {
		out, err := p.remoteGit("", "ls-remote", "--exit-code", "--heads", p.Repository, "refs/heads/"+p.Branch)
		fields := strings.Fields(out)
		if err != nil || len(fields) != 2 || !sha.MatchString(fields[0]) {
			return nil, &operationError{502, "could not resolve configured branch"}
		}
		commit = fields[0]
	} else {
		// An explicit SHA may name an unavailable object or a tag object rather than a commit.
		dir, err := os.MkdirTemp("", "verify-commit-*")
		if err != nil {
			return nil, &operationError{503, "could not allocate workspace"}
		}
		defer os.RemoveAll(dir)
		if err := p.fetchCommit(dir, commit); err != nil {
			return nil, &operationError{422, err.Error()}
		}
	}
	job := release{ID: uuid.NewString(), Project: id, Commit: commit, Ref: req.Ref, Branch: p.Branch, Version: req.Version, Tag: "v" + req.Version, Created: time.Now().UTC(), Status: "pending_confirmation"}
	job.planImages(p)
	if req.Confirm != nil && !*req.Confirm {
		job.Status = "queued"
	}
	var reserved bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM releases WHERE project=? AND version=?)", id, job.Version).Scan(&reserved); err != nil {
		return nil, storageError
	}
	if reserved {
		return nil, &operationError{409, "release version already exists"}
	}
	if err := s.checkDestinations(&job, p); err != nil {
		status := 502
		if errors.Is(err, errConflict) {
			status = 409
		}
		return nil, &operationError{status, err.Error()}
	}
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT json_extract(result,'$.tag') FROM releases WHERE project=? AND status='completed' ORDER BY julianday(json_extract(result,'$.finished_at')) DESC,rowid DESC LIMIT 1),'')`, id).Scan(&job.PreviousTag)
	if err != nil {
		return nil, storageError
	}
	data, _ := json.Marshal(job)
	plan, _ := json.Marshal(p)
	result, err := s.db.ExecContext(ctx, "INSERT INTO releases(id,project,version,result,plan,status) VALUES(?,?,?,?,?,?) ON CONFLICT(project,version) DO NOTHING", job.ID, id, req.Version, data, plan, job.Status)
	if err != nil {
		return nil, storageError
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return nil, &operationError{409, "release version already exists"}
	}
	log.Printf("release prepared id=%q project=%q tag=%q status=%q", job.ID, job.Project, job.Tag, job.Status)
	if job.Status == "queued" {
		s.notifyWorker()
	}
	return &job, nil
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
		err := s.db.QueryRow(`UPDATE releases SET status='building',
 result=json_set(CAST(result AS TEXT),'$.status','building','$.started_at',?)
 WHERE rowid=(SELECT rowid FROM releases WHERE status='queued' ORDER BY rowid LIMIT 1)
 RETURNING result,plan`, time.Now().UTC().Format(time.RFC3339Nano)).Scan(&data, &plan)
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
		// Jobs queued by the original single-image controller have no image array.
		if len(job.Images) == 0 {
			job.planImages(p)
		}
		// Resolve credentials from the current trusted configuration, bound to the stored repository.
		if current, ok := s.projects[job.Project]; ok && current.Repository == p.Repository && current.GitHubPAT != nil {
			p.GitHubPAT = current.GitHubPAT
		}
		log.Printf("release building id=%q project=%q tag=%q commit=%q", job.ID, job.Project, job.Tag, job.Commit)
		err = s.execute(&job, p)
		end := time.Now().UTC()
		job.Finished = &end
		job.Status = "completed"
		if err != nil {
			job.Status = "failed"
			job.Error = err.Error()
			log.Printf("release failed id=%q project=%q tag=%q commit=%q error=%q", job.ID, job.Project, job.Tag, job.Commit, job.Error)
		}
		if err = s.save(job); err != nil {
			return err
		}
		if job.Status == "completed" {
			log.Printf("release completed id=%q project=%q tag=%q", job.ID, job.Project, job.Tag)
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
	s := service{buildConcurrency: cfg.BuildConcurrency, registry: registry, db: db, projects: projects, scopes: map[[32]byte][]string{}, wake: make(chan struct{}, 1)}
	for env, ids := range cfg.Tokens {
		s.scopes[sha256.Sum256([]byte(os.Getenv(env)))] = ids
	}
	go func() { log.Fatal(s.work()) }()
	mux := http.NewServeMux()
	s.webRoutes(mux)
	mux.HandleFunc("POST /projects/{project}/releases", s.requireToken(s.prepare))
	mux.HandleFunc("GET /projects/{project}/releases/{id}", s.requireToken(s.get))
	mux.HandleFunc("GET /projects", s.requireToken(s.listProjects))
	mux.HandleFunc("GET /projects/{project}/releases", s.requireToken(s.history))
	mux.HandleFunc("GET /projects/{project}/releases/latest", s.requireToken(s.latest))
	mux.HandleFunc("POST /projects/{project}/releases/{id}/confirm", s.requireToken(s.confirm))
	mux.HandleFunc("POST /projects/{project}/releases/{id}/cancel", s.requireToken(s.cancel))
	mux.Handle("/mcp", s.mcpHandler(os.Getenv("MCP_PUBLIC_HOST"), os.Getenv("MCP_BEARER_TOKEN")))
	srv := http.Server{Addr: cfg.Listen, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		log.Printf("http request method=%q route=%q", r.Method, pattern)
		mux.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	log.Printf("controller starting listen=%q projects=%d", cfg.Listen, len(projects))
	log.Fatal(srv.ListenAndServe())
}
