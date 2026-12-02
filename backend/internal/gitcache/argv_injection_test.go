package gitcache_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pubobs/backend/internal/gitcache"
	"github.com/stretchr/testify/require"
)

// A remote URL is an operand, never an option: a remote_url such as
// "--upload-pack=<cmd>" must not make git run <cmd> on any network call.
func TestNetworkCalls_remoteURLIsNeverAnOption(t *testing.T) {
	bare := newBareRepo(t)
	seedBareRepo(t, bare)
	g := gitcache.NewGitRunner()

	pwned := filepath.Join(t.TempDir(), "pwned")
	evil := "--upload-pack=touch " + pwned + ";"
	evilPush := "--receive-pack=touch " + pwned + ";"

	clone := t.TempDir()
	require.NoError(t, g.Clone(clone, bare, "", "main"))

	calls := map[string]func() error{
		"Clone":     func() error { return g.Clone(filepath.Join(t.TempDir(), "c"), evil, "", "main") },
		"CloneFull": func() error { return g.CloneFull(filepath.Join(t.TempDir(), "c"), evil, "", "main") },
		"LsRemote":  func() error { return g.LsRemote(evil, "") },
		"RemoteBranchHead": func() error {
			_, err := g.RemoteBranchHead(evil, "", "main")
			return err
		},
		"FetchReset":  func() error { return g.FetchReset(clone, evil, "", bare) },
		"PushDryRun":  func() error { return g.PushDryRun(clone, evilPush, "", "main") },
		"FetchReset2": func() error { return g.FetchReset(clone, evil, "", "main") },
	}
	for name, call := range calls {
		err := call()
		require.Error(t, err, name)
		_, statErr := os.Stat(pwned)
		require.True(t, os.IsNotExist(statErr), "%s: remote_url was run as a git option (%s exists)", name, pwned)
	}
}
