# Native Repository Storage Implementation Plan (phases 1-3)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Store repo content in S3 as linear snapshots instead of git remotes, and let existing git repos be imported once, without losing data.

**Architecture:** A new `internal/contentstore` package keeps encrypted content-addressed blobs and immutable manifests behind the existing `RenderStore` interface and per-repo destination resolver. SQLite (`repo_snapshots`) holds the head pointer and serializes writers by compare-and-swap. A per-repo `content_backend` flag (`git` | `native`) lets git and native repos coexist until every repo is migrated; handlers branch on it.

**Tech Stack:** Go + chi + SQLite (modernc), `internal/renderstore` (S3/local, `EncryptingStore`), Obsidian plugin (TypeScript), vanilla frontend embedded via `go:embed`.

**Spec:** `docs/superpowers/specs/2026-12-02-native-repo-storage-design.md`. **Phase 4 (deleting git code) is a separate plan, written after every repo is migrated.**

## Global Constraints

- Run Go tests from `backend/`: `go test ./internal/<pkg>/... -run <Name> -v`.
- Per-file version id `ver` = git blob SHA-1: `sha1("blob <len>\0"+content)` hex, computed once at write time, for every file kind, stored in the manifest. The server never verifies client-supplied hashes.
- S3 layout per repo: `blobs/<sha256>` and `snapshots/<seq>.json`, both AES-GCM encrypted with the server key (same key as assets, `storage_settings.asset_encryption_key`), content-addressed per repo, namespaced under a new `content/` key prefix.
- Do not depend on S3 conditional writes or bucket versioning; writers are serialized by `UNIQUE(repo_id, seq)` in SQLite. Write order is blobs, then manifest, then the head row last.
- Conflict rule: a write is accepted only if the head's `ver` for the path equals the request's `base_ver` (absent in head and empty `base_ver` = new file). Any conflict fails the whole request with HTTP 409 and writes nothing. Delete vs modify is a conflict; identical-content create is a no-op.
- Requests with no `base_ver` at all are accepted unchecked for one release (old plugins), then rejected.
- During import, syncs return 503 `repo is migrating`. History import is capped at the most recent 500 commits (configurable), first-parent chain of the default branch only.
- Binaries in `backend/bin/` are committed and the frontend is `go:embed`'d: any task touching `frontend/` or backend code that ships must end with `make build` and committing the binaries (the final task owns this). Changes must be pushed to deploy.
- The plugin ships via a version tag; keep root `manifest.json` in sync with `obsidian-plugin/manifest.json` and `package.json` on the version bump.
- Existing role checks are unchanged (`model.RoleAtLeast`, `requireRepoManage`); S3 credentials never leave the server.

## Review Focus

1. A crash or S3 failure between blob write and head insert must never leave a head pointing at a missing blob (Task 3 test).
2. Two concurrent commits touching different paths both succeed; the same path, exactly one succeeds and the other gets a conflict (Task 3).
3. Concurrent web comments on one note all land, none returns 409 (Task 7).
4. A sync with no effective change creates no new snapshot (Task 3).
5. Import of a repo with symlinks, submodules, CRLF files, or non-UTF-8 paths either converts faithfully or fails verification and leaves the repo on `git` (Task 9).

## File Structure

- Create `backend/internal/contentstore/` — `hash.go`, `manifest.go`, `store.go`, `export.go` (+ tests). One responsibility: versioned content for a repo.
- Create `backend/internal/store/repo_snapshots.go` — SQLite implementation of `contentstore.SnapshotIndex`.
- Modify `backend/internal/db/db.go` (migrations), `backend/internal/model/model.go`, `backend/internal/store/repo.go`, `backend/internal/storageresolver/resolver.go`, `backend/internal/api/{deps,router,files,data_files,sync,wiki,pub,admin}.go`.
- Create `backend/internal/api/{snapshots.go,export.go,import_native.go}`.
- Modify `obsidian-plugin/src/{client.ts,sync.ts,settings.ts,types.ts}`, `frontend/` (repo create/import UI), `README.md`.

---

### Task 1: Schema and snapshot index

**Files:** Modify `backend/internal/db/db.go`, `backend/internal/model/model.go`, `backend/internal/store/repo.go`; Create `backend/internal/store/repo_snapshots.go`, `backend/internal/store/repo_snapshots_test.go`.

