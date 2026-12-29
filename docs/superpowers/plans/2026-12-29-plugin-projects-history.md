# Plugin Project Management and File History Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Create, edit and unlink projects, and view, diff and restore earlier versions of a file, from the Obsidian plugin.

**Architecture:** The server indexes which files each snapshot changed (SQLite, filled lazily for old snapshots, rebuildable from storage) and serves per-file history. The plugin diffs locally and restores by writing the vault file, so the normal sync publishes it. Project management reuses the existing admin endpoints.

**Tech Stack:** Go (chi, SQLite, testify), TypeScript Obsidian plugin (jest), vanilla TypeScript web UI (no test runner).

**Spec:** `docs/superpowers/specs/2026-12-29-plugin-projects-history-design.md`

## Global Constraints

- Work in a git worktree on branch `feat/plugin-projects-history`; do not switch the shared checkout's branch. Copy the spec and this plan into it and commit them first. Never push, merge or tag without the user's word.
- Commit messages end with the session's attribution line.
- Schema changes are additive, in the style of `backend/internal/db/db.go`.
- History is for `content_backend = 'native'` only.
- History page size: default 50, max 200.
- A new plugin on an older server says the server needs updating (404 from a new endpoint).
- No new runtime dependencies in the plugin.
- Backend tests: `cd backend && go test ./...`. Plugin: `cd obsidian-plugin && npm test && npm run build`. Web: `cd frontend && npm run build`.

## Review Focus

- Restoring an old version then syncing must publish the old text, not get it overwritten by a pull (Task 9).
- Unlinking and relinking the same folder must delete nothing on the server (Task 2).
- Paths with spaces, Cyrillic, `#` or `&` must work in history requests (Tasks 5, 8).
- A renamed file shows history from the rename only, with no error (Task 5).
- A storage read error during rebuild aborts with an error and never reports success (Task 6).

---

### Task 1: Keep git credentials on project edit

**Files:** Modify `backend/internal/api/admin.go` (`handleAdminUpdateRepo`), `backend/internal/api/me.go`; Test `backend/internal/api/admin_test.go`, `me_test.go`

**Interfaces:** Produces: `GET /api/me` gains `"features": ["keeps_blank_git_credentials"]`.

- [ ] **Step 1: Failing tests**
  - `TestAdminUpdateRepo_blankCredentialsKept`: git repo with stored `{"username":"u","password":"p"}`; PUT name only changed, username/password `""` → 204, decrypted creds unchanged; then `username:"u2"`, password `""` → `u2`/`p`.
  - `TestAdminUpdateRepo_blankRemoteAndBranchKept`: PUT `{"name":"N"}` on a git repo keeps `remote_url` and `default_branch`.
  - `TestAdminUpdateRepo_emptyNameRejected`: `{"name":"  "}` → 400, row unchanged.
  - `TestMe_features`: `features` contains `keeps_blank_git_credentials`.
- [ ] **Step 2:** `cd backend && go test ./internal/api -run 'AdminUpdateRepo|TestMe'` → FAIL.
- [ ] **Step 3:** In the git branch of the handler, merge request values over `decryptCreds(deps, existing.EncryptedCreds)`; blank remote/branch take `existing`'s. Name is trimmed and required for both backends. Fix any existing test that relied on blank overwriting.
- [ ] **Step 4:** Same command → PASS.
- [ ] **Step 5:** Commit `fix(api): blank git credentials on project edit keep the stored ones`.

### Task 2: Clear sync state on unlink and folder change

**Files:** Modify `obsidian-plugin/src/folderguard.ts`; Test `obsidian-plugin/tests/folderguard.test.ts`, `sync.test.ts`

**Interfaces:** Produces: `FolderGuard.release(repoId)` also deletes `settings.syncHashes[repoId]`, `pullSHAs[repoId]`, `noteKeys[repoId]`. `FolderGuard.claim` deletes the same unless the chosen folder equals the current one or already holds this repo's marker with `mapping.folderId`.

- [ ] **Step 1: Failing tests**
  - `release clears sync state`: all three keys for `r1` are undefined, `r2`'s are untouched.
  - `claim of a different folder clears sync state`, also with `vaultFolder === ''` and leftover state.
  - `claim of the same folder, or of a moved folder carrying the marker, keeps state`.
  - In `sync.test.ts`, `no deletions after unlink and relink`: after release + claim of an empty folder, `syncRepo` sends no `deleted_paths`; relinking the original files sends none and creates no conflict copy for identical files.
  Extend the test `setup()` settings with the three maps.
