# Synced-folder marker (`.pubobs`) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every vault folder synced by PubObs carries a plugin-maintained `.pubobs` marker that blocks nested/duplicate mappings, survives folder renames/moves, and is restored if damaged.

**Architecture:** Pure marker logic in `src/folders.ts` (over a tiny `MarkerFS` interface that Obsidian's `app.vault.adapter` satisfies), a stateful `FolderGuard` in `src/folderguard.ts` that owns settings/server side effects, then wiring into `SyncManager`, `main.ts` and the settings tab. Plugin-only; no backend change.

**Tech Stack:** TypeScript, Obsidian plugin API, jest (`npm test` in `obsidian-plugin/`), esbuild (`npm run build`).

**Spec:** `docs/superpowers/specs/2026-12-03-folder-marker-design.md` (binding authority).

## Global Constraints

- Marker path is `<folder>/.pubobs`; JSON `{"v":1,"repo_id":string,"folder_id":string,"repo_name":string}`; `folder_id` is the identity key.
- Read/write markers only through the adapter (`list/exists/read/write/remove`), never Node APIs (mobile).
- The marker is never synced; notes are never deleted by marker repair.
- Sync is blocked (Notice, no network call) whenever a folder's identity is ambiguous.
- Mapping stays `repoId → one folder`; empty `vaultFolder` still means "not set".
- Version `0.4.1` in `obsidian-plugin/manifest.json`, `obsidian-plugin/package.json` and root `manifest.json`.
- Existing 153 plugin tests keep passing; `SyncManager`'s existing constructor call shape keeps working (new parameter optional).
- Commit by explicit path; trailer `Co-Authored-By: Claude Sonnet 5.5 <noreply@anthropic.com>`; do not push or tag.

## Review Focus

- Folder renamed while Obsidian was closed → mapping follows the marker on next start/sync.
- Marker file hand-edited into invalid JSON, deleted, or given the wrong `repo_id` → restored, sync continues.
- Folder copied (same `folder_id` twice) → sync blocked for that repo, neither marker silently overwritten.
- Subfolder or parent of a synced folder chosen for another repo → refused with the owning repo named.
- Legacy mapping (no `folderId`) whose folder is nested inside another mapped folder → blocked, not marked.
- Second device whose vault already contains markers → adopts them without user action.

---

### Task 1: Marker logic (`src/folders.ts`)

**Files:**
- Create: `obsidian-plugin/src/folders.ts`
- Test: `obsidian-plugin/tests/folders.test.ts`

**Interfaces:**
- Consumes: `RepoMapping` from `src/types.ts`.
- Produces (exported):
  - `MARKER_NAME = '.pubobs'`
  - `interface Marker { v: 1; repo_id: string; folder_id: string; repo_name: string }`
  - `interface FoundMarker { path: string; marker: Marker }` — `path` is the folder path, no leading/trailing slash
  - `interface MarkerFS { list(dir: string): Promise<{files: string[]; folders: string[]}>; exists(p: string): Promise<boolean>; read(p: string): Promise<string>; write(p: string, data: string): Promise<void>; remove(p: string): Promise<void> }`
  - `parseMarker(text: string): Marker | null` (null on invalid JSON, wrong `v`, or missing/empty string fields)
  - `serializeMarker(m: Marker): string`
  - `newFolderId(): string`
  - `findMarkers(fs: MarkerFS): Promise<FoundMarker[]>` — walks from `''`, skips folders whose name starts with `.`, ignores unparsable markers
  - `pathRelation(a: string, b: string): 'same' | 'inside' | 'contains' | 'apart'` — how `a` relates to `b`; compare on whole path segments (`Notes/ab` is `apart` from `Notes/a`)
  - `checkCandidate(candidate: string, found: FoundMarker[], mappings: Record<string, RepoMapping>, selfRepoId: string): { ok: true; adopt?: Marker } | { ok: false; reason: string }` — rejects when `candidate` is same/inside/contains a folder mapped to another repo or holding another repo's marker (reason names that repo); returns `adopt` when the candidate itself holds a marker for `selfRepoId`
  - `type SyncDecision = { kind: 'ok'; rewrite: boolean } | { kind: 'restore' } | { kind: 'moved'; to: string } | { kind: 'blocked'; reason: string; duplicates?: string[] }`
  - `decideSync(repoId: string, mapping: RepoMapping & { folderId: string }, found: FoundMarker[], folderExists: boolean): SyncDecision` implementing the spec's "Verification before every sync" steps 1–3 (the file read at `P` is represented by `found`; a marker at `P` with matching `folder_id` and wrong `repo_id`/`repo_name` ⇒ `rewrite: true`).

- [ ] **Step 1: Write failing tests** in `tests/folders.test.ts` with an in-memory `MarkerFS` helper. Required cases (name → assertion):
  - `parseMarker rejects bad input` → `parseMarker('{')`, `'{"v":2,...}'`, missing `folder_id` all `null`; round-trips via `serializeMarker`.
  - `findMarkers skips dot folders` → marker under `.obsidian/x` not returned; marker under `Notes/Wiki` returned with `path === 'Notes/Wiki'`.
  - `pathRelation uses whole segments` → `('Notes/ab','Notes/a') === 'apart'`, `('Notes/a/b','Notes/a') === 'inside'`, `('Notes','Notes/a') === 'contains'`.
  - `checkCandidate` → rejects child of another repo's folder with reason containing that repo's name; rejects a parent; accepts an unrelated folder; returns `adopt` for a folder holding its own repo's marker; accepts own current folder (`selfRepoId` mapping excluded).
  - `decideSync` → `ok/rewrite:false` for matching marker at `P`; `rewrite:true` for wrong `repo_id`; `restore` when none found and folder exists; `blocked` when none found and folder gone; `moved` with `to` when exactly one match elsewhere; `blocked` with both paths in `duplicates` for two matches; `blocked` when a different-`folder_id` marker is nested above/below `P`; `blocked` when `P` itself holds a different `folder_id`.
- [ ] **Step 2: Run** `cd obsidian-plugin && npx jest tests/folders.test.ts` — Expected: FAIL (module missing).
- [ ] **Step 3: Implement** the exports above in `src/folders.ts`. `newFolderId` uses `crypto.randomUUID()`.
- [ ] **Step 4: Run** the same command — Expected: PASS; also `npx tsc --noEmit -p tsconfig.json` clean.
- [ ] **Step 5: Commit** `git add obsidian-plugin/src/folders.ts obsidian-plugin/tests/folders.test.ts` — `feat(plugin): marker logic for synced folders`.

---

### Task 2: `FolderGuard` (`src/folderguard.ts`)

**Files:**
- Create: `obsidian-plugin/src/folderguard.ts`
- Modify: `obsidian-plugin/src/types.ts` (add `folderId?: string` to `RepoMapping`)
- Test: `obsidian-plugin/tests/folderguard.test.ts`

**Interfaces:**
- Consumes: everything exported by Task 1; `PubObsSettings`; `BackendClient.upsertFolderMapping(repoId, vaultFolder, subfolder): Promise<void>`.
- Produces: `class FolderGuard`
  - `constructor(fs: MarkerFS, settings: PubObsSettings, saveSettings: () => Promise<void>, upsertMapping: (repoId: string, folder: string, subfolder: string) => Promise<void>, notify: (msg: string) => void)`
  - `scan(): Promise<FoundMarker[]>` (cached), `invalidate(): void`
  - `claim(repoId: string, folder: string): Promise<{ ok: true } | { ok: false; reason: string }>` — normalizes the path, runs `checkCandidate`, adopts or generates `folderId`, writes the marker, sets `settings.repoMappings[repoId].vaultFolder/folderId`, saves, calls `upsertMapping` (errors swallowed), invalidates. When the mapping already had another folder with its own marker, that old marker is removed (only if its `folder_id` matches).
  - `verify(repoId: string): Promise<{ ok: true } | { ok: false; reason: string }>` — legacy mapping without `folderId` goes through `claim`; otherwise runs `decideSync` and performs `restore`/`rewrite`/`moved` (moved updates `vaultFolder`, saves, calls `upsertMapping`, calls `notify`); `blocked` returns `{ok:false,reason}`.
  - `release(repoId: string): Promise<void>` — removes the marker at the mapping's folder if its `folder_id` matches, clears `vaultFolder` and `folderId`; never touches other files.
  - `bootstrap(): Promise<string[]>` — for each mapping with empty `vaultFolder` and exactly one marker for its `repo_id`, adopt folder and `folder_id`; returns adopted repo ids.
  - `reconcileAll(): Promise<void>` — `verify` for every mapped repo, `notify` on `moved`/blocked results.
  - `conflicts(): Promise<Record<string, string[]>>` — repoId → duplicate paths, for the UI.
  - `resolveDuplicate(repoId: string, keepPath: string): Promise<void>` — points the mapping at `keepPath`, removes the other duplicates' markers (markers only).

- [ ] **Step 1: Write failing tests** (in-memory `MarkerFS`, fake settings, spy `upsertMapping`/`notify`):
  - `claim writes marker and mapping` → after claim, `read('Notes/Wiki/.pubobs')` parses with the settings' `folderId`, `upsertMapping` called once.
  - `claim refuses nested folder` → second repo claiming `Notes/Wiki/sub` returns `ok:false`, writes nothing, settings unchanged.
  - `verify restores deleted marker` and `verify rewrites marker with wrong repo_id` and `verify survives invalid JSON` (all end `ok:true`, marker valid again).
  - `verify follows a renamed folder` → folder moved in the fake FS; `verify` returns ok, `vaultFolder` is the new path, `upsertMapping` called with it, `notify` called.
  - `verify blocks duplicate` → two folders with the same `folder_id`: `ok:false`, neither marker modified.
  - `verify upgrades legacy mapping` → mapping without `folderId` gets id + marker; a legacy mapping nested in another mapped folder returns `ok:false` and writes no marker.
  - `bootstrap adopts` → empty mapping + one marker for its repo ⇒ adopted, returns `[repoId]`; two markers for the repo ⇒ not adopted.
  - `release removes only matching marker` → marker with a different `folder_id` is left in place; notes untouched.
  - `resolveDuplicate keeps chosen` → chosen marker kept, other removed, mapping points at chosen.
- [ ] **Step 2: Run** `npx jest tests/folderguard.test.ts` — Expected: FAIL.
- [ ] **Step 3: Implement** `FolderGuard` as specified; all marker I/O through the injected `MarkerFS`.
- [ ] **Step 4: Run** `npx jest tests/folders.test.ts tests/folderguard.test.ts` — Expected: PASS.
- [ ] **Step 5: Commit** `git add obsidian-plugin/src/folderguard.ts obsidian-plugin/src/types.ts obsidian-plugin/tests/folderguard.test.ts` — `feat(plugin): FolderGuard maintains and verifies folder markers`.

---

### Task 3: Wire into sync and plugin lifecycle

**Files:**
- Modify: `obsidian-plugin/src/sync.ts` (`SyncManager` constructor + start of `syncRepo`), `obsidian-plugin/src/main.ts`
- Test: `obsidian-plugin/tests/sync.test.ts` (new `describe('folder guard')`), existing tests untouched

**Interfaces:**
- Consumes: `FolderGuard` (Task 2).
- Produces: `SyncManager` constructor gains optional 5th parameter `guard?: FolderGuard`; `PubObsPlugin.folderGuard: FolderGuard`.

- [ ] **Step 1: Write failing tests** in `sync.test.ts`: `syncRepo stops before any request when the guard blocks` → guard stub returning `{ok:false, reason:'x'}`: no `requestUrl` call, a Notice containing the reason is shown; `syncRepo proceeds when the guard allows` → normal path runs; `SyncManager without a guard behaves as before` (existing tests already cover; assert constructor works with 4 args).
- [ ] **Step 2: Run** `npx jest tests/sync.test.ts -t "folder guard"` — Expected: FAIL.
- [ ] **Step 3: Implement.** In `syncRepo`, after the `!vaultFolder` check and before the pull phase: `if (this.guard) { const v = await this.guard.verify(repoId); if (!v.ok) { new Notice(`PubObs: "${mapping.repoName}" not synced — ${v.reason}`, 10000); return; } }` and re-read `vaultFolder` from the mapping afterwards (a move may have changed it). In `main.ts` `onload`: build `FolderGuard` with `this.app.vault.adapter`, pass it to `SyncManager`; in `this.app.workspace.onLayoutReady` call `bootstrap()` then `reconcileAll()`; register `this.app.vault.on('rename'|'delete'|'create', …)` for folders that `invalidate()`s and debounces (1 s) a `reconcileAll()`; in `refreshRepoList` call `release(id)` before deleting a mapping for a vanished repo and `bootstrap()` after the mapping loop; `settingTab.display()` consumers unaffected.
- [ ] **Step 4: Run** `npm test` — Expected: all pass (153 + new).
- [ ] **Step 5: Commit** `git add obsidian-plugin/src/sync.ts obsidian-plugin/src/main.ts obsidian-plugin/tests/sync.test.ts` — `feat(plugin): verify the folder marker before every sync`.

---

### Task 4: Settings UI (validation + duplicate resolution)

**Files:**
- Modify: `obsidian-plugin/src/settings.ts` (mapping rows, ~lines 94–118)
- Test: `obsidian-plugin/tests/folderguard.test.ts` (UI-independent behavior already covered); add `tests/settings-folder.test.ts` only for the pure helper below

**Interfaces:**
- Consumes: `plugin.folderGuard.claim/release/conflicts/resolveDuplicate`.
- Produces: exported pure helper `describeFolderChange(prev: string, next: string): 'claim' | 'release' | 'noop'` in `src/settings.ts` (or `src/folders.ts` if settings.ts is not importable by jest) so the text-field logic is unit-testable.

- [ ] **Step 1: Write failing test** `describeFolderChange`: `('', 'A') → 'claim'`, `('A', '') → 'release'`, `('A','A') → 'noop'`, trims whitespace/trailing slash before comparing.
- [ ] **Step 2: Run** the new test — Expected: FAIL.
- [ ] **Step 3: Implement.** Replace the mapping row's `save` so a change runs `claim` (on `ok:false` show `new Notice(reason, 8000)` and reset the text field to the previous value; on success keep it) or `release` for an empty value; remove the direct `upsertFolderMapping` call (the guard does it). Add, per repo with entries in `await folderGuard.conflicts()`, a warning line listing the duplicate paths and one "Use this folder" button per path that confirms (`confirm`-style modal text: "Remove the PubObs marker from the other folder(s)? Notes are not touched.") then calls `resolveDuplicate` and re-renders.
- [ ] **Step 4: Run** `npm test && npm run build` — Expected: all pass, build emits `main.js` without errors.
- [ ] **Step 5: Commit** `git add obsidian-plugin/src/settings.ts obsidian-plugin/tests/settings-folder.test.ts` (plus `folders.ts` if the helper lives there) — `feat(plugin): validate folder choice and resolve duplicate markers in settings`.

---

### Task 5: Docs, version, release prep

**Files:**
- Modify: `README.md` (plugin section), `obsidian-plugin/manifest.json`, `obsidian-plugin/package.json`, `manifest.json` (root), `obsidian-plugin/package-lock.json` if it records the version

**Interfaces:** none.

- [ ] **Step 1:** Bump `0.4.0` → `0.4.1` in the three files (and lockfile if present) so they match exactly.
- [ ] **Step 2:** Add a short README subsection "Synced-folder marker": what `.pubobs` is, that the plugin recreates it, that copying a synced folder needs the "Use this folder" choice in settings, and that notes are never touched by marker repair.
- [ ] **Step 3: Verify** `cd obsidian-plugin && npm test && npm run build`; `grep -h '"version"' manifest.json package.json ../manifest.json` shows `0.4.1` three times.
- [ ] **Step 4: Commit** `git add README.md manifest.json obsidian-plugin/manifest.json obsidian-plugin/package.json` (and lockfile if changed) — `chore: plugin 0.4.1 (folder marker)`.
- [ ] **Step 5:** Do not push or tag; releasing is the user's call (`plugin-ships-via-tag-not-commit`).
