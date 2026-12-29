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

func TestDefaultStorage(t *testing.T) {
	deps := newTestDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	deps.Store.UpsertUser(ctx, "ua1", "ua@x.com", "UA")
	require.NoError(t, deps.Store.CreateStorageDestination(ctx, &model.StorageDestination{
		ID: "d1", Name: "S3", S3Endpoint: "127.0.0.1:1", S3Bucket: "b", S3Region: "us-east-1",
	}))
	deps.Resolver = newTestResolver(t, deps)
	admin := bearerHeader(t, deps, "admin1", "admin@x.com", true)
	userAdmin := bearerHeaderUserAdmin(t, deps, "ua1", "ua@x.com")

	call := func(auth, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		rr := httptest.NewRecorder()
		api.BuildRouter(deps).ServeHTTP(rr, req)
		return rr
	}
	setDefault := func(auth, body string) int {
		return call(auth, "PUT", "/api/admin/storage-default", body).Code
	}
	createdOn := func(auth string) *string {
		rr := call(auth, "POST", "/api/admin/repos", `{"name":"P"}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		var out struct{ ID string }
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
		repo, err := deps.Store.GetRepo(ctx, out.ID)
		require.NoError(t, err)
		return repo.StorageDestinationID
	}
	flags := func() []bool {
		var out []struct {
			IsDefault bool `json:"is_default"`
		}
		require.NoError(t, json.Unmarshal(call(admin, "GET", "/api/admin/storage-destinations", "").Body.Bytes(), &out))
		var f []bool
		for _, d := range out {
			f = append(f, d.IsDefault)
		}
		return f
	}

	require.Nil(t, createdOn(admin), "local until a default is chosen")

	require.Equal(t, http.StatusForbidden, setDefault(userAdmin, `{"storage_destination_id":"d1"}`))
	require.Equal(t, http.StatusNoContent, setDefault(admin, `{"storage_destination_id":"d1"}`))
	require.Equal(t, http.StatusNotFound, setDefault(admin, `{"storage_destination_id":"nope"}`))
	require.Equal(t, []bool{true}, flags(), "an unknown id must not clear the default")
	for _, auth := range []string{admin, userAdmin} {
		got := createdOn(auth)
		require.NotNil(t, got)
		require.Equal(t, "d1", *got)
	}

	// Editing the destination keeps it the default.
	d, err := deps.Store.GetStorageDestination(ctx, "d1")
	require.NoError(t, err)
	d.Name = "Renamed"
	require.NoError(t, deps.Store.UpdateStorageDestination(ctx, d))
	require.Equal(t, []bool{true}, flags())

	// Deleting it would silently send new projects back to local disk.
	require.NoError(t, deps.Store.CreateStorageDestination(ctx, &model.StorageDestination{ID: "d2", Name: "Z"}))
	require.Equal(t, http.StatusNoContent, setDefault(admin, `{"storage_destination_id":"d2"}`))
	rr := call(admin, "DELETE", "/api/admin/storage-destinations/d2", "")
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "default")

	require.Equal(t, http.StatusNoContent, setDefault(admin, `{"storage_destination_id":null}`))
	require.Nil(t, createdOn(admin))
	require.Equal(t, []bool{false, false}, flags())
}