**Interfaces:**
- Produces: `model.Repo.ContentBackend string`; `store.SnapshotRow{RepoID string; Seq, ParentSeq int64; AuthorUserID, Message string; FileCount int; CreatedAt time.Time}`; `var contentstore.ErrSeqTaken`-compatible sentinel `store.ErrSeqTaken`; methods on `*store.Store`: `SnapshotHead(ctx, repoID string) (int64, error)` (0 if none), `AppendSnapshot(ctx, row SnapshotRow) error` (returns `ErrSeqTaken` on unique violation), `ListSnapshots(ctx, repoID string, limit int, beforeSeq int64) ([]SnapshotRow, error)`, `SetContentBackend(ctx, repoID, backend string) error`, `ListReposByBackend(ctx, backend string) ([]*model.Repo, error)`.

- [ ] **Step 1: Write failing test** `TestAppendSnapshot_serializesBySeq`: append seq 1, then seq 1 again → `errors.Is(err, store.ErrSeqTaken)`; seq 2 succeeds; `SnapshotHead` == 2; `ListSnapshots(limit=1, beforeSeq=0)` returns seq 2 first. Also `TestRepoDefaultsToGitBackend`: a repo created by `CreateRepo` has `ContentBackend == "git"`.
- [ ] **Step 2: Run** `go test ./internal/store/ -run 'Snapshot|Backend' -v` → FAIL (undefined).
- [ ] **Step 3: Implement** in `db.go` idempotent migrations (follow the existing `ALTER TABLE ... duplicate column name` pattern): `CREATE TABLE IF NOT EXISTS repo_snapshots (repo_id, seq, parent_seq, author_user_id, message, file_count, created_at, UNIQUE(repo_id, seq))`; `ALTER TABLE repos ADD COLUMN content_backend TEXT NOT NULL DEFAULT 'git'`; `ALTER TABLE note_snapshots ADD COLUMN seq INTEGER` (nullable; legacy `git_commit_sha` stays). Extend `scanRepo` and `model.Repo`. Map the sqlite unique-constraint error to `ErrSeqTaken`.
- [ ] **Step 4: Run tests** → PASS; also `go test ./internal/db/ ./internal/store/` still green.
- [ ] **Step 5: Commit** `feat(store): snapshot index and content_backend flag`.

### Task 2: Hashing, manifest and blob I/O

**Files:** Create `backend/internal/contentstore/{hash.go,manifest.go,blobs.go}` and `*_test.go`.

**Interfaces:**
- Produces: `GitBlobSHA(content []byte) string`; `type FileRef struct{ Path string; SHA256 string; Size int64; Ver string }` (json tags `path,sha256,size,ver`); `type Manifest struct{ Seq, Parent int64; Author, Message string; CreatedAt time.Time; Files []FileRef }` (files sorted by path; `func (m *Manifest) Find(path string) (FileRef, bool)`); `type blobIO struct{ rs renderstore.RenderStore }` with `putBlob(repoID string, content []byte) (sha256hex string, err error)`, `getBlob(repoID, sha256hex string) ([]byte, error)`, `putManifest(repoID string, m *Manifest) error`, `getManifest(repoID string, seq int64) (*Manifest, error)`. Keys are exactly `blobs/<sha256>` and `snapshots/<seq>.json`.

- [ ] **Step 1: Failing tests:** `TestGitBlobSHA_matchesGit` asserting `GitBlobSHA([]byte("hello\n")) == "ce013625030ba8dba906f756967f9e9ca394464a"` and the empty file `e69de29bb2d1d6434b8b29ae775ad8c2e48c5391`; `TestBlobIO_roundTripAndEncrypted` (use `renderstore.NewLocal(t.TempDir())` wrapped in `NewEncryptingStore`; raw inner bytes differ from plaintext; identical content yields one stored object); `TestManifest_roundTripSorted`.
- [ ] **Step 2: Run** `go test ./internal/contentstore/ -v` → FAIL.
- [ ] **Step 3: Implement** the signatures above (JSON manifest, blob dedupe by existence check via `Read` returning nil).
- [ ] **Step 4: Run** → PASS. **Step 5: Commit** `feat(contentstore): hashing, manifests, encrypted blob I/O`.

### Task 3: Commit with CAS, conflicts, head/read/restore/delete

