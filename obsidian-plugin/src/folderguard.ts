import type { PubObsSettings } from './types';
import {
  MARKER_NAME, MarkerFS, FoundMarker, Marker, findMarkers, parseMarker, serializeMarker,
  checkCandidate, decideSync, newFolderId,
} from './folders';

type Result = { ok: true } | { ok: false; reason: string };

const SCAN_MAX_AGE_MS = 5000;
const BUSY = 'A sync of this project is running; try again when it finishes.';
const norm = (p: string) => (p ?? '').trim().replace(/^\/+|\/+$/g, '');
const markerPath = (dir: string) => (dir ? `${dir}/${MARKER_NAME}` : MARKER_NAME);

/**
 * Maintains the `.pubobs` marker of every synced folder and keeps the settings
 * mapping consistent with it. All marker I/O goes through the injected MarkerFS;
 * it never touches any other file.
 */
export class FolderGuard {
  private cache: { at: number; found: Promise<FoundMarker[]> } | null = null;
  private tail: Promise<unknown> = Promise.resolve();

  constructor(
    private fs: MarkerFS,
    private settings: PubObsSettings,
    private saveSettings: () => Promise<void>,
    private upsertMapping: (repoId: string, folder: string, subfolder: string) => Promise<void>,
    private notify: (msg: string) => void,
    private now: () => number = Date.now,
  ) {}

  private held = new Map<string, number>();

  /** Blocks changing a repo's folder until the returned function is called. */
  hold(repoId: string): () => void {
    this.held.set(repoId, (this.held.get(repoId) ?? 0) + 1);
    return () => {
      const left = (this.held.get(repoId) ?? 1) - 1;
      if (left) this.held.set(repoId, left); else this.held.delete(repoId);
    };
  }

  isBusy(repoId: string): boolean {
    return this.held.has(repoId);
  }

  /** Serialise everything that writes markers or saves settings. */
  private lock<T>(fn: () => Promise<T>): Promise<T> {
    const run = this.tail.then(fn, fn);
    this.tail = run.catch(() => {});
    return run;
  }

  /** Marker scan, shared by callers within 5 s; never older than that. */
  scan(): Promise<FoundMarker[]> {
    const t = this.now();
    if (this.cache && t - this.cache.at <= SCAN_MAX_AGE_MS) return this.cache.found;
    const found = findMarkers(this.fs);
    const entry = { at: t, found };
    this.cache = entry;
    // A failed walk must not be cached.
    found.catch(() => { if (this.cache === entry) this.cache = null; });
    return found;
  }

  invalidate(): void {
    this.cache = null;
  }

  private async fresh(): Promise<FoundMarker[]> {
    this.invalidate();
    return this.scan();
  }

  private async persistMapping(repoId: string, folder: string): Promise<void> {
    await this.saveSettings();
    await this.upsertQuietly(repoId, folder);
  }

  private async upsertQuietly(repoId: string, folder: string): Promise<void> {
    try {
      await this.upsertMapping(repoId, folder, this.settings.repoMappings[repoId]?.subfolder ?? '');
    } catch { /* server mapping is best effort; the marker is the identity */ }
  }

  /** Remove the marker at `dir` only if it carries `folderId`. */
  private async removeMarkerIfOurs(dir: string, folderId: string): Promise<void> {
    const p = markerPath(dir);
    try {
      if (!(await this.fs.exists(p))) return;
      const m = parseMarker(await this.fs.read(p));
      if (m && m.folder_id === folderId) await this.fs.remove(p);
    } catch { /* leave it */ }
  }

  /** Whether a project that does not exist yet could be linked to folder. */
  check(folder: string): Promise<Result> {
    return this.lock(async (): Promise<Result> => {
      const r = await this.candidate('', norm(folder));
      return r.ok ? { ok: true } : r;
    });
  }

  private async candidate(repoId: string, path: string): Promise<ReturnType<typeof checkCandidate>> {
    if (!path) return { ok: false, reason: 'Pick a folder inside the vault.' };

    try {
      if (this.fs.stat) {
        const st = await this.fs.stat(path);
        if (!st) return { ok: false, reason: 'folder does not exist' };
        if (st.type !== 'folder') return { ok: false, reason: 'Pick a folder, not a file.' };
      } else if (!(await this.fs.exists(path))) {
        return { ok: false, reason: 'folder does not exist' };
      }
    } catch (e) {
      return { ok: false, reason: `Could not check the folder: ${(e as Error)?.message ?? e}` };
    }

    return checkCandidate(path, await this.fresh(), this.settings.repoMappings, repoId);
  }

