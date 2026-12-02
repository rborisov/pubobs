package api

import (
	"context"

	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/config"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/pubobs/backend/internal/storageresolver"
	"github.com/pubobs/backend/internal/store"
)

// Deps holds all shared dependencies injected into API handlers.
type Deps struct {
	Store         *store.Store
	Cache         *gitcache.Cache
	Auth          *auth.SessionStore
	OIDCProviders []*auth.NamedProvider
	Config        *config.Config
	Resolver      *storageresolver.Resolver
	// Content returns the snapshot content store for a repo. Building a
	// Store per call is cheap: its commit locks are package-global. Nil in
	// tests that do not exercise content storage.
	Content func(ctx context.Context, repoID string) (*contentstore.Store, error)
	// Update is nil in most existing tests (they construct Deps directly
	// without it); router.go and update.go guard every access accordingly.
	Update *UpdateManager
}

// oidcProvider returns the named provider by ID, or nil if not found.
func (d *Deps) oidcProvider(id string) *auth.NamedProvider {
	for _, p := range d.OIDCProviders {
		if p.ID == id {
			return p
		}
	}
	return nil
}
