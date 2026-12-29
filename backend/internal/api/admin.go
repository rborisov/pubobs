package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/model"
)

func requireAdmin(claims *auth.AccessClaims, w http.ResponseWriter) bool {
	if !claims.IsAdmin {
		writeError(w, http.StatusForbidden, "instance admin required")
		return false
	}
	return true
}

// validateRemoteURL rejects a remote_url git could take for something other
// than a repository location: an option ("-..."; the runner also passes "--"
// before it), a transport-helper address ("ext::<command>", "fd::<n>": any
// "::" before the first "/"), or one containing whitespace or control
// characters. "" (a native repo) is valid. Callers trim surrounding
// whitespace first; only embedded whitespace is rejected here.
func validateRemoteURL(u string) error {
	if u == "" {
		return nil
	}
	if strings.HasPrefix(u, "-") {
		return errors.New("remote_url must not start with '-'")
	}
	for _, c := range u {
		if unicode.IsSpace(c) || unicode.IsControl(c) {
			return errors.New("remote_url must not contain whitespace or control characters")
		}
	}
	head := u
	if i := strings.Index(u, "/"); i >= 0 {
		head = u[:i]
	}
	if strings.Contains(head, "::") {
		return errors.New("remote_url must not use a git transport helper (\"<transport>::<address>\")")
	}
	return nil
}

func handleAdminHealth(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAdmin(claims, w) {
			return
		}
		h, err := deps.Store.GetHealth(r.Context())
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"disk_status": "ok", "disk_free_pct": 100})
			return
		}
		writeJSON(w, http.StatusOK, h)
	}
}

func handleAdminCreateRepo(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAnyAdmin(claims, w) {
			return
		}
		var body struct {
			Name          string `json:"name"`
			RemoteURL     string `json:"remote_url"`
			Username      string `json:"username"`
			Password      string `json:"password"`
			DefaultBranch string `json:"default_branch"`
		}
		if err := readJSON(r, &body); err != nil || body.Name == "" {
			writeError(w, http.StatusBadRequest, "name is required")
			return
		}
		// Surrounding whitespace (a pasted trailing newline) is dropped
		// before validating, and the trimmed URL is what is stored.
		body.RemoteURL = strings.TrimSpace(body.RemoteURL)
		// An empty remote_url creates a native repo: no credentials, no clone,
		// no import; content lives in the snapshot content store.
		native := body.RemoteURL == ""
		if err := validateRemoteURL(body.RemoteURL); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if body.DefaultBranch == "" {
			body.DefaultBranch = "main"
		}
		encCreds := ""
		if !native {
			credJSON, _ := json.Marshal(map[string]string{"username": body.Username, "password": body.Password})
			var err error
			encCreds, err = auth.EncryptCreds(deps.Config.SecretKey, string(credJSON))
			if err != nil {
				writeError(w, http.StatusInternalServerError, "encrypt creds failed")
				return
			}
		}
		backend := contentBackendGit
		if native {
			backend = contentBackendNative
		}
		// One INSERT: a crash can never leave a git repo with no remote.
		repo, err := deps.Store.CreateRepoWithBackend(r.Context(), uuid.NewString(), body.Name, body.RemoteURL, encCreds, body.DefaultBranch, backend)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "create repo failed")
			return
		}
		if err := deps.Store.SetRepoOwner(r.Context(), repo.ID, claims.UserID); err != nil {
			log.Printf("[pubobs] set repo owner on create %s: %v", repo.ID, err)
		}
		if !claims.IsAdmin {
			if err := deps.Store.GrantAccess(r.Context(), uuid.NewString(), repo.ID, "user", claims.UserID, "admin"); err != nil {
				log.Printf("[pubobs] auto-grant admin on repo %s for user %s failed: %v", repo.ID, claims.UserID, err)
			}
		}
		if native {
			writeJSON(w, http.StatusCreated, map[string]string{"id": repo.ID, "name": repo.Name})
			return
		}
		userID := claims.UserID
		go func() {
			n, err := importRepoFromGit(context.Background(), deps, repo.ID, userID)
			if err != nil {
				log.Printf("[pubobs] background import for %s failed: %v", repo.ID, err)
			} else if n > 0 {
				log.Printf("[pubobs] imported %d note(s) from existing repo %s", n, repo.ID)
			}
		}()
		writeJSON(w, http.StatusCreated, map[string]string{"id": repo.ID, "name": repo.Name})
	}
}

