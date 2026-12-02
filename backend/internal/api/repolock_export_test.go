package api

// MigratingRepos exposes the package's migration write-lock to api_test.
var MigratingRepos = &migratingRepos

// CommentStripe exposes the comment lock striping to api_test.
func CommentStripe(repoID, path string) any { return commentStripe(repoID, path) }