  claim(repoId: string, folder: string): Promise<Result> {
    return this.lock(async (): Promise<Result> => this.isBusy(repoId)
      ? { ok: false, reason: BUSY }
      : this.claimUnlocked(repoId, folder));
  }

  private async claimUnlocked(repoId: string, folder: string): Promise<Result> {
    const mapping = this.settings.repoMappings[repoId];
    if (!mapping) return { ok: false, reason: 'Unknown repository.' };
    const path = norm(folder);
    const check = await this.candidate(repoId, path);
    if (!check.ok) return check;

    const oldPath = norm(mapping.vaultFolder);
    const oldId = mapping.folderId;
    const folderId = check.adopt?.folder_id
      ?? (oldPath === path && oldId ? oldId : newFolderId());
    const marker: Marker = { v: 1, repo_id: repoId, folder_id: folderId, repo_name: mapping.repoName };
    let created = false;
    try {
      created = !(await this.fs.exists(markerPath(path)));
      await this.fs.write(markerPath(path), serializeMarker(marker));
    } catch (e) {
      this.invalidate();
      return { ok: false, reason: `Could not write the folder marker: ${(e as Error)?.message ?? e}` };
    }

    // Commit order: new marker (written) -> settings saved -> old marker removed.
    const prevFolder = mapping.vaultFolder;
    const prevId = mapping.folderId;
    mapping.vaultFolder = path;
    mapping.folderId = folderId;
    // A different folder starts fresh. The same folder, or this one moved
    // (it carries our marker), keeps what it has synced.
    const sameContent = oldPath === path || (!!oldId && check.adopt?.folder_id === oldId);
    const restoreSyncState = sameContent ? () => {} : this.clearSyncState(repoId);
    try {
      await this.saveSettings();
    } catch (e) {
      mapping.vaultFolder = prevFolder;
      restoreSyncState();
      if (prevId === undefined) delete mapping.folderId; else mapping.folderId = prevId;
      // Only remove a marker this call created, never one that already existed.
      if (created) await this.removeMarkerIfOurs(path, folderId);
      this.invalidate();
      return { ok: false, reason: `Could not save settings: ${(e as Error)?.message ?? e}` };
    }
    if (oldPath && oldPath !== path && oldId) await this.removeMarkerIfOurs(oldPath, oldId);
    this.invalidate();
    await this.upsertQuietly(repoId, path);
    return { ok: true };
  }

  verify(repoId: string): Promise<Result> {
    return this.lock(() => this.verifyUnlocked(repoId));
  }

  private async verifyUnlocked(repoId: string): Promise<Result> {
    const mapping = this.settings.repoMappings[repoId];
    const P = mapping ? norm(mapping.vaultFolder) : '';
    if (!mapping || !P) return { ok: false, reason: 'No folder is mapped for this repository.' };
    if (!mapping.folderId) return this.claimUnlocked(repoId, P);

    const found = await this.scan();
    const decision = decideSync(repoId, mapping as typeof mapping & { folderId: string }, found, await this.fs.exists(P));
    switch (decision.kind) {
      case 'ok':
        if (decision.rewrite) await this.writeMarker(repoId, P);
        return { ok: true };
      case 'restore':
        await this.writeMarker(repoId, P);
        return { ok: true };
      case 'moved':
        mapping.vaultFolder = decision.to;
        this.invalidate();
        await this.persistMapping(repoId, decision.to);
        this.notify(`"${mapping.repoName}": folder moved to ${decision.to || '/'}; mapping updated.`);
        return { ok: true };
      case 'blocked': {
        const dup = decision.duplicates ? ` (${decision.duplicates.join(', ')})` : '';
        return { ok: false, reason: decision.reason + dup };
      }
    }
  }

  private async writeMarker(repoId: string, dir: string): Promise<void> {
    const m = this.settings.repoMappings[repoId];
    await this.fs.write(markerPath(dir), serializeMarker({
      v: 1, repo_id: repoId, folder_id: m.folderId as string, repo_name: m.repoName,
    }));
    this.invalidate();
  }

  release(repoId: string): Promise<void> {
    return this.lock(async () => {
      if (this.isBusy(repoId)) throw new Error(BUSY);
      await this.releaseUnlocked(repoId);
    });
  }

