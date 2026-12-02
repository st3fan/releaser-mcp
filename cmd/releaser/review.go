package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed views/*
var reviewFiles embed.FS

var reviewTemplates = template.Must(template.New("review").Funcs(template.FuncMap{
	"short": func(s string) string {
		if len(s) > 7 {
			return s[:7]
		}
		return s
	},
	"state": func(s string) string { return strings.ReplaceAll(s, "_", " ") },
	"active": func(s string) bool {
		return s == "pending_confirmation" || s == "queued" || s == "building" || s == "publishing"
	},
	"imageName": func(s string) string { name, _, _ := strings.Cut(path.Base(s), ":"); return name },
}).ParseFS(reviewFiles, "views/review.html"))

type reviewCard struct {
	release
	Repository, Registry, URL string
	Web                       bool
}

func (s *service) reviewCard(ctx context.Context, job release, web bool) (reviewCard, error) {
	var plan []byte
	if err := s.db.QueryRowContext(ctx, "SELECT plan FROM releases WHERE project=? AND id=?", job.Project, job.ID).Scan(&plan); err != nil {
		return reviewCard{}, storageError
	}
	var p project
	if err := json.Unmarshal(plan, &p); err != nil {
		return reviewCard{}, storageError
	}
	if len(job.Images) == 0 {
		job.planImages(p)
		if len(job.Images) == 1 {
			job.Images[0].Digest = job.Digest
		}
	}
	if job.Branch == "" {
		job.Branch = p.Branch
	}
	// Show a repository label without exposing credentials, query strings, or filesystem paths.
	repo := job.Project
	if u, err := url.Parse(p.Repository); err == nil {
		if u.Host != "" {
			repo = u.Hostname() + "/" + strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/")
		} else if u.Scheme == "" && !strings.Contains(p.Repository, "@") {
			repo = path.Base(u.Path)
		}
	}
	registry, _, _ := strings.Cut(p.Registry, "/")
	return reviewCard{release: job, Repository: repo, Registry: registry, URL: "/ui/" + job.Project + "/" + job.ID, Web: web}, nil
}

const reviewURI = "ui://releaser/review-v1.html"
const reviewMIME = "text/html;profile=mcp-app"

func registerReview(server *mcp.Server) {
	css, _ := reviewFiles.ReadFile("views/review.css")
	js, _ := reviewFiles.ReadFile("views/widget.min.js")
	html := "<!doctype html><html lang=en><meta charset=utf-8><meta name=viewport content='width=device-width,initial-scale=1'><title>Release Controller</title><style>" + string(css) + "</style><main><div id=view>Loading release…</div><p id=notice role=alert></p></main><script>" + strings.ReplaceAll(string(js), "</script", "<\\/script") + "</script></html>"
	server.AddResource(&mcp.Resource{URI: reviewURI, Name: "Release review", MIMEType: reviewMIME}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: reviewURI, MIMEType: reviewMIME, Text: html}}}, nil
	})
}

func (s *service) reviewResult(ctx context.Context, result any) (*mcp.CallToolResult, error) {
	var job release
	switch data := result.(type) {
	case *release:
		job = *data
	case json.RawMessage:
		if err := json.Unmarshal(data, &job); err != nil {
			return nil, storageError
		}
	default:
		return nil, storageError
	}
	card, err := s.reviewCard(ctx, job, false)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err = reviewTemplates.ExecuteTemplate(&buf, "review", card); err != nil {
		return nil, storageError
	}
	return &mcp.CallToolResult{Meta: mcp.Meta{"reviewHtml": buf.String()}}, nil
}

type webProject struct {
	ID      string
	Latest  *release
	History []release
}
type reviewPage struct {
	Projects []webProject
	Review   *reviewCard
}

func (s *service) webRoutes(mux *http.ServeMux) {
	for _, asset := range []string{"review.css", "htmx.min.js"} {
		mux.HandleFunc("GET /ui/"+asset, func(w http.ResponseWriter, r *http.Request) { http.ServeFileFS(w, r, reviewFiles, "views/"+asset) })
	}
	protection := http.NewCrossOriginProtection()
	handle := func(pattern string, handler http.HandlerFunc) {
		mux.Handle(pattern, protection.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
			if _, password, ok := r.BasicAuth(); ok {
				r.Header.Set("Authorization", "Bearer "+password)
			}
			ids := s.allowedProjects(r.Header)
			if len(ids) == 0 || (r.PathValue("project") != "" && !slices.Contains(ids, r.PathValue("project"))) {
				w.Header().Set("WWW-Authenticate", `Basic realm="Release Controller", charset="UTF-8"`)
				http.Error(w, "A project API token is required.", 401)
				return
			}
			handler(w, r)
		})))
	}
	handle("GET /{$}", s.webHome)
	handle("GET /ui/{project}/{id}", s.webReview)
	handle("POST /ui/{project}/prepare", s.webPrepare)
	for action, next := range map[string]string{"confirm": "queued", "cancel": "cancelled"} {
		handle("POST /ui/{project}/{id}/"+action, func(w http.ResponseWriter, r *http.Request) {
			project, id := r.PathValue("project"), r.PathValue("id")
			if _, err := s.transition(r.Context(), project, id, next); err != nil {
				webError(w, err)
				return
			}
			http.Redirect(w, r, "/ui/"+project+"/"+id, http.StatusSeeOther)
		})
	}
}

func webError(w http.ResponseWriter, err error) {
	var op *operationError
	if !errors.As(err, &op) {
		op = storageError
	}
	http.Error(w, op.message, op.status)
}

func webRender(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := reviewTemplates.ExecuteTemplate(&buf, name, data); err != nil {
		webError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	buf.WriteTo(w)
}

func (s *service) webHome(w http.ResponseWriter, r *http.Request) {
	page := reviewPage{}
	for _, id := range s.allowedProjects(r.Header) {
		rows, err := s.releaseHistory(r.Context(), id)
		if err != nil {
			webError(w, err)
			return
		}
		project := webProject{ID: id}
		for _, row := range rows {
			var job release
			if err := json.Unmarshal(row, &job); err != nil {
				webError(w, err)
				return
			}
			if job.Status == "completed" && (project.Latest == nil || (job.Finished != nil && (project.Latest.Finished == nil || job.Finished.After(*project.Latest.Finished)))) {
				project.Latest = &job
			}
			project.History = append(project.History, job)
		}
		page.Projects = append(page.Projects, project)
	}
	webRender(w, "page", page)
}

func (s *service) webReview(w http.ResponseWriter, r *http.Request) {
	row, err := s.getRelease(r.Context(), r.PathValue("project"), r.PathValue("id"))
	if err != nil {
		webError(w, err)
		return
	}
	var job release
	if err = json.Unmarshal(row, &job); err != nil {
		webError(w, err)
		return
	}
	card, err := s.reviewCard(r.Context(), job, true)
	if err != nil {
		webError(w, err)
		return
	}
	if r.Header.Get("HX-Request") == "true" {
		if job.Status == "pending_confirmation" && r.URL.Query().Get("status") == job.Status {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		webRender(w, "review", card)
		return
	}
	webRender(w, "page", reviewPage{Review: &card})
}

func (s *service) webPrepare(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid release form", 400)
		return
	}
	job, err := s.prepareRelease(r.Context(), r.PathValue("project"), prepareArgs{Ref: r.PostForm.Get("ref"), Version: r.PostForm.Get("version")})
	if err != nil {
		webError(w, err)
		return
	}
	http.Redirect(w, r, "/ui/"+job.Project+"/"+job.ID, http.StatusSeeOther)
}