- [ ] **Step 2:** `npm test -- folderguard sync` → FAIL.
- [ ] **Step 3:** Add a private `clearSyncState(repoId)`; call it before the settings are saved in release and in a successful claim (never when claim is refused or rolled back).
- [ ] **Step 4:** PASS.
- [ ] **Step 5:** Commit `fix(plugin): forget sync state when a project's folder is released or changed`.

### Task 3: Never overwrite snapshots that are ahead of the database

**Files:** Modify `backend/internal/contentstore/store.go` (`writeNewManifest`), `backend/internal/api/sync.go` (`writeNativeSyncError`), `backend/internal/api/snapshots.go` (`writeContentError`); Test `contentstore/store_test.go`, `api/sync_test.go`

**Interfaces:** Produces: `var contentstore.ErrHistoryBehind`; HTTP 503 with error text exactly `server history is behind its storage; ask an editor to run "Rebuild history" in the web UI`.

- [ ] **Step 1: Failing tests**
  - `TestCommit_refusesWhenStorageAhead`: commit 3 times, open a new index holding only seq 1; `Commit` returns `ErrHistoryBehind`, manifests 2 and 3 are byte-identical afterwards, no row added.
  - Same with an empty index.
  - `TestCommit_replacesSingleOrphan`: one manifest at head+1 → commit succeeds (existing behaviour).
  - A read error on the head+2 check fails the commit and writes nothing.
  - API: a native sync and a web comment in that state answer 503 with the text above.
- [ ] **Step 2:** `go test ./internal/contentstore ./internal/api` → FAIL.
- [ ] **Step 3:** Before replacing an orphan, `getManifest(repoID, m.Seq+1)`: only `ErrNotFound` permits the overwrite; success → `ErrHistoryBehind`; other error → return it.
- [ ] **Step 4:** PASS.
- [ ] **Step 5:** Commit `fix(contentstore): refuse to overwrite snapshots newer than the index`.

### Task 4: Index which files each snapshot changed

**Files:** Modify `backend/internal/db/db.go`, `backend/internal/model/model.go`, `backend/internal/store/repo_snapshots.go`, `backend/internal/contentstore/store.go`; Create `backend/internal/contentstore/history.go`; Test `store/repo_snapshots_test.go`, `contentstore/history_test.go`