func handleAdminImportRepo(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		id := chi.URLParam(r, "id")
		if !requireRepoManage(r.Context(), deps, claims, id, w) {
			return
		}
		// Writes git state: in flight against an import, routed by the
		// row re-read after Begin.
		_, end, ok := beginGitRepoWrite(w, r, deps, id)
		if !ok {
			return
		}
		defer end()
		n, err := importRepoFromGit(r.Context(), deps, id, claims.UserID)
		if err != nil {
			writeError(w, http.StatusBadGateway, "import failed: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]int{"imported": n})
	}
}

func importRepoFromGit(ctx context.Context, deps *Deps, repoID, syncedBy string) (int, error) {
	if deps.Cache == nil {
		return 0, nil
	}
	repo, err := deps.Store.GetRepo(ctx, repoID)
	if err != nil || repo == nil {
		return 0, fmt.Errorf("repo not found")
	}
	credJSON, err := decryptCreds(deps, repo.EncryptedCreds)
	if err != nil {
		return 0, err
	}
	files, err := deps.Cache.ListFiles(ctx, repo, credJSON)
	if err != nil {
		return 0, err
	}
	headSHA, _ := deps.Cache.HeadSHA(repoID)

	imported := 0
	for _, f := range files {
		if isNonNotePath(f.Path) {
			continue
		}
		note, err := deps.Store.UpsertNote(ctx, repoID, f.Path)
		if err != nil {
			continue
		}
		meta := extractMetadata(f.Content, map[string]any{})
		metaJSON, _ := json.Marshal(meta)
		deps.Store.UpsertSnapshot(ctx, note.ID, "", string(metaJSON), syncedBy, headSHA)
		deps.Store.UpsertNoteLinks(ctx, note.ID, meta.Links)
		imported++
	}
	return imported, nil
}

func handleAdminUpdateRepo(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		id := chi.URLParam(r, "id")
		if !requireRepoManage(r.Context(), deps, claims, id, w) {
			return
		}
		var body struct {
			Name          string `json:"name"`
			RemoteURL     string `json:"remote_url"`
			Username      string `json:"username"`
			Password      string `json:"password"`
			DefaultBranch string `json:"default_branch"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		body.Name = strings.TrimSpace(body.Name)
		if body.Name == "" {
			writeError(w, http.StatusBadRequest, "name is required")
			return
		}
		body.RemoteURL = strings.TrimSpace(body.RemoteURL)
		if err := validateRemoteURL(body.RemoteURL); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		// In flight against an import (a remote/creds change must not race
		// the flip), routed by the row re-read after Begin so git
		// credentials never land on a repo that became native meanwhile.
		existing, end, ok := beginRepoWrite(w, r, deps, id)
		if !ok {
			return
		}
		defer end()
		encCreds := ""
		if existing.ContentBackend == contentBackendNative {
			if body.RemoteURL != "" || body.Username != "" || body.Password != "" {
				writeError(w, http.StatusBadRequest, "git credentials do not apply to native repos")
				return
			}
		} else {
			// Stored credentials stay on their host: kept for another one,
			// whoever edits the URL could have them sent to their own server.
			stored := existing.EncryptedCreds
			if body.RemoteURL != "" && !sameRemoteHost(body.RemoteURL, existing.RemoteURL) {
				stored = ""
			}
			var err error
			encCreds, err = mergeCreds(deps, stored, body.Username, body.Password)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "encrypt creds failed")
				return
			}
			if body.RemoteURL == "" {
				body.RemoteURL = existing.RemoteURL
			}
		}
		if body.DefaultBranch == "" {
			body.DefaultBranch = existing.DefaultBranch
		}
		if err := deps.Store.UpdateRepo(r.Context(), id, body.Name, body.RemoteURL, encCreds, body.DefaultBranch); err != nil {
			writeError(w, http.StatusInternalServerError, "update repo failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// sameRemoteHost reports whether two remote URLs name the same server over
// the same protocol. URLs it cannot parse match only if identical.
func sameRemoteHost(a, b string) bool {
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// mergeCreds returns the encrypted git credentials after an edit: a blank
// username or password keeps the stored one.
func mergeCreds(deps *Deps, encCreds, username, password string) (string, error) {
	if username == "" && password == "" {
		return encCreds, nil
	}
	if username == "" || password == "" {
		plain, err := decryptCreds(deps, encCreds)
		if err != nil {
			return "", err
		}
		var stored map[string]string
		_ = json.Unmarshal([]byte(plain), &stored) // nothing stored: both stay as sent
		if username == "" {
			username = stored["username"]
		}
		if password == "" {
			password = stored["password"]
		}
	}
	credJSON, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		return "", err
	}
	return auth.EncryptCreds(deps.Config.SecretKey, string(credJSON))
}

func handleAdminSetRepoGuestAccess(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		id := chi.URLParam(r, "id")
		if !requireRepoManage(r.Context(), deps, claims, id, w) {
			return
		}
		var body struct {
			AllowGuest bool `json:"allow_guest"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if err := deps.Store.SetRepoAllowGuest(r.Context(), id, body.AllowGuest); err != nil {
			writeError(w, http.StatusInternalServerError, "update failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminDeleteRepo(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		id := chi.URLParam(r, "id")
		if !requireRepoManage(r.Context(), deps, claims, id, w) {
			return
		}
		// In flight against an import: the delete cannot interleave with
		// one, and routes by the row re-read after Begin.
		repo, end, ok := beginRepoWrite(w, r, deps, id)
		if !ok {
			return
		}
		defer end()
		// Native content goes regardless of backend: a git repo can hold
		// leftovers of a failed or crashed import. Without a content store
		// configured a git repo cannot have any. Content first: on failure
		// keep every DB row so the delete can be retried. A git repo whose
		// content store cannot be resolved (destination unavailable or
		// misconfigured) is still deleted: it can only hold import
		// leftovers, and its content lives in git.
		if deps.Content != nil || repo.ContentBackend == contentBackendNative {
			cs, cerr := nativeContent(r.Context(), deps, id)
			if cerr != nil && repo.ContentBackend != contentBackendNative {
				log.Printf("[pubobs] delete git repo %s: content store unavailable, skipping import leftovers: %v", id, cerr)
			} else {
				if cerr == nil {
					cerr = cs.DeleteRepo(r.Context(), id)
				}
				if cerr != nil {
					log.Printf("[pubobs] delete native content for %s: %v", id, cerr)
					writeError(w, http.StatusBadGateway, "delete repo content failed")
					return
				}
			}
			if err := deps.Store.DeleteRepoSnapshots(r.Context(), id); err != nil {
				writeError(w, http.StatusInternalServerError, "delete repo failed")
				return
			}
		}
		if deps.Cache != nil {
			deps.Cache.Evict(id)
		}
		if err := deps.Store.DeleteRepo(r.Context(), id); err != nil {
			writeError(w, http.StatusInternalServerError, "delete repo failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminGrantAccess(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		repoID := chi.URLParam(r, "id")
		if !requireRepoManage(r.Context(), deps, claims, repoID, w) {
			return
		}
		var body struct {
			PrincipalType string `json:"principal_type"`
			PrincipalID   string `json:"principal_id"`
			Role          string `json:"role"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if err := deps.Store.GrantAccess(r.Context(), uuid.NewString(), repoID, body.PrincipalType, body.PrincipalID, body.Role); err != nil {
			writeError(w, http.StatusInternalServerError, "grant access failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminRevokeAccess(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		repoID := chi.URLParam(r, "id")
		if !requireRepoManage(r.Context(), deps, claims, repoID, w) {
			return
		}
		accessID := chi.URLParam(r, "accessID")
		if err := deps.Store.RevokeAccess(r.Context(), accessID); err != nil {
			writeError(w, http.StatusInternalServerError, "revoke access failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminListRepoAccess(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		repoID := chi.URLParam(r, "id")
		if !requireRepoManage(r.Context(), deps, claims, repoID, w) {
			return
		}
		entries, err := deps.Store.ListRepoAccess(r.Context(), repoID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "list access failed")
			return
		}

		// Fetch user credentials to build a map of userID -> verify status
		userCreds, err := deps.Store.ListUserCredentials(r.Context(), repoID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "list credentials failed")
			return
		}
		credMap := make(map[string]string)
		for _, cred := range userCreds {
			credMap[cred.UserID] = cred.VerifyStatus
		}

		type accessResp struct {
			ID            string `json:"id"`
			RepoID        string `json:"repo_id"`
			PrincipalType string `json:"principal_type"`
			PrincipalID   string `json:"principal_id"`
			Role          string `json:"role"`
			GitCredential string `json:"git_credential"`
		}
		out := make([]accessResp, len(entries))
		for i, e := range entries {
			gitCred := "none"
			// Only meaningful for user entries; groups get "none"
			if e.PrincipalType == "user" {
				if status, ok := credMap[e.PrincipalID]; ok {
					gitCred = status
				}
			}
			out[i] = accessResp{
				ID: e.ID, RepoID: e.RepoID, PrincipalType: e.PrincipalType,
				PrincipalID: e.PrincipalID, Role: e.Role, GitCredential: gitCred,
			}
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func handleAdminListUsers(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAnyAdmin(claims, w) {
			return
		}
		users, err := deps.Store.ListUsers(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "list users failed")
			return
		}
		writeJSON(w, http.StatusOK, users)
	}
}

func handleAdminSetAdmin(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAdmin(claims, w) {
			return
		}
		id := chi.URLParam(r, "id")
		var body struct {
			Admin bool `json:"admin"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if err := deps.Store.SetInstanceAdmin(r.Context(), id, body.Admin); err != nil {
			writeError(w, http.StatusInternalServerError, "update failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminSetBan(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAdmin(claims, w) {
			return
		}
		id := chi.URLParam(r, "id")
		var body struct {
			Banned bool `json:"banned"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if err := deps.Store.BanUser(r.Context(), id, body.Banned); err != nil {
			writeError(w, http.StatusInternalServerError, "update failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminListAllowlist(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAdmin(claims, w) {
			return
		}
		entries, err := deps.Store.ListAllowlist(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "list failed")
			return
		}
		if entries == nil {
			entries = []*model.AllowlistEntry{}
		}
		writeJSON(w, http.StatusOK, entries)
	}
}

func handleAdminAddAllowlistEntry(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAdmin(claims, w) {
			return
		}
		var body struct {
			Pattern string `json:"pattern"`
		}
		if err := readJSON(r, &body); err != nil || body.Pattern == "" {
			writeError(w, http.StatusBadRequest, "pattern is required")
			return
		}
		entry, err := deps.Store.AddAllowlistEntry(r.Context(), uuid.NewString(), body.Pattern)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "add failed")
			return
		}
		writeJSON(w, http.StatusCreated, entry)
	}
}

func handleAdminRemoveAllowlistEntry(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAdmin(claims, w) {
			return
		}
		id := chi.URLParam(r, "id")
		if err := deps.Store.RemoveAllowlistEntry(r.Context(), id); err != nil {
			writeError(w, http.StatusInternalServerError, "remove failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminCreateGroup(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAnyAdmin(claims, w) {
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		if err := readJSON(r, &body); err != nil || body.Name == "" {
			writeError(w, http.StatusBadRequest, "name is required")
			return
		}
		g, err := deps.Store.CreateGroup(r.Context(), uuid.NewString(), body.Name)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "create group failed")
			return
		}
		if !claims.IsAdmin {
			if err := deps.Store.AddGroupMember(r.Context(), g.ID, claims.UserID, "admin"); err != nil {
				log.Printf("[pubobs] auto-grant group admin on %s for user %s failed: %v", g.ID, claims.UserID, err)
			}
		}
		writeJSON(w, http.StatusCreated, map[string]string{"id": g.ID, "name": g.Name})
	}
}

func handleAdminSetUserAdmin(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAnyAdmin(claims, w) {
			return
		}
		id := chi.URLParam(r, "id")
		var body struct {
			Admin bool `json:"admin"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if err := deps.Store.SetUserAdmin(r.Context(), id, body.Admin); err != nil {
			writeError(w, http.StatusInternalServerError, "update failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminAddGroupMember(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		groupID := chi.URLParam(r, "id")
		if !requireGroupAdmin(r.Context(), deps, claims, groupID, w) {
			return
		}
		var body struct {
			UserID string `json:"user_id"`
		}
		if err := readJSON(r, &body); err != nil || body.UserID == "" {
			writeError(w, http.StatusBadRequest, "user_id is required")
			return
		}
		if err := deps.Store.AddGroupMember(r.Context(), groupID, body.UserID, "member"); err != nil {
			writeError(w, http.StatusInternalServerError, "add member failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminListGroups(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAnyAdmin(claims, w) {
			return
		}
		var groups []*model.Group
		var err error
		if claims.IsAdmin {
			groups, err = deps.Store.ListGroups(r.Context())
		} else {
			groups, err = deps.Store.ListAdminGroups(r.Context(), claims.UserID)
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "list groups failed")
			return
		}
		if groups == nil {
			groups = []*model.Group{}
		}
		writeJSON(w, http.StatusOK, groups)
	}
}

func handleAdminDeleteGroup(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		id := chi.URLParam(r, "id")
		if !requireGroupAdmin(r.Context(), deps, claims, id, w) {
			return
		}
		if err := deps.Store.DeleteGroup(r.Context(), id); err != nil {
			writeError(w, http.StatusInternalServerError, "delete group failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminListGroupMembers(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		id := chi.URLParam(r, "id")
		if !requireGroupAdmin(r.Context(), deps, claims, id, w) {
			return
		}
		members, err := deps.Store.ListGroupMembers(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "list members failed")
			return
		}
		if members == nil {
			members = []*model.GroupMember{}
		}
		writeJSON(w, http.StatusOK, members)
	}
}

func handleAdminRemoveGroupMember(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		groupID := chi.URLParam(r, "id")
		if !requireGroupAdmin(r.Context(), deps, claims, groupID, w) {
			return
		}
		userID := chi.URLParam(r, "userID")
		if err := deps.Store.RemoveGroupMember(r.Context(), groupID, userID); err != nil {
			writeError(w, http.StatusInternalServerError, "remove member failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleAdminSetGroupMemberRole(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		groupID := chi.URLParam(r, "id")
		if !requireGroupAdmin(r.Context(), deps, claims, groupID, w) {
			return
		}
		userID := chi.URLParam(r, "userID")
		var body struct {
			Role string `json:"role"`
		}
		if err := readJSON(r, &body); err != nil || (body.Role != "member" && body.Role != "admin") {
			writeError(w, http.StatusBadRequest, "role must be 'member' or 'admin'")
			return
		}
		if err := deps.Store.SetGroupMemberRole(r.Context(), groupID, userID, body.Role); err != nil {
			writeError(w, http.StatusInternalServerError, "set role failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
