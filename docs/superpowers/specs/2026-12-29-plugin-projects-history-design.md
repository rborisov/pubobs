# Plugin: project management and file history

Date: 2026-12-29. Status: draft for approval.

A "project" is what the server calls a repo. A "version" is a snapshot in the
native content store. "Git project" = `content_backend = 'git'`; "PubObs
project" = `content_backend = 'native'`.

## 1. Intent

Make the Obsidian plugin usable on its own for everyday work: managing
projects, and seeing and recovering earlier versions of a file, without going
to the web UI.

## 2. Goals, non-goals, anti-goals

Goals
- Create, edit and unlink projects from the plugin.
- Per-file history in the plugin: list versions, read an old one, see the diff
  against the local file, restore it.
- A way to rebuild history data from storage after database trouble.

Non-goals (this round)
- Deleting projects, access grants, storage settings, or creating git projects
  from the plugin. These stay in the web UI.
- History for git projects (the server keeps a shallow clone). Git remotes are
  to be removed later, separately.
- Restoring deleted files, rolling back a whole project, history of images and
  other attachments, following renames (history starts at the rename).
- Recovery after total loss of the database (see 5.4).

Anti-goals
- Losing unsynced local edits without a warning.
- Any plugin action that deletes server content as a side effect.

## 3. Constraints

- Go + SQLite backend; web UI is embedded in the server binary, so frontend or
  backend changes need `make build` and rebuilt binaries. Plugin ships by tag;
  root `manifest.json` stays in sync on a version bump.
- A new plugin may talk to an older server: on 404 from a new endpoint, say the
  server needs updating.
- S3 is rate limited by the provider; avoid per-version reads on the hot path.
- Schema changes follow the additive style in `internal/db/db.go`.

## 4. Approaches

For finding the versions in which one file changed:

- A. Index in SQLite, written at each commit, filled once for old versions.
  Fast; one more table.
- B. Compare manifests from S3 on request. No schema change; one S3 read per
  version, slower as a project grows.
- Comparing in the plugin was rejected: same reads plus a round trip each.

