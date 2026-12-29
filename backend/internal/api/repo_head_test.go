package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/model"
	"github.com/stretchr/testify/require"
)

// The plugin compares head_seq with what it last saw to learn that a project
// changed, without downloading it.
func TestListReposReportsHeadSeq(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	admin := bearerHeader(t, deps, "admin1", "admin@x.com", true)

	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", admin)
		rr := httptest.NewRecorder()
		api.BuildRouter(deps).ServeHTTP(rr, req)
		return rr
	}
	create := func(body string) string {
		rr := call("POST", "/api/admin/repos", body)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		var out struct{ ID string }
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
		return out.ID
	}
	id := create(`{"name":"P"}`)
	heads := func() map[string]*int64 {
		var out []struct {
			ID      string `json:"id"`
			HeadSeq *int64 `json:"head_seq"`
		}
		require.NoError(t, json.Unmarshal(call("GET", "/api/repos", "").Body.Bytes(), &out))
		m := map[string]*int64{}
		for _, r := range out {
			m[r.ID] = r.HeadSeq
		}
		return m
	}

	require.NotNil(t, heads()[id])
	require.EqualValues(t, 0, *heads()[id], "nothing synced yet")

	for _, seq := range []int64{1, 2} {
		require.NoError(t, deps.Store.AppendSnapshot(ctx, model.SnapshotRow{RepoID: id, Seq: seq}))
	}
	require.EqualValues(t, 2, *heads()[id])

	_, err := deps.Store.CreateRepo(ctx, "git1", "G", "https://example.invalid/g.git", "", "main")
	require.NoError(t, err)
	require.Contains(t, heads(), "git1")
	require.Nil(t, heads()["git1"], "no version number for a git-remote project")
}
