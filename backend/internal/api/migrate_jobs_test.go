package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/auth"
	"github.com/stretchr/testify/require"
)

type jobRepoView struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	State                  string `json:"state"`
	Snapshots              int    `json:"snapshots"`
	Files                  int    `json:"files"`
	HistoryCommits         int    `json:"history_commits"`
	CommentFilesNormalized int    `json:"comment_files_normalized"`
	Error                  string `json:"error"`
}

type jobView struct {
	JobID      string        `json:"job_id"`
	State      string        `json:"state"`
	StartedAt  string        `json:"started_at"`
	FinishedAt *string       `json:"finished_at"`
	Repos      []jobRepoView `json:"repos"`
}

// jobsReq calls a bulk-migration endpoint as who ("admin" = instance admin;
// userAdmin sets the global user-admin flag on a non-admin).
func jobsReq(t *testing.T, deps *api.Deps, who string, userAdmin bool, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	switch {
	case who == "admin":
		req.Header.Set("Authorization", bearerHeader(t, deps, "root", "root@x.com", true))
	case userAdmin:
		req.Header.Set("Authorization", bearerHeaderUserAdmin(t, deps, who, who+"@x.com"))
	default:
		req.Header.Set("Authorization", bearerHeader(t, deps, who, who+"@x.com", false))
	}
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	return rr
}

func startJob(t *testing.T, deps *api.Deps, body string) string {
	t.Helper()
	rr := jobsReq(t, deps, "admin", false, "POST", "/api/admin/repos/migrate-native", body)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	var out map[string]string
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	require.NotEmpty(t, out["job_id"])
	return out["job_id"]
}

func getJob(t *testing.T, deps *api.Deps, id string) jobView {
	t.Helper()
	rr := jobsReq(t, deps, "admin", false, "GET", "/api/admin/repos/migrate-native/"+id, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var v jobView
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &v))
	return v
}

func waitJob(t *testing.T, deps *api.Deps, id string) jobView {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		v := getJob(t, deps, id)
		if v.State == "done" {
			return v
		}
		require.True(t, time.Now().Before(deadline), "job %s did not finish: %+v", id, v)
		time.Sleep(20 * time.Millisecond)
	}
}

// newJobsDeps returns deps with git repo g1 (remote bare1, owner u1) and git
// repo g3 (remote bare3), each holding a.md, and an empty job registry.
func newJobsDeps(t *testing.T) *api.Deps {
	t.Helper()
	t.Cleanup(api.ResetMigrateJobs())
	bare1 := newImportBare(t)
	pushToBare(t, bare1, func(w string) {
		writeFiles(t, w, map[string]string{"a.md": "a1", "a-comments.md": commentRecord("X", "1111111111111111111111111111111111111111", "c", cmtTS)})
	})
	bare3 := newImportBare(t)
	pushToBare(t, bare3, func(w string) { writeFiles(t, w, map[string]string{"a.md": "a3", "b.md": "b3"}) })
	deps := newImportDeps(t, bare1)
	_, err := deps.Store.CreateRepo(context.Background(), "g3", "G3", bare3, "", "main")
	require.NoError(t, err)
	return deps
}

func addFailingRepo(t *testing.T, deps *api.Deps, id, remote, secret string) {
	t.Helper()
	enc, err := auth.EncryptCreds(deps.Config.SecretKey, `{"username":"bob","password":"`+secret+`"}`)
	require.NoError(t, err)
	_, err = deps.Store.CreateRepo(context.Background(), id, "Bad "+id, remote, enc, "main")
	require.NoError(t, err)
}

