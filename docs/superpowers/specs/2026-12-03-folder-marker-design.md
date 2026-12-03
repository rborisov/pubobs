# Synced-folder marker (`.pubobs`) — design

Status: draft for approval · Date: 2026-12-03 · Scope: Obsidian plugin only (0.4.1), no backend change.

## Intent

Any vault folder can be mapped to a PubObs repo. Today the mapping is only a path
string in the plugin settings (and a `folder_mappings` row on the server). Nothing
stops a user mapping a subfolder of an already-synced folder (its notes then go to
two repos), and renaming or moving a mapped folder silently breaks the mapping.

Add a plugin-maintained marker file inside every synced folder so that:

1. creating a mapping is verified against existing synced folders (no nesting, no
   second repo on the same folder);
2. the folder keeps its identity when renamed or moved;
3. the marker is restored if the user edits or deletes it.

## Goals / non-goals

Goals: nesting guard, rename/move-safe identity, self-healing marker, duplicate
(copied folder) detection, bootstrap of a second device from a marker already
present in a synced vault.

Non-goals: server-side enforcement; several folders per repo (mappings stay
`repoId → one folder`); mapping the whole vault; changing what is synced.
Anti-goal: the plugin must never sync a folder it cannot positively identify, and
must never delete user notes while repairing markers.

## Approaches considered

- **A (chosen)** marker = identity, settings = cache. Rename-safe, works offline,
  no server change; costs a vault scan.
- B settings = identity, marker = guard only. Simpler, but not rename-safe outside
  Obsidian and cannot tell a copy from the original.
- C server-assigned folder id. Cross-device exclusivity, but needs a backend
  release; more than asked.

## Design

### Marker file

`<folder>/.pubobs`, JSON, written and read through `app.vault.adapter` (Obsidian
does not index dot-files, so the vault API cannot see it):

```json
{ "v": 1, "repo_id": "<uuid>", "folder_id": "<uuid>", "repo_name": "Wiki" }
```

`folder_id` is generated when the mapping is created and is the identity key;
`repo_id` and `repo_name` are informative and are rewritten from settings if wrong.
The marker is never synced: it is not a note, is not in the data-file extension
allowlist, and the sync scan keeps ignoring dot-files.

### Settings

`RepoMapping` gains optional `folderId`. Older mappings without it are upgraded the
first time they sync (id generated, marker written).

### Scan

`findMarkers()` walks the vault with `adapter.list` from the root, skipping dot
folders (`.obsidian`, `.git`, …), and returns every valid marker with its folder
path. Result is cached; it is recomputed on plugin start (after layout ready), on
vault `rename`/`delete`/`create` events for folders (debounced), when a mapping is
created, and as the fallback step of a sync check.

### Creating a mapping (folder picker / path field)

Before accepting a folder `C`, reject with a clear notice if:

- `C` is, is inside, or contains (any depth) a folder mapped to another repo or
  holding a marker with another `folder_id`; or
- `C` holds a marker naming a different repo ("already synced to repo X").

If `C` holds a marker for the same repo, adopt its `folder_id`. Otherwise generate
one. Then write the marker, save settings, upsert the server mapping (existing call).

### Verification before every sync of repo R (mapping path P, folder id F)

1. Read `P/.pubobs`. Valid and `folder_id == F`: rewrite only if `repo_id` or
   `repo_name` is wrong; continue.
2. Otherwise scan for markers with `folder_id == F`:
   - none and `P` exists → restore the marker at `P`; continue. If `P` holds a
     marker with another `folder_id`, stop: "folder belongs to another sync".
   - none and `P` is gone → stop: "folder missing, pick a folder in settings".
   - exactly one at `Q ≠ P` → folder was moved or renamed: update mapping path (and
     server mapping), notify, continue.
   - two or more → duplicate (copied folder): stop for R, notice naming the paths.
3. Any marker that is an ancestor or descendant of another marker blocks sync for
   the repos involved (guards a marked folder copied into a synced folder).

Settings own the identity in one conflict case: a marker at `P` with `folder_id == F`
but the wrong `repo_id` is treated as damaged and rewritten.

### Device bootstrap

If the vault arrives from another device (Obsidian Sync, iCloud, …) markers come
with it. During `refreshRepoList`, a repo with no `vaultFolder` that has exactly one
marker for its `repo_id` gets that folder and `folder_id` adopted automatically. A
mapping whose settings `folderId` is absent adopts the marker's.

### Resolving duplicates (settings UI)

The repo's settings row shows the conflict with both paths and a "Use this folder"
button per path. After confirmation the plugin points the mapping at the chosen
folder and deletes the marker of the other (the marker only; notes are untouched).

### Removing a mapping

Clearing a mapping's folder, or `refreshRepoList` dropping a repo that no longer
exists on the server, removes that folder's marker if its `folder_id` matches, so a
stale marker cannot block later reuse.

## Constraints

- Plugin version 0.4.1 in `obsidian-plugin/manifest.json`, `package.json` and root
  `manifest.json`; ships via version tag after the backend is unaffected (no server
  change).
- Obsidian mobile: scanning uses the adapter only, no Node APIs.
- Logic lives in a new `src/folders.ts` (pure functions over a small adapter
  interface) so it is unit-testable; `sync.ts`, `main.ts`, `settings.ts` call it.

## Left to the builder

Debounce interval, exact notice wording, whether the scan result is persisted
between sessions (not required), jest mock shape for the adapter.

## My calls (please check)

- Marker name `.pubobs` and JSON format with `v:1`.
- Duplicate resolution deletes the losing marker (not any notes) after a confirm.
- Marker removal when a mapping is cleared or its repo disappears.
- Sync is blocked (not best-effort) whenever identity is ambiguous.
