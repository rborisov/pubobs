package storageresolver

import "github.com/pubobs/backend/internal/renderstore"

// ContentPlainForDestination exposes the un-encrypted content store of a
// destination (or the local set when destID is nil) to tests.
func ContentPlainForDestination(r *Resolver, destID *string) renderstore.RenderStore {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if destID == nil {
		return r.local.contentPlain
	}
	return r.byID[*destID].contentPlain
}

// DropDestinationForTest removes destID from the resolver's map, as if it
// had failed to build or been removed without a Rebuild.
func DropDestinationForTest(r *Resolver, destID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.byID, destID)
}
