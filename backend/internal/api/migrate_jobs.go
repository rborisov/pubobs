package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/gitcache"
)

// Bulk git → native migration (spec §5.4) as an asynchronous job: one
// background goroutine imports the chosen repos one after another with
// importToNative, so a long history replay or many repos do not run into the
// HTTP write timeout. Jobs live only in memory and a restart loses them; there
// is no shutdown hook, so the goroutine ends with the process. An interrupted
// import leaves its repo on git (the flip is its last step). Its snapshots are
// handled by the persisted repos.import_start_head marker (see
// importToNative): the next import of a repo whose import started at head 0
// discards everything it wrote; a repo that already had snapshots keeps them
// and the partial append, and the next import appends on top.
//
// This does not use the repos.migration_* columns; those track storage
// destination migrations.

const (
	jobStateRunning = "running"
	jobStateDone    = "done"

	jobRepoPending = "pending"
	jobRepoRunning = "running"
	jobRepoDone    = "done"
	jobRepoFailed  = "failed"
	jobRepoSkipped = "skipped"

	// migrateJobsKept bounds the registry to the most recent jobs.
	migrateJobsKept = 20
)

// migrateJobRepoTimeout bounds each repo's import within a job. It is longer
// than the single-repo endpoint's importTimeout because a job is not tied to
// a request and a capped history replay against slow storage can take long.
var migrateJobRepoTimeout = 2 * time.Hour

type migrateJobRepo struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	State                  string `json:"state"`
	Snapshots              int    `json:"snapshots"`
	Files                  int    `json:"files"`
	HistoryCommits         int    `json:"history_commits"`
	CommentFilesNormalized int    `json:"comment_files_normalized"`
	Error                  string `json:"error"`
}

type migrateJob struct {
	ID         string           `json:"job_id"`
	State      string           `json:"state"`
	StartedAt  time.Time        `json:"started_at"`
	FinishedAt *time.Time       `json:"finished_at"`
	Repos      []migrateJobRepo `json:"repos"`
}

// migrateJobRegistry holds the recent jobs. All job fields are read and
// written under mu.
type migrateJobRegistry struct {
	mu      sync.Mutex
	jobs    map[string]*migrateJob
	order   []string // job ids, oldest first
	running string   // id of the running job, "" if none
}

var migrateJobs = &migrateJobRegistry{jobs: map[string]*migrateJob{}}

func (r *migrateJobRegistry) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs = map[string]*migrateJob{}
	r.order = nil
	r.running = ""
}

// start registers job as running, unless another job is running: then it
// returns that job's id and false.
func (r *migrateJobRegistry) start(job *migrateJob) (runningID string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running != "" {
		return r.running, false
	}
	r.running = job.ID
	r.jobs[job.ID] = job
	r.order = append(r.order, job.ID)
	for len(r.order) > migrateJobsKept {
		// The running job is the newest, so the oldest is always finished.
		delete(r.jobs, r.order[0])
		r.order = r.order[1:]
	}
	return "", true
}

// update applies f to job under the lock.
func (r *migrateJobRegistry) update(job *migrateJob, f func(j *migrateJob)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(job)
}

func (r *migrateJobRegistry) finish(job *migrateJob) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	job.State = jobStateDone
	job.FinishedAt = &now
	if r.running == job.ID {
		r.running = ""
	}
}

// get returns a copy of job id, or of the latest job when id is "".
func (r *migrateJobRegistry) get(id string) (migrateJob, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == "" {
		if len(r.order) == 0 {
			return migrateJob{}, false
		}
		id = r.order[len(r.order)-1]
	}
	j, ok := r.jobs[id]
	if !ok {
		return migrateJob{}, false
	}
	cp := *j
	cp.Repos = append([]migrateJobRepo{}, j.Repos...)
	if j.FinishedAt != nil {
		t := *j.FinishedAt
		cp.FinishedAt = &t
	}
	return cp, true
}

