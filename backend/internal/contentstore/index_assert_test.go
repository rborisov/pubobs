package contentstore_test

import (
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/store"
)

// *store.Store is the production SnapshotIndex.
var _ contentstore.SnapshotIndex = (*store.Store)(nil)