**Files:** Create `backend/internal/contentstore/store.go`, `store_test.go`.

**Interfaces:**
- Consumes: Task 1 `SnapshotIndex` (defined here as an interface satisfied by `*store.Store`: `SnapshotHead`, `AppendSnapshot`, `ListSnapshots`), Task 2 `blobIO`.
- Produces: `type Change struct{ Path string; Content []byte; BaseVer string; Delete bool }`; `type ConflictError struct{ Paths []string }` (implements `error`, detected with `errors.As`); `var ErrNotFound`; `func New(blobs renderstore.RenderStore, idx SnapshotIndex) *Store`; `(*Store).Commit(ctx, repoID string, changes []Change, author, message string, checkBaseVer bool) (seq int64, err error)`; `Head(ctx, repoID) (*Manifest, error)` (empty manifest with Seq 0 if none); `Manifest(ctx, repoID string, seq int64) (*Manifest, error)`; `ReadFile(ctx, repoID string, seq int64, path string) ([]byte, FileRef, error)` (seq 0 = head); `Restore(ctx, repoID string, seq int64, path, author string) (int64, error)` (path "" = whole repo; always a new snapshot); `DeleteRepo(ctx, repoID string) error` (enumerates every manifest from the index and deletes referenced blobs, then manifests).

- [ ] **Step 1: Failing tests** (fake index backed by a map, plus a failing-`RenderStore` wrapper):
  - `TestCommit_createsLinearSnapshots` (seq 1, 2; parent chain; `Ver` equals `GitBlobSHA`).
  - `TestCommit_noEffectiveChangeCreatesNoSnapshot` (same content, same `BaseVer`) returns existing head seq. **(Review Focus 4)**
  - `TestCommit_staleBaseVerConflicts` (409 semantics: `ConflictError.Paths == ["a.md"]`, nothing written); `TestCommit_deleteVsModifyConflicts`; `TestCommit_identicalCreateIsNoop`; `TestCommit_differentPathsBothSucceed` and same-path race: run two goroutines, exactly one nil error and one `ConflictError`. **(Review Focus 2)**
  - `TestCommit_crashBeforeHeadLeavesHeadIntact`: failing store errors on `putManifest`; head and readability of the previous snapshot unchanged. **(Review Focus 1)**
  - `TestCommit_checkBaseVerFalseSkipsCheck` (old-plugin grace).
  - `TestRestore_wholeRepoWritesNewSnapshot`, `TestDeleteRepo_removesBlobsAndManifests`.
- [ ] **Step 2: Run** → FAIL. **Step 3: Implement.** On `ErrSeqTaken` re-read head and retry the CAS up to 5 times, re-checking only the request's paths against the new head; blobs are written before the manifest and the index row last.
- [ ] **Step 4: Run** `go test ./internal/contentstore/ -race -v` → PASS. **Step 5: Commit** `feat(contentstore): linear snapshots with CAS and conflict detection`.

### Task 4: Resolver and wiring

**Files:** Modify `backend/internal/storageresolver/resolver.go`, `backend/internal/api/deps.go`, `backend/cmd/server/main.go`; Test `resolver_test.go`.

**Interfaces:** Produces `(*Resolver).ContentStoreFor(ctx, repoID string) (renderstore.RenderStore, error)` returning an `EncryptingStore` over the repo's destination (or a local `content` dir) with key prefix `content/`; `Deps.Content func(ctx, repoID) (*contentstore.Store, error)` constructing `contentstore.New(...)` with `deps.Store` as the index.

- [ ] **Step 1: Failing test** `TestResolver_contentStoreFor_localAndDestination` (same repo resolves to local when no destination; writes land under `content/`; values at rest are ciphertext).
- [ ] **Step 2-4:** run FAIL, implement (extend `storeSet`, add a local content dir config next to the render/asset dirs), run PASS. **Step 5: Commit** `feat(storageresolver): content store per repo destination`.

### Task 5: Native read paths, history and export

**Files:** Modify `backend/internal/api/files.go`, `data_files.go`, `router.go`; Create `snapshots.go`, `export.go` + tests.