func TestMigrateJobs_runsSequentiallyAndRecordsFailures(t *testing.T) {
	deps := newJobsDeps(t)
	addFailingRepo(t, deps, "g2", filepath.Join(t.TempDir(), "missing.git"), "pw-123")

	maxActive := 0
	defer api.SetImportAfterCommitHook(func(int) {
		n := 0
		for _, id := range []string{"g1", "g2", "g3"} {
			if api.MigratingRepos.IsLocked(id) {
				n++
			}
		}
		if n > maxActive {
			maxActive = n
		}
	})()

	id := startJob(t, deps, `{"repo_ids":["g1","g2","g3"],"history":true,"max_commits":10}`)
	v := waitJob(t, deps, id)
	require.Equal(t, 1, maxActive, "repos migrate one at a time")
	require.NotEmpty(t, v.StartedAt)
	require.NotNil(t, v.FinishedAt)
	require.Len(t, v.Repos, 3)

	require.Equal(t, jobRepoView{ID: "g1", Name: "G", State: "done", Snapshots: 2, Files: 2, HistoryCommits: 1, CommentFilesNormalized: 1}, v.Repos[0])
	require.Equal(t, "g2", v.Repos[1].ID)
	require.Equal(t, "failed", v.Repos[1].State)
	require.NotEmpty(t, v.Repos[1].Error)
	require.Equal(t, jobRepoView{ID: "g3", Name: "G3", State: "done", Snapshots: 1, Files: 2, HistoryCommits: 1}, v.Repos[2])

	require.Equal(t, "native", repoBackend(t, deps, "g1"))
	require.Equal(t, "git", repoBackend(t, deps, "g2"))
	require.Equal(t, int64(0), snapshotHead(t, deps, "g2"))
	require.Equal(t, "native", repoBackend(t, deps, "g3"))

	// The latest job is also served without an id.
	rr := jobsReq(t, deps, "admin", false, "GET", "/api/admin/repos/migrate-native", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var latest jobView
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &latest))
	require.Equal(t, id, latest.JobID)
	require.Equal(t, "done", latest.State)
}

func TestMigrateJobs_instanceAdminOnly(t *testing.T) {
	deps := newJobsDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "u4", "u4@x.com", "RepoAdmin")
	deps.Store.GrantAccess(ctx, "a4", "g1", "user", "u4", "admin")

	for _, c := range []struct {
		who       string
		userAdmin bool
	}{{"u4", true}, {"u4", false}, {"u2", false}, {"u1", false}} {
		rr := jobsReq(t, deps, c.who, c.userAdmin, "POST", "/api/admin/repos/migrate-native", `{"repo_ids":["g1"]}`)
		require.Equal(t, http.StatusForbidden, rr.Code, "%+v: %s", c, rr.Body.String())
		rr = jobsReq(t, deps, c.who, c.userAdmin, "GET", "/api/admin/repos/migrate-native", "")
		require.Equal(t, http.StatusForbidden, rr.Code, "%+v", c)
		rr = jobsReq(t, deps, c.who, c.userAdmin, "GET", "/api/admin/repos/migrate-native/x", "")
		require.Equal(t, http.StatusForbidden, rr.Code, "%+v", c)
	}
	require.Equal(t, "git", repoBackend(t, deps, "g1"))
}

func TestMigrateJobs_secondJobConflicts409(t *testing.T) {
	deps := newJobsDeps(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	defer api.SetImportAfterCommitHook(func(int) {
		entered <- struct{}{}
		<-release
	})()

	id := startJob(t, deps, `{"repo_ids":["g1"]}`)
	<-entered
	require.Equal(t, "running", getJob(t, deps, id).State)
	require.Equal(t, "running", getJob(t, deps, id).Repos[0].State)

	rr := jobsReq(t, deps, "admin", false, "POST", "/api/admin/repos/migrate-native", `{"repo_ids":["g3"]}`)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), id)

	close(release)
	v := waitJob(t, deps, id)
	require.Equal(t, "done", v.Repos[0].State)
	require.Equal(t, "git", repoBackend(t, deps, "g3"), "the refused job never ran")

	// Once done, a new job may start.
	waitJob(t, deps, startJob(t, deps, `{"repo_ids":["g3"]}`))
	require.Equal(t, "native", repoBackend(t, deps, "g3"))
}

