# Native repository storage (replace git remotes with an S3 snapshot store)

**Date:** 2026-12-02
**Status:** Draft for approval. No code accompanies this document.
**Builds on:** `2026-07-06-s3-storage-design.md`, `2026-07-07-per-repo-storage-design.md`, `2026-07-08-server-side-git-removal-design.md` (this is the "Decision 1" it left open).

## 1. Intent and why

Today a PubObs "repo" is a pointer to a git repository the *user* owns on a host PubObs does not control (GitHub, GitLab, Gogs, bare). PubObs clones it, writes to it, and pushes to it. That makes repositories hard to maintain, mainly because of:

- **Credentials and remotes.** Each provider has its own auth (tokens, passwords, SSH, OIDC-ish flows) and its own storage and rate-limit model. We carry per-user git credentials (`repo_user_credentials`, strict mode), credential redaction, push-error classification, and rate-limit pacing for migrations.
- **Data in several places.** Raw markdown lives only in the remote git repo plus a disposable server-side clone. Renders and assets live in the render/asset stores. Comments live in git as `-comments.md` files. Metadata lives in SQLite.
- **Disk pressure** from server-side clones (`gitcache`, eviction job, disk-crit sync gate).

**Decision (the owner's):** PubObs stores all repository content itself in S3, with a simple linear version history instead of git. The plugin talks only to PubObs with one PubObs credential. Nobody pushes to repos with plain git, so git compatibility is not a goal.

**The "why" in one line:** one place for all data, one credential, no per-provider behaviour, and a user-owned repo that only that user (plus people they grant roles to) controls.

## 2. Goals, non-goals, anti-goals

**Goals**
- Repo content (markdown, assets, data files, comments) is stored in S3 under a per-repo prefix; history is a linear chain of immutable snapshots.
- The Obsidian plugin syncs with only a PubObs token. No git credential UI, no remote URL.
- Access is enforced by PubObs roles (existing `repo_access`: reader / commentator / editor / admin; creator is admin/owner). S3 credentials never leave the server.
- **All data already in git is kept or converted, never lost.** Existing repos keep working unchanged until they are migrated; migration is per repo, loses no files (markdown, assets, data files, comments), and can optionally carry over commit history as snapshots.
- Remove `gitcache`, the eviction job, git credential storage and strict mode, push-error handling, and the disk-crit sync gate.

**Non-goals**
- Branches, merges, diffs of arbitrary revisions, blame, rebasing.
- Preserving branches or non-linear history on migration. Only the default branch's first-parent chain can be converted into linear snapshots (see §5.4).
- Git wire compatibility (`git clone`/`push` against PubObs).
- Direct-to-S3 access for users (presigned URLs, per-user IAM) in v1.
- A history/restore UI in v1 (API only; see §6).
- NFS backend. The `RenderStore` interface keeps the local backend for dev/tests, but S3 is the supported production store.

**Anti-goals (would make this a failure even if it works)**
- Lock-in: a user must be able to download their whole repo (head, and any snapshot) as a zip.
- Silent data loss on concurrent sync: a stale writer must be rejected or merged explicitly, never overwrite.
- A second, separate storage system for content. Reuse the existing store/destination/resolver machinery.

## 3. Constraints

- Backend is Go + SQLite, deployed as a prebuilt binary (`backend/bin/`, committed). Frontend is `go:embed`'d, so any change needs `make build` and a binary commit. The VPS updater clones `origin/main`, so changes must be pushed to deploy.
- Reuse `internal/renderstore` (`RenderStore`, S3/local, `EncryptingStore`), `storageresolver` (per-repo destination), and the existing S3 destinations admin UI and migration cycle.
- Render blobs are client-side encrypted (server never decrypts); assets are server-side AES-GCM via `EncryptingStore`. Markdown sources and manifests are new content classes and **must also be encrypted at rest** by the server-held key (same mechanism as assets), since git previously held raw markdown in plaintext on the remote.
- S3 compatibility varies (MinIO, R2, etc.): do not depend on S3 conditional writes or object versioning. Serialize writers in SQLite.
- Obsidian plugin installs in the field remember per-file git blob SHAs from the old protocol.

## 4. Approaches considered

| | A. Native snapshot store (chosen) | B. Self-hosted git on the volume | C. Plain S3 + bucket versioning |
|---|---|---|---|
| Credentials | One PubObs token | PubObs-issued git creds | One PubObs token |
| Keeps git compat | No | Yes | No |
| Ops burden | Lowest (no git, no clones) | Highest (run a git server, git does not suit S3) | Low |
| Consistent restore to "version N" | Yes (manifest) | Yes | Awkward (per-object versions) |
| Code churn | Largest | Smallest | Medium |

**A was chosen** by the owner, with S3 as the store, and plain-git pushes explicitly not needed. B keeps the maintenance burden that motivated this work. C cannot give atomic multi-file versions.

## 5. Design

### 5.1 Data model

**S3 layout** (per repo, through the repo's resolved destination; keys relative to the repo):
- `blobs/<sha256>`: file content (markdown, assets, data files, comment files), AES-GCM encrypted with the server key. Content-addressed per repo (not global), so deleting a repo deletes its blobs and nothing leaks across repos.
- `snapshots/<seq>.json`: immutable manifest for snapshot `seq`: `{seq, parent, author, message, created_at, files: [{path, sha256, size, ver}]}`. Encrypted the same way.

**SQLite** (new `repo_snapshots`): `(repo_id, seq, parent_seq, author_user_id, message, created_at, file_count)` with `UNIQUE(repo_id, seq)`. The repo's head is `MAX(seq)`. Appending uses compare-and-swap: insert `seq = expected_head + 1`; a unique-constraint failure means another writer won. The index is rebuildable from the manifests in S3.

**`repos` table:** drop `remote_url`, `encrypted_creds`, `default_branch`, `local_path`, `cloned_at`, `last_used_at`. Add `content_backend TEXT NOT NULL DEFAULT 'git' CHECK (... IN ('git','native'))` as the per-repo migration flag, removed in the final phase. Drop `repo_user_credentials`, strict-mode settings, and `note_snapshots.git_commit_sha` (replace with the snapshot `seq`).

**Per-file version id (`ver`):** keep reporting the **git blob SHA-1** (`sha1("blob <len>\0"+content)`) to the plugin as each file's version id, in the same format `GET /api/repos/{id}/files` returns today. Installed plugins already remember these and diff against them, so no client re-baseline is needed. Storage is keyed by sha256; `ver` is only the compare token. It is computed **once at write time** (for every file kind: markdown, assets, data files, comment files, using the same rule on the raw bytes) and stored in the manifest, so `GET /files` never re-hashes. The server does not verify any client-supplied hash today and still will not. *(My call; see §8.)*

### 5.2 Operations

- **Sync (`POST /api/repos/{id}/sync`)**: same payload as today (`files`, `assets`, `data_files`, `deleted_paths`), plus, for each file and deleted path, `base_ver` (the `ver` the client last pulled or pushed for that path, or empty for "new"). The server validates paths (existing `validRepoPath`), writes new blobs, builds the new manifest = head manifest + changes - deleted, writes the manifest, then appends the snapshot row with CAS. Existing note/snapshot/render-store/asset-store handling stays; only the git write is replaced. The response returns the new `seq` where it returned a commit SHA.
  - **Conflict rule (per file, for all clients):** a write is accepted only if the head manifest's `ver` for that path equals the request's `base_ver` (absent in head and empty `base_ver` = new file). Otherwise the whole request fails with 409 listing the conflicting paths, and nothing is written. Specific cases: delete vs modify of the same path is a conflict; two writers creating the same path with identical content is a no-op, not a conflict; unrelated paths never conflict, so two writers touching different files both succeed (the CAS on the head row is retried against the fresh head, re-checking only the paths in the request). The plugin's pull phase then resolves the 409.
  - **Old plugins** that send no `base_ver` are accepted for one release as "no check" (a documented, temporary exposure: every sync already runs the pull phase first, which narrows the window). After that release, requests without `base_ver` are rejected with an upgrade message.
  - **Comment appends from the web reader** are a server-side read-modify-write of the companion file against the current head, retried on CAS failure, and **never return 409 to the commenter**.
- **List files (`GET /api/repos/{id}/files`)** and data files: served from the head manifest plus blob reads, with no clone. Same response shape.
- **Comments:** keep the `{note}-comments.md` companion-file format (Obsidian shows them as backlinks) but store them as repo files. Adding a comment from the web reader appends a snapshot authored as the commenter. Reads come from the head manifest. Retention (see §6) bounds snapshot growth from comments.
- **History API (read-only in v1):** `GET /api/repos/{id}/snapshots` (list), `GET .../snapshots/{seq}/files/{path}` (read), `POST .../restore {seq, path?}` (restore a file or the whole repo **by writing a new snapshot**, so history stays linear).
- **Export:** `GET /api/repos/{id}/export.zip?seq=` streams head (or a snapshot) as a zip.
- **Delete repo:** delete the prefix (blobs + manifests) and rows.

### 5.3 Access control

All access is through the PubObs API with the existing role checks. S3 keys are server-only. "User has full control of their repo" means: the creator is repo admin; they alone grant roles; nobody else (including other users) can read or write the prefix. Instance admins keep the existing admin override.

### 5.4 Migration from git

Existing repos stay on `content_backend = 'git'` and keep working exactly as today until migrated, so nothing breaks while you convert them one at a time. Per repo, an admin-triggered (and optionally bulk) **one-time import**: clone once to a temp dir using the repo's *existing* stored credentials (reusing the current import code in `importRepoFromGit` / `Cache.ListFiles`), convert, flip `content_backend` to `native`, delete the temp clone. Two modes, chosen at import time:
- **Head only (default):** all tracked files at the current head, including assets, data files and existing `-comments.md` files, become snapshot 1 (author = repo owner, message "Imported from <remote>").
- **With history:** do a full (non-shallow) clone and replay the default branch's first-parent commits oldest-first, one snapshot per commit, keeping each commit's author, message and timestamp. Merge commits collapse to a single snapshot and other branches are not imported. History import is capped (default: most recent 500 commits, configurable) so a huge repo cannot exhaust disk or time.

The repo is **write-locked during import** (syncs return 503 "repo is migrating"; reads keep working from git). Immediately before the flip the importer re-fetches the remote and verifies against that *current* remote head; if the head moved during the clone it re-imports once, then fails. History mode writes one full manifest per replayed commit (accepted: import-time cost is bounded by the 500-commit cap), and verification covers the head only. Existing `note_snapshots` rows keep their legacy `git_commit_sha` (column kept until phase 4, nullable) and gain a nullable `seq`; there is no backfill, and new syncs fill `seq`. Import may be started by the repo's admin or an instance admin. A repo whose credentials no longer work cannot be imported; the admin may archive it (export-only) or recreate it as an empty native repo, and phase 4 requires every repo to be native or archived. Verification before the flip: file count and per-file git blob SHA of the head manifest must equal the git head's, otherwise the import fails and the repo stays on `git`. Note rows, render blobs and comments already in PubObs's DB/stores are untouched, since they never lived only in git. Rollback is trivial until phase 4: set `content_backend` back to `git`. The remote is **not modified or deleted**; it stays as the user's own backup. After all repos are native, the final phase deletes git code, columns, tables, settings and the plugin's credential UI.

### 5.5 Plugin changes

Remove git-credential settings and the strict-mode "configure your git credential" handling; send `base_seq`; handle 409 conflict paths by re-running the pull phase and surfacing a Notice. Plugin ships by version tag (CI builds the BRAT release); keep the root `manifest.json` in sync on the version bump.

### 5.6 Phasing

1. **Store + service.** Snapshot store (blob/manifest/CAS), `repo_snapshots`, `content_backend`, export, history API, with tests against the local and fake-S3 backends. No behaviour change for `git` repos.
2. **Native read/write paths.** For `native` repos: sync, files, data files, comments, delete, export. `git` repos untouched. New repos are created `native` with no remote.
3. **Import + migrate.** Import-from-git per repo and bulk, with progress in the admin UI; plugin release with `base_seq` + conflict handling.
4. **Remove git.** Delete `gitcache`, eviction job, credential store/endpoints/strict mode, disk-crit gate, the `repos` git columns, `content_backend`, plugin credential UI, and update README/installer notes. Only after every repo is `native`.

## 6. Left to the builder

- Exact manifest/JSON schema and S3 key spelling details; manifest compaction if large repos make per-snapshot manifests heavy (e.g. delta manifests with periodic full ones).
- **Snapshot retention and blob garbage collection:** v1 may keep everything and only delete on repo delete; design a thinning policy (e.g. thin comment-only snapshots after N days) and mark-and-sweep of unreferenced blobs if growth warrants.
- Admin-UI shape for creating a native repo (no remote URL field) and for the bulk-migration progress view.
- Whether a minimal history/restore view is added to the web UI or the plugin after v1.
- Error mapping for S3 failures during sync (retry vs fail the request), and write ordering so a crash never leaves a head pointing at a missing blob (blobs and manifest first, head row last).

- Streaming vs buffering for large syncs and `export.zip`. Keep today's file-size and payload limits; no new limits are introduced by this design.

**Destination moves:** in v1 a native repo's S3 destination is pinned (the admin UI disables changing it for native repos); extending the destination migration cycle to move `blobs/` and `snapshots/` is a later follow-up.

## 7. Risks

- **Plugin/server version skew:** old plugins send no `base_seq` and rely on git SHAs; mitigated by keeping `ver` in git-blob-SHA format and treating a missing `base_seq` as "head".
- **Comment churn** growing snapshots/manifests in busy repos; mitigated by retention work in §6.
- **Loss of the git remote as an independent copy:** after migration the S3 prefix is the only copy; mitigated by export, and by the destination bucket's own backup/versioning (operational, not code).
- **SQLite as head authority:** losing the DB loses the head pointer. The index is rebuildable from manifests, so recovery is a scan, not data loss.

**Decision (owner): key backup is documented, not automated.** The server key (`storage_settings.asset_encryption_key`) is the only way to read repo content in S3; losing it together with the DB makes the content unrecoverable. v1 ships no backup feature. Instead the README and installer notes must state plainly that the operator has to back up the key and the SQLite DB, and say how (copy the key row/DB file, store it off-server). The zip export is the user-level safety net.

## 8. My calls (not yet confirmed by the owner)

1. Keep git-blob SHA-1 as the plugin-visible per-file `ver`.
2. Path-level merge on stale `base_seq`, 409 on true conflicts.
3. Comments remain companion files, written as snapshots.
4. Server-side encryption of markdown and manifests with the existing server key.
5. Remote repos are left untouched after import.
6. NFS is not supported as a production backend (local backend remains for dev/tests).
7. Per-file `base_ver` as the conflict rule (replacing a repo-level `base_seq`), with the edge-case rules in §5.2 and a one-release grace for old plugins.
8. Write-lock during import, re-verify against the fresh remote head, no backfill of `note_snapshots`, unmigratable repos archived or recreated.
9. Native repos' destination is pinned in v1.
