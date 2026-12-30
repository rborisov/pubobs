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
  /** Optional (Obsidian's adapter has it): used to tell a folder from a file. */
  stat?(p: string): Promise<{ type: string } | null>;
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
    let listing: { files: string[]; folders: string[] };
    try {
      listing = await fs.list(dir);
    } catch (e) {
      // A directory that cannot be listed (e.g. a dangling symlink makes the
      // adapter's stat fail with ENOENT) must not abort the whole scan — that
      // would block every repo. The root must still be listable.
      if (dir === '') throw e;
      return;
    }
    const { files, folders } = listing;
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
      return { ok: false, reason: `Overlaps a folder already synced to repo "${f.marker.repo_name}" (${f.path || '/'}; a hidden .pubobs file in that folder marks it).` };
    }
    if (pathRelation(candidate, f.path) !== 'same') {
      return { ok: false, reason: `Overlaps another marker of this repo (${f.path || '/'}; a hidden .pubobs file marks it).` };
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
  // Any marker nested above or below the target (other than the one at the
  // target itself) breaks the one-marker-per-synced-tree rule, even a copy.
  const nestedBlock = (target: string): SyncDecision | null => {
    const other = found.find(f => f.path !== target && pathRelation(f.path, target) !== 'apart');
    return other
      ? { kind: 'blocked', reason: `Another folder marker (a hidden .pubobs file in ${other.path || 'the vault root'}) overlaps this folder.` }
      : null;
  };

  const here = found.find(f => f.path === P);
  const withF = found.filter(f => f.marker.folder_id === F);

  if (here && here.marker.folder_id === F) {
    const others = withF.filter(f => f.path !== P);
    if (others.length > 0) {
      return {
        kind: 'blocked',
        reason: 'Folder was copied: the same hidden .pubobs marker exists in several folders.',
        duplicates: [P, ...others.map(f => f.path)],
      };
    }
    const blocked = nestedBlock(P);
    if (blocked) return blocked;
    const rewrite = here.marker.repo_id !== repoId || here.marker.repo_name !== mapping.repoName;
    return { kind: 'ok', rewrite };
  }

  if (here) {
    if (here.marker.repo_id !== repoId) {
      return {
        kind: 'blocked',
        reason: `Folder is already synced to repo "${here.marker.repo_name}" (a hidden .pubobs file in that folder marks it).`,
      };
    }
    if (withF.length > 0) {
      return {
        kind: 'blocked',
        reason: 'The hidden .pubobs marker in this folder does not match the saved folder identity, and a copy carrying it exists elsewhere.',
      };
    }
    // Same repo, no marker carries our id: another device claimed it; settings win.
    return nestedBlock(P) ?? { kind: 'ok', rewrite: true };
  }

  if (withF.length === 0) {
    if (!folderExists) return { kind: 'blocked', reason: 'Folder missing, pick a folder in settings.' };
    return nestedBlock(P) ?? { kind: 'restore' };
  }
  if (folderExists) {
    return {
      kind: 'blocked',
      reason: `This folder is not marked, but a copy of its hidden .pubobs marker exists in ${withF.map(f => f.path || 'the vault root').join(', ')}.`,
      ...(withF.length > 1 ? { duplicates: withF.map(f => f.path) } : {}),
    };
  }
  if (withF.length === 1) {
    const to = withF[0].path;
    if (to === '') {
      return { kind: 'blocked', reason: 'Marker found at the vault root; a synced folder cannot be the whole vault.' };
    }
    return nestedBlock(to) ?? { kind: 'moved', to };
  }
  return {
    kind: 'blocked',
    reason: 'Folder was copied: the same hidden .pubobs marker exists in several folders.',
    duplicates: withF.map(m => m.path),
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
        d.notify('Pentaflake: ' + (e instanceof Error ? e.message : String(e)));
        d.setField(d.getCommitted());
      }
    } finally {
      busy = false;
    }
  };
}