**Chosen: A, with B kept as the repair path** (owner's choice): the same
manifest walk rebuilds the index on demand, for disaster cases.

## 5. Design

### 5.1 Server: history index

- Table `snapshot_changes(repo_id, seq, path, kind)`, kind =
  `added|modified|deleted`, indexed by `(repo_id, path, seq)`.
- `repo_snapshots` gains `indexed INTEGER NOT NULL DEFAULT 0`.
- A commit records its changes against the head it was built on (compare
  `ver`), and marks the row indexed. A failure to index never fails the commit;
  the row stays unindexed.
- A history request first indexes any unindexed snapshots of the repo. This
  covers existing data and failed writes; no boot-time job. The first request
  on a large project may be slow.
- Deleting a repo deletes its index rows.

### 5.2 Server: endpoints

- `GET /api/repos/{id}/history?path=&limit=&before=` (reader; PubObs projects
  only): newest first, `{seq, kind, author_name, message, created_at}`, only
  versions where `path` changed. `author_name` is the user's name, else email.
  Default limit 50, max 200.
- Old content: existing `GET /api/repos/{id}/snapshots/{seq}/files/{path}`.
- `POST /api/repos/{id}/history/rebuild` (editor or higher): see 5.3.

### 5.3 Rebuild from storage

- Reads manifests from storage for seq 1, 2, 3…, then recreates the index.
- Also recreates missing `repo_snapshots` rows, keeping the manifest's author
  string. Gaps at or below the highest recorded seq are always filled. Above
  it: two or more manifests mean real lost history and all are adopted (this
  changes the project's current content, which is the point); a single one is
  left alone, as it may be a commit that failed halfway. With no rows at all,
  everything is taken. The walk stops after several consecutive misses.
- Safe to run repeatedly; runs under the repo's commit lock; returns how many
  versions it read and restored.
- Web UI: a "Rebuild history" button on the project page (owners and admins)
  and on the dashboard card (editors), PubObs projects only, with the result or
  error shown. The plugin has no button for it.

**Protecting newer versions.** Today a commit that finds a manifest at head+1
overwrites it as a failed commit's leftover. After a database restore that
would destroy real versions. Change: in that case also look for head+2; if it
exists, or the lookup fails, refuse the commit without writing anything and
answer with an error telling the user to run "Rebuild history". This covers
sync, comments and restore. The plugin and web UI show the message as is.
The extra read happens only on such a collision.

### 5.4 Limit of recovery (document in README)

Stored content is encrypted with a key that lives only in the database. Rebuild
repairs history data while the database, key included, still exists. It cannot
help if the database is lost; the README's backup instructions remain the
protection for that. Two more limits after restoring an older backup: if
storage is only one version ahead, that version is lost at the next save, and
projects created after the backup are not brought back.

### 5.5 Plugin: history

- Command "Show file history" and a file context-menu item, for notes and data
  files under a linked folder that have been synced. Otherwise explain why:
  not synced yet, or git project.
- A modal: version list (date, author, current marked), then for the selected
  version a line diff from that version to the local file, with a toggle to read
  the old text. "Show more" pages back. Entries of kind `deleted` are listed but
  not restorable.
- Restore writes the old text into the local file. The next sync publishes it
  as a new version and re-renders the page. The server's restore endpoint is
  not used.
- If the file has unsynced edits, Restore first asks for confirmation, saying
  they will be lost.

### 5.6 Plugin: projects

Settings tab, one row per project, with the existing folder picker.

- **New project** (shown when `/api/me` has `is_instance_admin` or `is_admin`):
  name and vault folder; `POST /api/admin/repos` with name only, then refresh
  and link the folder. If linking fails, the project stays and the row shows it
  unlinked, with the reason.
- **Edit** (instance admin, project owner, or `is_admin` with role `admin`,
  matching `requireRepoManage`): name and guest access, using the existing
  endpoints. For a git project, send remote URL and branch unchanged and
  credentials blank. A server without the fix in 5.7 would erase the
  credentials, so `/api/me` gains `features: ["keeps_blank_git_credentials"]`
  and the plugin disables renaming a git project when it is absent, saying the
  server needs updating (guest access stays editable). (Builder-check call.)
- **Unlink**: confirm, release the folder marker, and clear that project's
  sync state (`syncHashes`, `pullSHAs`, `noteKeys`). Server and notes are
  untouched; the project stays listed.

### 5.7 Two existing bugs fixed as part of this

1. `PUT /api/admin/repos/{id}` overwrites a git project's credentials with the
   request's values even when blank, although the web UI says blank keeps them.
   Fix: a blank username or password keeps the stored one. An empty name is
   rejected; an empty remote URL or branch on a git project keeps the stored
   one.
2. Releasing or changing a project's folder in the plugin keeps the old sync
   state, so linking another folder makes the next sync treat every previously
   synced file missing there as deleted, and delete it on the server. Fix:
   clear the sync state on release and when the user picks a different folder.
   A folder that is moved or renamed (followed by its marker) keeps its state.
   Relinking the same files is safe: identical files are adopted, differing
   ones get a conflict copy.

## 6. Tests

- Backend: index on commit (add, modify, delete, no-op), lazy indexing of old
  snapshots, path filter and paging, roles and git-project refusal, rebuild
  (lost index, lost rows, one and several manifests above head), refused commit
  when storage is ahead, credential preservation.
- Plugin (jest): history eligibility, diff, unsynced-edit detection, state
  clearing on unlink and folder change (including no deletions on the next
  sync), button visibility rules, old-server message.

## 7. Left to the builder

Exact wording and layout, the diff library (bundled by esbuild) or own diff,
how the plugin code is split into files, Go type names. Suggested order: the
two bug fixes, then server history, then plugin history, then project
management.