**Interfaces:** Consumes `Deps.Content`. Produces routes `GET /api/repos/{id}/snapshots`, `GET /api/repos/{id}/snapshots/{seq}/files/*`, `POST /api/repos/{id}/restore` (body `{seq, path?}`, editor role), `GET /api/repos/{id}/export.zip?seq=` (reader role; streams `contentstore.Export(ctx, repoID, seq, w)`).

- [ ] **Step 1: Failing tests:** `TestListFiles_nativeServesHeadManifest` returns `[]model.FileEntry{Path, Content, SHA: ver}` identical in shape to git mode and never touches `deps.Cache` (nil Cache must not panic); `TestListDataFiles_nativeHonorsExtAndMaxBytes`; `TestSnapshots_listAndRead`; `TestRestore_requiresEditor`; `TestExportZip_containsAllHeadFiles`.
- [ ] **Step 2-4:** FAIL → implement `if repo.ContentBackend == "native"` branches (git branch unchanged) → PASS. **Step 5: Commit** `feat(api): native file listing, history, restore, export`.

### Task 6: Native sync

**Files:** Modify `backend/internal/api/sync.go`, `sync_test.go`.

**Interfaces:** Sync payload gains per-item `base_ver` on `files`, `assets`, `data_files`, and `deleted_paths` becomes accepted in two forms (`["a.md"]` legacy, or `[{"path":"a.md","base_ver":"..."}]`). Response keeps `commit_sha` as the string `seq` and adds `"seq": <int>`.

- [ ] **Step 1: Failing tests:** `TestSync_nativeWritesSnapshotAndNote` (note row, render blob, asset store and `note_snapshots.seq` set; `git_commit_sha` empty); `TestSync_nativeStaleBaseVer409` (body lists conflicting paths; nothing written, no note rows changed); `TestSync_legacyClientWithoutBaseVerAccepted`; `TestSync_nativeSkipsDiskGate` (no `deps.Cache`); `TestSync_returns503WhileMigrating`.
- [ ] **Step 2-4:** FAIL → native branch replacing `Cache.Sync` with `Content.Commit(..., checkBaseVer = any item carries base_ver)`; keep note/snapshot/render/asset handling and path validation as-is; map `*ConflictError` to 409 `{"error":"conflict","paths":[...]}` → PASS (existing git-mode sync tests unchanged and green). **Step 5: Commit** `feat(api): native sync with per-file conflict detection`.

### Task 7: Native comments

**Files:** Modify `backend/internal/api/wiki.go`, `pub.go`; tests in `wiki_test.go`, `pub_test.go`.

**Interfaces:** Reuse `gitcache.FormatComment`, `ParseComments`, `CommentsFilePath`, `SanitizeCommentName` (move to a `comments` helper package only if needed to avoid a gitcache import; do not delete from gitcache yet).

- [ ] **Step 1: Failing tests:** `TestAddComment_nativeAppendsSnapshotAsCommenter`; `TestAddComment_nativeConcurrentAllLand` (20 goroutines on one note → 20 parsed comments, zero 409s). **(Review Focus 3)**; `TestListComments_nativeReadsHeadFile`; guest/public path `handlePubComments` for native.
- [ ] **Step 2-4:** FAIL → native comment write is a read-modify-write of the companion file via `Content.Commit(..., checkBaseVer=false)` retried on CAS conflict; reads use `ReadFile(seq 0)` → PASS. **Step 5: Commit** `feat(api): native comments as repo files`.

### Task 8: Create and delete native repos

**Files:** Modify `backend/internal/api/admin.go` (`handleAdminCreateRepo`, `handleAdminDeleteRepo`), `admin_repo_storage.go`, tests.

- [ ] **Step 1: Failing tests:** `TestAdminCreateRepo_nativeWhenNoRemoteURL` (`content_backend='native'`, no clone, no credential required); `TestAdminDeleteRepo_nativeDeletesContent` (`DeleteRepo` called, rows gone); `TestAssignRepoStorage_rejectedForNative` (destination pinned in v1, 409 with clear message).
- [ ] **Step 2-4:** FAIL → implement (a request with empty `remote_url` creates a native repo; existing git creation unchanged) → PASS. **Step 5: Commit** `feat(api): create/delete native repos`.

### Task 9: Import from git (head and history)

**Files:** Create `backend/internal/api/import_native.go`, `import_native_test.go`; Modify `router.go`, `store/repo.go`.

