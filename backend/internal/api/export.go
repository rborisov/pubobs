package api

import (
	"net/http"
	"strconv"
)

// firstWriteTracker records whether any byte reached the client, so an
// Export error can still become a clean HTTP error if nothing was sent.
type firstWriteTracker struct {
	w       http.ResponseWriter
	written bool
}

func (t *firstWriteTracker) Write(p []byte) (int, error) {
	t.written = true
	return t.w.Write(p)
}

// handleExportZip streams a native repo's snapshot (?seq=, default head) as
// a zip. Reader role.
func handleExportZip(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repoID, cs, ok := nativeRepo(deps, w, r, "reader")
		if !ok {
			return
		}
		var seq int64
		if v := r.URL.Query().Get("seq"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				writeError(w, http.StatusBadRequest, "invalid seq")
				return
			}
			seq = n
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+repoID+`.zip"`)
		tw := &firstWriteTracker{w: w}
		if err := cs.Export(r.Context(), repoID, seq, tw); err != nil && !tw.written {
			w.Header().Del("Content-Disposition")
			writeContentError(w, err)
		}
	}
}
