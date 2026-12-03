import type { RepoMapping } from './types';

export const MARKER_NAME = '.pubobs';

export interface Marker { v: 1; repo_id: string; folder_id: string; repo_name: string }
/** `path` is the folder path, no leading/trailing slash ('' = vault root). */
export interface FoundMarker { path: string; marker: Marker }

export interface MarkerFS {
  list(dir: string): Promise<{ files: string[]; folders: string[] }>;
  exists(p: string): Promise<boolean>;
  read(p: string): Promise<string>;
  write(p: string, data: string): Promise<void>;
  remove(p: string): Promise<void>;
}

export function parseMarker(text: string): Marker | null {
  let o: unknown;
  try { o = JSON.parse(text); } catch { return null; }
  if (!o || typeof o !== 'object') return null;
  const m = o as Record<string, unknown>;
  if (m.v !== 1) return null;
  for (const k of ['repo_id', 'folder_id', 'repo_name']) {
    if (typeof m[k] !== 'string' || m[k] === '') return null;
  }
  return { v: 1, repo_id: m.repo_id as string, folder_id: m.folder_id as string, repo_name: m.repo_name as string };
}

export function serializeMarker(m: Marker): string {
  return JSON.stringify({ v: 1, repo_id: m.repo_id, folder_id: m.folder_id, repo_name: m.repo_name }, null, 2) + '\n';
}

export function newFolderId(): string {
  return crypto.randomUUID();
}

const baseName = (p: string) => p.slice(p.lastIndexOf('/') + 1);
const join = (dir: string, name: string) => (dir ? `${dir}/${name}` : name);
const norm = (p: string) => p.trim().replace(/^\/+|\/+$/g, '');

export async function findMarkers(fs: MarkerFS): Promise<FoundMarker[]> {
  const out: FoundMarker[] = [];
  const walk = async (dir: string): Promise<void> => {
    const { files, folders } = await fs.list(dir);
    if (files.some(f => baseName(f) === MARKER_NAME)) {
      try {
        const marker = parseMarker(await fs.read(join(dir, MARKER_NAME)));
        if (marker) out.push({ path: dir, marker });
      } catch { /* unreadable marker: ignore */ }
    }
    for (const f of folders) {
      if (baseName(f).startsWith('.')) continue;
      await walk(f);
    }
  };
  await walk('');
  return out;
}

/** How `a` relates to `b`, comparing whole path segments. */
export function pathRelation(a: string, b: string): 'same' | 'inside' | 'contains' | 'apart' {
  const x = norm(a), y = norm(b);
  if (x === y) return 'same';
  if (y === '' ) return 'inside';
  if (x === '') return 'contains';
  if (x.startsWith(y + '/')) return 'inside';
  if (y.startsWith(x + '/')) return 'contains';
  return 'apart';
}

export function checkCandidate(
  candidate: string,
  found: FoundMarker[],
  mappings: Record<string, RepoMapping>,
  selfRepoId: string,
): { ok: true; adopt?: Marker } | { ok: false; reason: string } {
  for (const [id, m] of Object.entries(mappings)) {
    if (!norm(m.vaultFolder ?? '')) continue;
    const rel = pathRelation(candidate, m.vaultFolder);
    if (id === selfRepoId) {
      // The repo's own folder: re-picking it is fine, nesting with it is not
      // (it would leave an ancestor/descendant marker pair).
      if (rel !== 'apart' && rel !== 'same') {
        return { ok: false, reason: `Overlaps this repo's current folder (${m.vaultFolder}).` };
      }
    } else if (rel !== 'apart') {
      return { ok: false, reason: `Overlaps the folder synced with "${m.repoName}" (${m.vaultFolder}).` };
    }
  }
  let adopt: Marker | undefined;
  for (const f of found) {
    if (pathRelation(candidate, f.path) === 'apart') continue;
    if (f.marker.repo_id !== selfRepoId) {
      return { ok: false, reason: `Overlaps a folder marked for "${f.marker.repo_name}" (${f.path || '/'}).` };
    }
    if (pathRelation(candidate, f.path) !== 'same') {
      return { ok: false, reason: `Overlaps another marker of this repo (${f.path || '/'}).` };
    }
    adopt = f.marker;
  }
  return adopt ? { ok: true, adopt } : { ok: true };
}

export type SyncDecision =
  | { kind: 'ok'; rewrite: boolean }
  | { kind: 'restore' }
  | { kind: 'moved'; to: string }
  | { kind: 'blocked'; reason: string; duplicates?: string[] };

export function decideSync(
  repoId: string,
  mapping: RepoMapping & { folderId: string },
  found: FoundMarker[],
  folderExists: boolean,
): SyncDecision {
  const P = norm(mapping.vaultFolder);
  const F = mapping.folderId;
  const nestedBlock = (target: string): SyncDecision | null => {
    const other = found.find(f => f.marker.folder_id !== F && pathRelation(f.path, target) !== 'apart');
    return other
      ? { kind: 'blocked', reason: `Another synced folder marker overlaps this folder (${other.path || '/'}).` }
      : null;
  };

  const here = found.find(f => f.path === P);
  if (here && here.marker.folder_id === F) {
    const blocked = nestedBlock(P);
    if (blocked) return blocked;
    const rewrite = here.marker.repo_id !== repoId || here.marker.repo_name !== mapping.repoName;
    return { kind: 'ok', rewrite };
  }

  const matches = found.filter(f => f.marker.folder_id === F);
  if (matches.length === 0) {
    if (here) return { kind: 'blocked', reason: 'Folder belongs to another sync.' };
    if (!folderExists) return { kind: 'blocked', reason: 'Folder missing, pick a folder in settings.' };
    return nestedBlock(P) ?? { kind: 'restore' };
  }
  if (matches.length === 1) {
    const to = matches[0].path;
    return nestedBlock(to) ?? { kind: 'moved', to };
  }
  return {
    kind: 'blocked',
    reason: 'Folder was copied: the same marker exists in several folders.',
    duplicates: matches.map(m => m.path),
  };
}

export function describeFolderChange(prev: string, next: string): 'claim' | 'release' | 'noop' {
  const a = norm(prev), b = norm(next);
  if (a === b) return 'noop';
  return b === '' ? 'release' : 'claim';
}

export interface FolderCommitDeps {
  /** The committed mapping value (read fresh each call). */
  getCommitted: () => string;
  claim: (next: string) => Promise<{ ok: true } | { ok: false; reason: string }>;
  release: () => Promise<void>;
  setField: (value: string) => void;
  notify: (message: string) => void;
}

/**
 * Build a per-row commit function: runs claim/release for a changed value,
 * resets the field on rejection or thrown error, and ignores calls made while
 * one is already in flight (picker select followed by blur).
 */
export function createFolderCommitter(d: FolderCommitDeps): (raw: string) => Promise<void> {
  let busy = false;
  return async (raw: string) => {
    if (busy) return;
    busy = true;
    try {
      const prev = d.getCommitted();
      const change = describeFolderChange(prev, raw.trim());
      if (change === 'noop') return;
      try {
        if (change === 'release') {
          await d.release();
        } else {
          const r = await d.claim(raw.trim());
          if (!r.ok) {
            d.notify(r.reason);
            d.setField(prev);
            return;
          }
        }
        d.setField(d.getCommitted());
      } catch (e) {
        d.notify('PubObs: ' + (e instanceof Error ? e.message : String(e)));
        d.setField(d.getCommitted());
      }
    } finally {
      busy = false;
    }
  };
}
