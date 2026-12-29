// File history: which files have one, the line diff, and the messages. No
// Obsidian imports, so everything here is unit-tested directly.
import { isDataFilePath, parseDataFileExtensions } from './datafiles';
import { hasUnpushedEdits } from './versioning';
import type { PubObsSettings } from './types';

export type HistoryTarget = { repoId: string; repoPath: string } | { reason: string };

export function resolveHistoryTarget(filePath: string, settings: PubObsSettings): HistoryTarget {
  for (const [repoId, m] of Object.entries(settings.repoMappings)) {
    if (!m.vaultFolder || !filePath.startsWith(m.vaultFolder + '/')) continue;
    if (!filePath.endsWith('.md') && !isDataFilePath(filePath, parseDataFileExtensions(settings.dataFileExtensions ?? ''))) {
      return { reason: 'History is available only for notes and data files.' };
    }
    if (m.contentBackend !== 'native') return { reason: 'History is available only for projects stored in PubObs.' };
    const relative = filePath.slice(m.vaultFolder.length + 1);
    const repoPath = m.subfolder ? `${m.subfolder.replace(/\/$/, '')}/${relative}` : relative;
    if (settings.syncHashes[repoId]?.[repoPath] === undefined && settings.pullSHAs[repoId]?.[repoPath] === undefined) {
      return { reason: 'This file has not been synced yet.' };
    }
    return { repoId, repoPath };
  }
  return { reason: 'This file is not in a PubObs folder.' };
}

export interface DiffLine {
  type: 'same' | 'add' | 'del';
  text: string;
}

// The LCS table has one cell per pair of lines.
const MAX_DIFF_CELLS = 4_000_000;

function toLines(text: string): string[] {
  const lines = text.split(/\r?\n/);
  if (lines[lines.length - 1] === '') lines.pop();
  return lines;
}

/** Line diff from oldText to newText; null when the texts are too large. */
export function diffLines(oldText: string, newText: string): DiffLine[] | null {
  const a = toLines(oldText);
  const b = toLines(newText);
  if (a.length * b.length > MAX_DIFF_CELLS) return null;

  // lcs[i*w+j] = length of the longest common subsequence of a[i..] and b[j..].
  const w = b.length + 1;
  const lcs = new Uint32Array((a.length + 1) * w);
  for (let i = a.length - 1; i >= 0; i--) {
    for (let j = b.length - 1; j >= 0; j--) {
      lcs[i * w + j] = a[i] === b[j]
        ? lcs[(i + 1) * w + j + 1] + 1
        : Math.max(lcs[(i + 1) * w + j], lcs[i * w + j + 1]);
    }
  }

  const out: DiffLine[] = [];
  let i = 0;
  let j = 0;
  while (i < a.length || j < b.length) {
    if (i < a.length && j < b.length && a[i] === b[j]) {
      out.push({ type: 'same', text: a[i] });
      i++;
      j++;
    } else if (i < a.length && (j >= b.length || lcs[(i + 1) * w + j] >= lcs[i * w + j + 1])) {
      out.push({ type: 'del', text: a[i++] });
    } else {
      out.push({ type: 'add', text: b[j++] });
    }
  }
  return out;
}

export function historyErrorText(e: unknown): string {
  // A server without the endpoint answers with its static 404 page, so the
  // error has no JSON body; its own 404s do.
  const err = e as { status?: number; body?: unknown };
  if (err?.status === 404 && err.body === undefined) return 'The PubObs server needs updating to show history.';
  return e instanceof Error ? e.message : String(e);
}

export interface RestoreDeps {
  read(): Promise<string>;
  write(text: string): Promise<void>;
  confirm(message: string): Promise<boolean>;
  lastSyncedHash?: string;
  knownVer?: string;
}

/**
 * Puts oldText into the local file; the next sync publishes it as a new
 * version. Asks first when that would lose edits that were never synced.
 */
export async function restoreVersion(deps: RestoreDeps, oldText: string): Promise<boolean> {
  if (await hasUnpushedEdits(await deps.read(), deps.lastSyncedHash, deps.knownVer)
    && !await deps.confirm('This file has changes that are not synced. Restoring will lose them.')) {
    return false;
  }
  await deps.write(oldText);
  return true;
}