  private async releaseUnlocked(repoId: string): Promise<void> {
    const mapping = this.settings.repoMappings[repoId];
    if (!mapping) return;
    const P = norm(mapping.vaultFolder);
    if (P && mapping.folderId) await this.removeMarkerIfOurs(P, mapping.folderId);
    mapping.vaultFolder = '';
    delete mapping.folderId;
    this.clearSyncState(repoId);
    this.invalidate();
    await this.saveSettings();
  }

  /**
   * Forgets what was synced for a repo. Left in place, another folder would
   * read every remembered path it lacks as deleted here, and delete it on the
   * server. Returns a function that puts the state back.
   */
  private clearSyncState(repoId: string): () => void {
    const maps = [this.settings.syncHashes, this.settings.pullSHAs, this.settings.noteKeys] as
      (Record<string, unknown> | undefined)[];
    const previous = maps.map(m => m?.[repoId]);
    for (const m of maps) if (m) delete m[repoId];
    return () => maps.forEach((m, i) => { if (m && previous[i] !== undefined) m[repoId] = previous[i]; });
  }

  /** Adopt folder + folder_id for unmapped repos that have exactly one marker. */
  bootstrap(): Promise<string[]> {
    return this.lock(() => this.bootstrapUnlocked());
  }

  private async bootstrapUnlocked(): Promise<string[]> {
    const found = await this.scan();
    const adopted: string[] = [];
    for (const [repoId, mapping] of Object.entries(this.settings.repoMappings)) {
      if (norm(mapping.vaultFolder)) continue;
      // A root marker would make the whole vault the synced folder: never adopt it.
      const mine = found.filter(f => f.marker.repo_id === repoId && f.path !== '');
      if (mine.length !== 1) continue;
      mapping.vaultFolder = mine[0].path;
      mapping.folderId = mine[0].marker.folder_id;
      adopted.push(repoId);
    }
    if (adopted.length) await this.saveSettings();
    return adopted;
  }

  reconcileAll(): Promise<void> {
    return this.lock(() => this.reconcileAllUnlocked());
  }

  private async reconcileAllUnlocked(): Promise<void> {
    for (const [repoId, mapping] of Object.entries(this.settings.repoMappings)) {
      if (!norm(mapping.vaultFolder)) continue;
      try {
        const r = await this.verifyUnlocked(repoId);
        if (!r.ok) this.notify(`"${mapping.repoName}": ${r.reason}`);
      } catch (e) {
        this.notify(`"${mapping.repoName}": ${(e as Error)?.message ?? e}`);
      }
    }
  }

  /** repoId → folders sharing that repo's folder_id, for repos blocked by a duplicate. */
  async conflicts(): Promise<Record<string, string[]>> {
    const found = await this.scan();
    const out: Record<string, string[]> = {};
    for (const [repoId, mapping] of Object.entries(this.settings.repoMappings)) {
      if (!mapping.folderId || !norm(mapping.vaultFolder)) continue;
      const d = decideSync(repoId, mapping as typeof mapping & { folderId: string }, found, true);
      if (d.kind === 'blocked' && d.duplicates) out[repoId] = d.duplicates;
    }
    return out;
  }

  resolveDuplicate(repoId: string, keepPath: string): Promise<void> {
    return this.lock(() => this.resolveDuplicateUnlocked(repoId, keepPath));
  }

  private async resolveDuplicateUnlocked(repoId: string, keepPath: string): Promise<void> {
    const mapping = this.settings.repoMappings[repoId];
    const F = mapping?.folderId;
    if (!mapping || !F) throw new Error('Repository has no folder identity.');
    if (this.isBusy(repoId)) throw new Error(BUSY);
    const keep = norm(keepPath);
    const dups = (await this.fresh()).filter(f => f.marker.folder_id === F);
    if (!dups.some(f => f.path === keep)) throw new Error('Chosen folder does not hold this marker.');
    for (const f of dups) {
      if (f.path !== keep) await this.removeMarkerIfOurs(f.path, F);
    }
    // Another copy may lack files, which must not read as deleted here.
    if (keep !== norm(mapping.vaultFolder)) this.clearSyncState(repoId);
    mapping.vaultFolder = keep;
    this.invalidate();
    await this.persistMapping(repoId, keep);
  }
}
