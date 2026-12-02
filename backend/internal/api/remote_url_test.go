package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

var badRemoteURLs = []string{
	"--upload-pack=touch /tmp/pwned;",
	"-c",
	"ext::sh -c touch% /tmp/pwned",
	"fd::17",
	"foo::bar/baz",
	"https://x/r.git --upload-pack=x",
	"https://x/r\n.git",
	"https://x/\x00r.git",
	"https://x/\tr.git",
}

func TestAdminCreateRepo_rejectsUnsafeRemoteURL(t *testing.T) {
	deps := newTestDeps(t)
	deps.Store.UpsertUser(context.Background(), "admin1", "admin@x.com", "Admin")
	for _, u := range badRemoteURLs {
		body, _ := json.Marshal(map[string]string{"name": "R", "remote_url": u})
		rr := adminDo(t, deps, "POST", "/api/admin/repos", string(body))
		require.Equal(t, http.StatusBadRequest, rr.Code, "%q: %s", u, rr.Body.String())
	}
	repos, err := deps.Store.ListRepos(context.Background())
	require.NoError(t, err)
	require.Empty(t, repos)

	for _, u := range []string{"https://x/r.git", "git@github.com:o/r.git", "https://[::1]:3000/r.git", "/srv/git/r.git"} {
		body, _ := json.Marshal(map[string]string{"name": "R", "remote_url": u})
		rr := adminDo(t, deps, "POST", "/api/admin/repos", string(body))
		require.Equal(t, http.StatusCreated, rr.Code, "%q: %s", u, rr.Body.String())
	}
}

func TestAdminUpdateRepo_rejectsUnsafeRemoteURL(t *testing.T) {
	deps := newTestDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	_, err := deps.Store.CreateRepo(ctx, "g1", "G", "https://x/g.git", "", "main")
	require.NoError(t, err)
	for _, u := range badRemoteURLs {
		body, _ := json.Marshal(map[string]string{"name": "G", "remote_url": u, "default_branch": "main"})
		rr := adminDo(t, deps, "PUT", "/api/admin/repos/g1", string(body))
		require.Equal(t, http.StatusBadRequest, rr.Code, "%q: %s", u, rr.Body.String())
	}
	r, err := deps.Store.GetRepo(ctx, "g1")
	require.NoError(t, err)
	require.Equal(t, "https://x/g.git", r.RemoteURL)
}

// Surrounding whitespace (a pasted trailing newline) is trimmed and the
// trimmed URL stored; embedded whitespace is still rejected.
func TestRemoteURL_surroundingWhitespaceTrimmed(t *testing.T) {
	deps := newTestDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")

	body, _ := json.Marshal(map[string]string{"name": "R", "remote_url": "  https://x/r.git\n"})
	rr := adminDo(t, deps, "POST", "/api/admin/repos", string(body))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var created map[string]string
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))
	r, err := deps.Store.GetRepo(ctx, created["id"])
	require.NoError(t, err)
	require.Equal(t, "https://x/r.git", r.RemoteURL)
	require.Equal(t, "git", r.ContentBackend)

	body, _ = json.Marshal(map[string]string{"name": "R", "remote_url": "\thttps://x/s.git \r\n", "default_branch": "main"})
	rr = adminDo(t, deps, "PUT", "/api/admin/repos/"+created["id"], string(body))
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	r, err = deps.Store.GetRepo(ctx, created["id"])
	require.NoError(t, err)
	require.Equal(t, "https://x/s.git", r.RemoteURL)

	// Whitespace only is an empty remote: a native repo, as before.
	body, _ = json.Marshal(map[string]string{"name": "N", "remote_url": "  \n"})
	rr = adminDo(t, deps, "POST", "/api/admin/repos", string(body))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))
	r, err = deps.Store.GetRepo(ctx, created["id"])
	require.NoError(t, err)
	require.Equal(t, "native", r.ContentBackend)
}