// handleAdminStartMigrateJob starts a bulk migration job (instance admin
// only). Body {"repo_ids": [...] (default: every git repo), "history": bool,
// "max_commits": n}. Responds 202 {"job_id"}, or 409 while a job runs.
func handleAdminStartMigrateJob(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAdmin(claims, w) {
			return
		}
		var body struct {
			RepoIDs    []string `json:"repo_ids"`
			History    bool     `json:"history"`
			MaxCommits int      `json:"max_commits"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if body.MaxCommits < 0 {
			writeError(w, http.StatusBadRequest, "max_commits must not be negative")
			return
		}
		ctx := r.Context()
		var repos []migrateJobRepo
		if len(body.RepoIDs) == 0 {
			gitRepos, err := deps.Store.ListReposByBackend(ctx, "git")
			if err != nil {
				writeError(w, http.StatusInternalServerError, "list repos failed")
				return
			}
			for _, rp := range gitRepos {
				repos = append(repos, migrateJobRepo{ID: rp.ID, Name: rp.Name, State: jobRepoPending})
			}
		} else {
			seen := map[string]bool{}
			for _, id := range body.RepoIDs {
				if seen[id] {
					continue
				}
				seen[id] = true
				rp, err := deps.Store.GetRepo(ctx, id)
				if err != nil {
					writeError(w, http.StatusInternalServerError, "repo lookup failed")
					return
				}
				if rp == nil {
					writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown repo id %q", id))
					return
				}
				state := jobRepoPending
				if rp.ContentBackend == contentBackendNative {
					state = jobRepoSkipped
				}
				repos = append(repos, migrateJobRepo{ID: rp.ID, Name: rp.Name, State: state})
			}
		}
		if repos == nil {
			repos = []migrateJobRepo{}
		}
		job := &migrateJob{ID: uuid.NewString(), State: jobStateRunning, StartedAt: time.Now().UTC(), Repos: repos}
		if running, ok := migrateJobs.start(job); !ok {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":  "a migration job is already running",
				"job_id": running,
			})
			return
		}
		opts := ImportOpts{History: body.History, MaxCommits: body.MaxCommits, Actor: claims.UserID}
		log.Printf("[pubobs] migration job %s started by %s: %d repo(s), history=%v", job.ID, claims.UserID, len(repos), body.History)
		go runMigrateJob(deps, job, opts)
		writeJSON(w, http.StatusAccepted, map[string]string{"job_id": job.ID})
	}
}

// runMigrateJob imports the job's pending repos one at a time. A repo's
// failure is recorded and does not stop the others.
func runMigrateJob(deps *Deps, job *migrateJob, opts ImportOpts) {
	defer migrateJobs.finish(job)
	migrateJobs.mu.Lock()
	n := len(job.Repos)
	migrateJobs.mu.Unlock()
	for i := 0; i < n; i++ {
		var id string
		skip := false
		migrateJobs.update(job, func(j *migrateJob) {
			id = j.Repos[i].ID
			if j.Repos[i].State != jobRepoPending {
				skip = true
				return
			}
			j.Repos[i].State = jobRepoRunning
		})
		if skip {
			continue
		}
		res, err := runMigrateJobRepo(deps, id, opts)
		migrateJobs.update(job, func(j *migrateJob) {
			rp := &j.Repos[i]
			switch {
			case err == nil:
				rp.State = jobRepoDone
				rp.Snapshots, rp.Files = res.Snapshots, res.Files
				rp.HistoryCommits, rp.CommentFilesNormalized = res.HistoryCommits, res.CommentFilesNormalized
			case errors.Is(err, errImportNotGit):
				rp.State = jobRepoSkipped // flipped by someone else meanwhile
			default:
				rp.State = jobRepoFailed
				rp.Error = migrateJobErrorMessage(id, err)
			}
		})
	}
	log.Printf("[pubobs] migration job %s finished", job.ID)
}

// runMigrateJobRepo imports one repo with its own timeout, turning a panic
// into an error so one repo cannot take down the job or the server.
func runMigrateJobRepo(deps *Deps, repoID string, opts ImportOpts) (res ImportResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("[pubobs] migration job: import %s panicked: %v", repoID, p)
			res, err = ImportResult{}, fmt.Errorf("internal error during import")
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), migrateJobRepoTimeout)
	defer cancel()
	return importToNative(ctx, deps, repoID, opts)
}

// migrateJobErrorMessage is the credential-redacted error a job reports for a
// repo. Like writeImportError, it keeps content-store and DB errors (which
// can name bucket or endpoint details) to the server log.
func migrateJobErrorMessage(repoID string, err error) string {
	msg := gitcache.Redact(err.Error())
	switch {
	case errors.Is(err, errImportGit):
		return "import failed: " + msg
	case errors.Is(err, errImportRepoNotFound), errors.Is(err, errImportBadOpts), errors.Is(err, errImportHeadMoved),
		errors.Is(err, errImportLocked), errors.Is(err, errImportUnsupported), errors.Is(err, errImportVerify):
		return msg
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("import timed out after %s", migrateJobRepoTimeout)
	default:
		log.Printf("[pubobs] migration job: import %s failed: %s", repoID, msg)
		return "import failed (details in the server log)"
	}
}

// handleAdminGetMigrateJob returns a job by id, or the latest job (or
// {"state":"idle"}) when the route has no id. Instance admin only.
func handleAdminGetMigrateJob(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAdmin(claims, w) {
			return
		}
		id := chi.URLParam(r, "jobID")
		job, ok := migrateJobs.get(id)
		if !ok {
			if id == "" {
				writeJSON(w, http.StatusOK, map[string]string{"state": "idle"})
				return
			}
			writeError(w, http.StatusNotFound, "migration job not found")
			return
		}
		writeJSON(w, http.StatusOK, job)
	}
}