func TestMigrateJobs_defaultsToAllGitRepos_skipsNative(t *testing.T) {
	deps := newJobsDeps(t)
	ctx := context.Background()
	_, err := deps.Store.CreateRepo(ctx, "n1", "Native", "", "", "main")
	require.NoError(t, err)
	require.NoError(t, deps.Store.SetContentBackend(ctx, "n1", "native"))

	v := waitJob(t, deps, startJob(t, deps, `{}`))
	ids := map[string]string{}
	for _, r := range v.Repos {
		ids[r.ID] = r.State
	}
	require.Equal(t, map[string]string{"g1": "done", "g3": "done"}, ids)
	require.Equal(t, "native", repoBackend(t, deps, "g1"))
	require.Equal(t, "native", repoBackend(t, deps, "g3"))

	// Named native repos (now all three) are skipped, not failed.
	v = waitJob(t, deps, startJob(t, deps, `{"repo_ids":["n1","g1"]}`))
	require.Len(t, v.Repos, 2)
	for _, r := range v.Repos {
		require.Equal(t, "skipped", r.State, r.ID)
		require.Empty(t, r.Error)
	}
	require.Equal(t, int64(0), snapshotHead(t, deps, "n1"))
}

func TestMigrateJobs_unknownRepoID400(t *testing.T) {
	deps := newJobsDeps(t)
	rr := jobsReq(t, deps, "admin", false, "POST", "/api/admin/repos/migrate-native", `{"repo_ids":["g1","nope-42"]}`)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "nope-42")
	for _, body := range []string{`{"history":true,"max_commits":-1}`, `{"max_commits":"x"}`, `{"repo_ids":"g1"}`, `not json`} {
		rr := jobsReq(t, deps, "admin", false, "POST", "/api/admin/repos/migrate-native", body)
		require.Equal(t, http.StatusBadRequest, rr.Code, body+": "+rr.Body.String())
	}
	rr = jobsReq(t, deps, "admin", false, "GET", "/api/admin/repos/migrate-native", "")
	require.JSONEq(t, `{"state":"idle"}`, rr.Body.String(), "no job was started")
	require.Equal(t, "git", repoBackend(t, deps, "g1"))
}

func TestMigrateJobs_errorsAreRedacted(t *testing.T) {
	deps := newJobsDeps(t)
	const secret = "s3cr3tPW-jobs"
	addFailingRepo(t, deps, "g2", "http://127.0.0.1:1/r.git", secret)
	addFailingRepo(t, deps, "g4", "http://bob:"+secret+"@127.0.0.1:1/r.git", secret)

	v := waitJob(t, deps, startJob(t, deps, `{"repo_ids":["g2","g4"]}`))
	rr := jobsReq(t, deps, "admin", false, "GET", "/api/admin/repos/migrate-native/"+v.JobID, "")
	require.NotContains(t, rr.Body.String(), secret)
	for _, r := range v.Repos {
		require.Equal(t, "failed", r.State, r.ID)
		require.NotEmpty(t, r.Error, r.ID)
		require.NotContains(t, r.Error, secret, r.ID)
	}
}

func TestMigrateJobs_unknownJob404(t *testing.T) {
	deps := newJobsDeps(t)
	rr := jobsReq(t, deps, "admin", false, "GET", "/api/admin/repos/migrate-native", "")
	require.Equal(t, http.StatusOK, rr.Code)
	require.JSONEq(t, `{"state":"idle"}`, rr.Body.String())
	rr = jobsReq(t, deps, "admin", false, "GET", "/api/admin/repos/migrate-native/does-not-exist", "")
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
}

func TestMigrateJobs_registryBounded(t *testing.T) {
	deps := newJobsDeps(t)
	ctx := context.Background()
	// No git repos left: every job finishes at once.
	for _, id := range []string{"g1", "g3"} {
		require.NoError(t, deps.Store.SetContentBackend(ctx, id, "native"))
	}
	var ids []string
	for i := 0; i < 25; i++ {
		id := startJob(t, deps, `{}`)
		waitJob(t, deps, id)
		ids = append(ids, id)
	}
	for i, id := range ids {
		rr := jobsReq(t, deps, "admin", false, "GET", "/api/admin/repos/migrate-native/"+id, "")
		want := http.StatusOK
		if i < 5 {
			want = http.StatusNotFound
		}
		require.Equal(t, want, rr.Code, fmt.Sprintf("job %d", i))
	}
	rr := jobsReq(t, deps, "admin", false, "GET", "/api/admin/repos/migrate-native", "")
	require.Contains(t, rr.Body.String(), ids[24])
}