**Interfaces:** `POST /api/admin/repos/{id}/migrate-native` body `{"history": bool, "max_commits": int}` (repo admin or instance admin via `requireRepoManage`); response `{"snapshots": n, "files": n}`. Internals: `importToNative(ctx, deps, repoID string, opts ImportOpts) (ImportResult, error)`. Uses a temp clone (full when `history`) using the repo's stored credentials, deleted afterwards. A package-level migrating set makes `handleSync` return 503 `repo is migrating`; the flag clears on completion or error.

- [ ] **Step 1: Failing tests** (use a local bare repo fixture, as `gitcache` tests do): `TestImport_headOnlyCopiesAllFileKinds` (notes, assets, data files, `-comments.md`); `TestImport_verifiesBlobSHAsAndFlips` (flag becomes `native` only after file count and per-file `ver` equal git's); `TestImport_withHistoryReplaysFirstParentCapped` (500 cap, author/message/time preserved, merge commit collapses); `TestImport_headMovedDuringCloneReimportsOnce`; `TestImport_symlinkSubmoduleCRLF` expects faithful conversion or failure with repo still `git` and no partial snapshots. **(Review Focus 5)**; `TestImport_blocksSyncWith503`; `TestImport_failureLeavesGitBackend`.
- [ ] **Step 2-4:** FAIL → implement (re-fetch and verify against the fresh remote head before the flip; set `content_backend` last; remote never modified) → PASS. **Step 5: Commit** `feat(api): one-time import of git repos into native storage`.
- [ ] **Step 6:** Add a bulk helper `POST /api/admin/repos/migrate-native` (instance admin; runs sequentially, reuses `repos.migration_status/total/done` for progress) with a test that two repos migrate and a failing one stays on `git` without stopping the rest.

### Task 10: Plugin changes

**Files:** Modify `obsidian-plugin/src/{client.ts,sync.ts,settings.ts,types.ts}`, `obsidian-plugin/manifest.json`, `package.json`, root `manifest.json`.

- [ ] **Step 1:** Send `base_ver` per file/asset/data file/deleted path, sourced from `settings.pullSHAs[repoId][path]` (empty for new files); update `client.sync` types for `{seq}` response and the 409 body.
- [ ] **Step 2:** On 409, show a Notice listing the conflicting paths and re-run the pull phase; no data is discarded locally. Add a vitest/jest test if the repo has a plugin test setup; otherwise cover by a manual check recorded in the task.
- [ ] **Step 3:** Remove git-credential settings UI and the "configure your git credential" 403 handling; keep the pull-SHA cache format unchanged so installed plugins need no re-baseline.
- [ ] **Step 4:** Bump the version in all three manifests; build with the plugin's existing build command and confirm it compiles. **Commit** `feat(plugin): base_ver conflict detection, drop git credential UI`. The release is published by pushing the version tag (owner's call, not part of this task).

### Task 11: Frontend, docs, build

**Files:** Modify `frontend/` repo-create form and repo admin view, `README.md`.

- [ ] **Step 1:** Create-repo form: remote URL optional ("leave empty for PubObs-hosted storage"); admin repo view shows backend and a "Migrate to PubObs storage" action (head only / with history) with progress.
- [ ] **Step 2:** README: new storage model, how to migrate, and the **operator must back up the server key (`storage_settings.asset_encryption_key`) and the SQLite DB off-server; losing both makes S3 content unrecoverable** (owner decision: documented, not automated). Mention `export.zip`.
- [ ] **Step 3:** From `backend/`: `make build`, `go test ./...`, then commit the rebuilt `backend/bin/` binaries with the frontend. Verify `go vet ./...` is clean.
- [ ] **Step 4: Commit** `build: native repo storage (UI, docs, rebuilt binaries)`. Pushing to `origin/main` is required before the VPS updater sees it; do not push without the owner's go-ahead.

---

## Self-review notes

- Spec coverage: data model (T1-3), sync/conflicts (T3, T6), files/data files (T5), comments (T7), history/restore/export (T5), delete (T3, T8), access control (reuses existing role checks in every handler), migration incl. history, verification, lock, rollback by flag (T9), plugin (T10), docs/key backup (T11), destination pinned (T8). Phase 4 intentionally excluded.
- Rollback: until phase 4, `SetContentBackend(repoID, "git")` restores git behaviour; add that as an admin-only endpoint only if the owner asks.