**Interfaces:** Produces:
- Table `snapshot_changes(repo_id TEXT, seq INTEGER, path TEXT, kind TEXT, UNIQUE(repo_id, seq, path))`, index on `(repo_id, path, seq)`; column `repo_snapshots.indexed INTEGER NOT NULL DEFAULT 0`.
- `model.SnapshotChange{Path, Kind string}` (kind `added|modified|deleted`); `model.FileVersion{Seq int64; Kind, AuthorUserID, Message string; CreatedAt time.Time}`.
- On `contentstore.SnapshotIndex` and `*store.Store`: `RecordChanges(ctx, repoID string, seq int64, changes []model.SnapshotChange) error` (replaces that seq's rows and sets `indexed=1`, one transaction); `UnindexedSeqs(ctx, repoID string) ([]int64, error)`; `FileVersions(ctx, repoID, path string, limit int, beforeSeq int64) ([]model.FileVersion, error)` newest first.
- `(*contentstore.Store).IndexPending(ctx, repoID string) error`.

- [ ] **Step 1: Failing tests**
  - Commit add, modify, delete, then a forced commit with no file change: `FileVersions("a.md")` returns kinds `deleted, modified, added` with seqs `3,2,1`; seq 4 is indexed with no rows.
  - `IndexPending` on snapshots whose rows have `indexed=0` produces the same result and is safe to repeat; a row whose manifest is missing is skipped and stays unindexed.
  - A failing `RecordChanges` leaves `Commit` successful.
  - `DeleteRepoSnapshots` removes change rows.
- [ ] **Step 2:** `go test ./internal/store ./internal/contentstore` → FAIL.
- [ ] **Step 3:** Implement. Changes are a `Ver` comparison of new files against the parent manifest (shared helper in `history.go`). `commit` records after a successful append and only logs a failure. Update `fakeIndex`.
- [ ] **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat(contentstore): index the files each snapshot changed`.

### Task 5: File history endpoint

**Files:** Create `backend/internal/api/history.go`; Modify `router.go`; Test `backend/internal/api/history_test.go`

**Interfaces:**
- Consumes: Task 4 `IndexPending`, `FileVersions`; existing `nativeRepo(deps, w, r, role)`.
- Produces: `GET /api/repos/{id}/history?path=&limit=&before=` (reader) → `[{"seq":3,"kind":"modified","author_name":"…","message":"…","created_at":"…"}]`, `[]` when none. `author_name`: user's name, else email, else the stored author string.

- [ ] **Step 1: Failing tests** (helpers `newNativeDeps`, `nativeCommit`, `nativeReq`): newest first; only versions changing that path; `limit=1` + `before`; `limit=500` capped at 200; missing `path` → 400; path `Папка/a b #&.md` (query-encoded) works; a renamed file's new path lists only from the rename; non-reader 403; git repo 400; pre-existing unindexed snapshots appear.
- [ ] **Step 2:** `go test ./internal/api -run History` → FAIL.
- [ ] **Step 3:** Implement and register the route.
- [ ] **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat(api): per-file history`.

### Task 6: Rebuild history from storage

**Files:** Modify `backend/internal/contentstore/history.go`, `backend/internal/api/history.go`, `router.go`, `store/repo_snapshots.go`; Test `contentstore/history_test.go`, `api/history_test.go`

**Interfaces:** Produces:
- `type contentstore.RebuildResult struct{ Read, Restored int }` (JSON `read`, `restored`); `(*Store).Rebuild(ctx, repoID string) (RebuildResult, error)`.
- `POST /api/repos/{id}/history/rebuild` (editor) → 200 with that JSON; storage failure → 502 `rebuild failed: content store error`.

- [ ] **Step 1: Failing tests**
  - Lost change rows → history identical after rebuild.
  - Gap below head restored, with the manifest's `Author`, `Message`, `CreatedAt`, parent and file count.
  - Index at seq 1, storage at 3 → all adopted, a following commit gets seq 4.
  - Index at seq 2, storage at 3 → seq 3 not adopted.
  - Empty index → all adopted.
  - A read error returns an error. Running twice gives `Restored == 0` the second time.
  - API: reader 403, editor 200, git repo 400.
- [ ] **Step 2:** `go test ./internal/contentstore ./internal/api -run 'Rebuild'` → FAIL.
- [ ] **Step 3:** Under `repoLock`: read manifests from seq 1 until 5 consecutive `ErrNotFound`; restore rows by the spec's §5.3 rule via `AppendSnapshot` (ignore `ErrSeqTaken`); then `RecordChanges` for every indexed seq read (not only unindexed).
- [ ] **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat: rebuild snapshot history from storage`.

### Task 7: Web button and README

**Files:** Modify `frontend/src/api.ts`, `views/native.ts`, `views/repo-detail.ts`, `views/dashboard.ts`, `README.md`

**Interfaces:**
- Consumes: Task 6 endpoint.
- Produces: `rebuildHistory(repoId): Promise<{read:number; restored:number}>`; `wireRebuildButton(button, msgEl, repoId)` in `native.ts`.

- [ ] **Step 1:** Add the "Rebuild history" button to the native project page and to native dashboard cards where role is `editor` or `admin`. Success: `Read N version(s), restored M.`; failure: the server's error text. Disabled while running; use a long timeout as `downloadRepoBackup` does.
- [ ] **Step 2:** README: history and rebuild, and under "Back up the server key and the database" the three limits of spec §5.4.
- [ ] **Step 3:** `cd frontend && npm run build` → no type errors. Check the button in a browser against a local server; if no local sign-in is possible, report it as unverified.
- [ ] **Step 4:** Commit `feat(ui): rebuild history button` (source only; binaries come in Task 11).

### Task 8: Plugin history logic and client

**Files:** Modify `obsidian-plugin/src/client.ts`, `types.ts`, `sync.ts` (export `hasUnpushedEdits`, `fnv1a`); Create `obsidian-plugin/src/history.ts`; Test `tests/history.test.ts`, `tests/client.test.ts`

**Interfaces:**
- Consumes: Task 5 endpoint and `GET /api/repos/{id}/snapshots/{seq}/files/{path}`.
- Produces:
  - `types.ts`: `FileVersion {seq:number; kind:'added'|'modified'|'deleted'; author_name:string; message:string; created_at:string}`
  - `client.fileHistory(repoId, path, before?): Promise<FileVersion[]>`; `client.readVersion(repoId, seq, path): Promise<string>` (response is raw text, not JSON; errors carry `.status`).
  - `history.ts`: `resolveHistoryTarget(filePath: string, settings: PubObsSettings): {repoId; repoPath} | {reason: string}`; `diffLines(oldText, newText): {type:'same'|'add'|'del'; text:string}[] | null` (null when the line-count product exceeds 4,000,000); `historyErrorText(e: unknown): string`.

- [ ] **Step 1: Failing tests**
  - Target: synced note and data file resolve, with `subfolder` prefixed; reasons `This file is not in a PubObs folder.`, `This file has not been synced yet.`, `History is available only for projects stored in PubObs.`
  - Diff: added, removed, unchanged, CRLF vs LF treated as equal, empty old text, oversize → null.
  - `historyErrorText` for `.status === 404` from `fileHistory`: `The PubObs server needs updating to show history.`
  - Client: path `Папка/a b #&.md` is encoded in the query and, via `encodeNotePath`, in the file URL.
- [ ] **Step 2:** `npm test -- history client` → FAIL.
- [ ] **Step 3:** Implement; own LCS diff. An unknown `contentBackend` counts as not native.
- [ ] **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat(plugin): file history client and diff`.

### Task 9: History window

**Files:** Create `obsidian-plugin/src/historymodal.ts`; Modify `main.ts`, `history.ts`; Test `tests/history.test.ts`, `sync.test.ts`; extend `tests/__mocks__/obsidian.ts` with `Modal`

**Interfaces:**
- Consumes: Task 8.
- Produces: `restoreVersion(deps: {read(): Promise<string>; write(text): Promise<void>; confirm(msg): Promise<boolean>; lastSyncedHash?: string; knownVer?: string}, oldText: string): Promise<boolean>` in `history.ts`; `class HistoryModal extends Modal`.

- [ ] **Step 1: Failing tests**
  - Unsynced edits → `confirm` called with `This file has changes that are not synced. Restoring will lose them.`; declined → no write. No edits → writes without asking.
  - In `sync.test.ts`: after `restoreVersion`, with the server unchanged, `syncRepo` pushes the old text with `base_ver` = current server ver and pulls nothing over it.
- [ ] **Step 2:** `npm test -- history sync` → FAIL.
- [ ] **Step 3:** Implement. Command id `show-file-history`, name `Show file history`; `file-menu` item of the same name. Command shows for any `.md` or data file; a `{reason}` is shown as a Notice. Modal: list with date, author, "(current)" on the newest; diff from the chosen version to the local file, toggle to the old text (also when the diff is null); "Show more" passes `before`; `deleted` entries have no Restore. Render file text with `createEl(..., {text})` only, never HTML.
- [ ] **Step 4:** `npm test && npm run build` → PASS.
- [ ] **Step 5:** Commit `feat(plugin): show file history and restore`.

### Task 10: Create, edit and unlink projects

**Files:** Modify `obsidian-plugin/src/client.ts`, `types.ts`, `settings.ts`, `main.ts`; Create `src/projects.ts`; Test `tests/projects.test.ts`

**Interfaces:**
- Consumes: Task 1 `features`; Task 2 `release`.
- Produces:
  - `RepoInfo` gains `role?`, `owner_user_id?`, `allow_guest?`.
  - `Me {id; is_instance_admin; is_admin?; features?: string[]}` returned by `client.getMe()`.
  - `client.createRepo(name): Promise<{id;name}>`, `client.updateRepo(repo: RepoInfo, name)` (sends `name`, the repo's `remote_url` and `default_branch`, blank username/password), `client.setGuestAccess(id, allow)`.
  - `projects.ts`: `canCreate(me)`, `canEdit(me, repo)`, `canRename(me, repo)`.

- [ ] **Step 1: Failing tests**
  - `canCreate`: instance admin or `is_admin`.
  - `canEdit`: instance admin, `owner_user_id === me.id`, or `is_admin && role === 'admin'`; not `role === 'admin'` alone.
  - `canRename`: `canEdit`, and for a git repo only with `keeps_blank_git_credentials`.
  - `updateRepo` body matches the interface above.
- [ ] **Step 2:** `npm test -- projects` → FAIL.
- [ ] **Step 3:** Implement. Settings: heading "Projects" with "New project" (name + folder picker, then `refreshRepoList` and `folderGuard.claim`; a failed claim keeps the project and shows the reason). Each row: folder picker, "Edit" (name, guest access toggle; when rename is blocked, say `Update the PubObs server to rename git projects.`), "Unlink" (only when linked; confirm: `Disconnect this folder? Your notes and the project on the server stay as they are.`). Parameterise `ConfirmModal`'s button label. Fetch `getMe` and `listRepos` once per display; offline shows the rows without the server-dependent buttons.
- [ ] **Step 4:** `npm test && npm run build` → PASS.
- [ ] **Step 5:** Commit `feat(plugin): create, edit and unlink projects`.

### Task 11: Version and binaries

**Files:** `manifest.json`, `obsidian-plugin/manifest.json`, `obsidian-plugin/package.json`, `package-lock.json`, `backend/bin/*`

- [ ] **Step 1:** Set version `0.5.0` in the three manifests; all three test/build commands pass; commit `chore: plugin 0.5.0`.
- [ ] **Step 2:** `cd backend && make build && make check-version` → `OK` for both (runs while binaries are uncommitted).
- [ ] **Step 3:** Commit `build: rebuild binaries (projects and file history)`.
- [ ] **Step 4:** Stop and report. Shipping (merge, push, VPS update, then tag) waits for the user, in that order.
