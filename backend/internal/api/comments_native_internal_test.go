package api

import (
	"context"
	"testing"

	"github.com/pubobs/backend/internal/model"
	"github.com/stretchr/testify/require"
)

func TestReadCommentsRaw_nilRepoErrorsInsteadOfGitPath(t *testing.T) {
	// No Cache: falling through to the git path would panic.
	_, err := readCommentsRaw(context.Background(), &Deps{}, nil, "r1", "n.md")
	require.Error(t, err)
}

func TestReadCommentsRaw_gitRepoWithoutCacheErrors(t *testing.T) {
	_, err := readCommentsRaw(context.Background(), &Deps{}, &model.Repo{ID: "r1", ContentBackend: contentBackendGit}, "r1", "n.md")
	require.Error(t, err)
}
