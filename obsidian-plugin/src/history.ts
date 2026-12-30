// File history: which files have one, the line diff, and the messages. No
// Obsidian imports, so everything here is unit-tested directly.
import { isDataFilePath, parseDataFileExtensions } from './datafiles';
import { gitBlobSha, hasUnpushedEdits } from './versioning';
import type { PubObsSettings } from './types';

export type HistoryTarget = { repoId: string; repoPath: string } | { reason: string };

export function resolveHistoryTarget(filePath: string, settings: PubObsSettings): HistoryTarget {
  for (const [repoId, m] of Object.entries(settings.repoMappings)) {
    if (!m.vaultFolder || !filePath.startsWith(m.vaultFolder + '/')) continue;
    if (m.unavailable) return { reason: 'This project is not available to this account.' };
    if (!filePath.endsWith('.md') && !isDataFilePath(filePath, parseDataFileExtensions(settings.dataFileExtensions ?? ''))) {
      return { reason: 'History is available only for notes and data files.' };
    }
    if (m.contentBackend !== 'native') return { reason: 'History is available only for projects stored in Pentaflake.' };
    const relative = filePath.slice(m.vaultFolder.length + 1);
    const repoPath = m.subfolder ? `${m.subfolder.replace(/\/$/, '')}/${relative}` : relative;
    if (settings.syncHashes[repoId]?.[repoPath] === undefined && settings.pullSHAs[repoId]?.[repoPath] === undefined) {
      return { reason: 'This file has not been synced yet.' };
    }
    return { repoId, repoPath };
  }
  return { reason: 'This file is not in a Pentaflake folder.' };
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
  if (err?.status === 404 && err.body === undefined) return 'The Pentaflake server needs updating to show history.';
  return e instanceof Error ? e.message : String(e);
}

// The YAML key sync adds to a note's frontmatter for the plugins it uses, with
// the indented or list lines under it.
const PLUGIN_KEY = /^pubobs-plugins:.*\r?\n?(?:[ \t-].*\r?\n?)*/m;

/** A stored note without the plugin list sync added, as the user wrote it. */
export function stripPluginBlock(text: string): string {
  const fm = text.match(/^---\r?\n([\s\S]*?\r?\n)---(?:\r?\n|$)/);
  if (!fm || !PLUGIN_KEY.test(fm[1])) return text;
  const rest = fm[1].replace(PLUGIN_KEY, '');
  const body = text.slice(fm[0].length);
  return rest.trim() ? `---\n${rest}---\n${body}` : body;
}

export interface RestoreDeps {
  settings: PubObsSettings;
  repoId: string;
  repoPath: string;
  saveSettings(): Promise<void>;
  read(): Promise<string>;
  write(text: string): Promise<void>;
  confirm(message: string): Promise<boolean>;
  /** The newest server version the user was shown; null if it is a deletion. */
  newest(): Promise<string | null>;
}

/**
 * Puts oldText into the local file and records that the next sync must publish
 * it over the newest version the user saw. Asks first when that would lose
 * edits that were never synced.
 */
export async function restoreVersion(deps: RestoreDeps, oldText: string): Promise<boolean> {
  const { settings, repoId, repoPath } = deps;
  if (await hasUnpushedEdits(await deps.read(), settings.syncHashes[repoId]?.[repoPath], settings.pullSHAs[repoId]?.[repoPath])
    && !await deps.confirm('This file has changes that are not synced. Restoring will lose them.')) {
    return false;
  }
  const newest = await deps.newest();
  const base = newest === null ? null : await gitBlobSha(newest);
  await deps.write(oldText);

  const vers = settings.pullSHAs[repoId] ?? (settings.pullSHAs[repoId] = {});
  const hashes = settings.syncHashes[repoId] ?? (settings.syncHashes[repoId] = {});
  if (base === null) {
    delete vers[repoPath];
    delete hashes[repoPath];
  } else {
    // Without this, a text that matches the last push counts as unchanged and
    // the pull puts the newer version straight back. '' matches no content.
    vers[repoPath] = base;
    hashes[repoPath] = '';
  }
  await deps.saveSettings();
  return true;
}
