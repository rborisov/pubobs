// Pure helpers for the versioned sync protocol (native repo storage): the
// per-file version id, payload assembly and the mapping of sync failures to
// user-facing notices. No Obsidian imports, so everything here is unit-tested
// directly.
import type { SyncFile, SyncAsset, SyncDataFile, SyncPayload, SyncResult } from './client';
import type { ContentBackend } from './types';

/**
 * Git blob SHA-1 of `content`: sha1("blob " + byteLength + "\0" + bytes), hex.
 * This is the per-file `ver` the server reports from GET /files and compares
 * a sync's `base_ver` against. Strings are hashed as their UTF-8 bytes, i.e.
 * exactly what the sync request uploads.
 */
export async function gitBlobSha(content: string | Uint8Array): Promise<string> {
  const bytes = typeof content === 'string' ? new TextEncoder().encode(content) : content;
  const header = new TextEncoder().encode(`blob ${bytes.byteLength}\0`);
  const buf = new Uint8Array(header.byteLength + bytes.byteLength);
  buf.set(header, 0);
  buf.set(bytes, header.byteLength);
  const digest = await crypto.subtle.digest('SHA-1', buf);
  return Array.from(new Uint8Array(digest), b => b.toString(16).padStart(2, '0')).join('');
}

export interface SyncPayloadInput {
  files: Omit<SyncFile, 'base_ver'>[];
  assets: SyncAsset[];
  dataFiles: Omit<SyncDataFile, 'base_ver'>[];
  deletedPaths: string[];
  // repoPath → the ver this vault last pulled or pushed (settings.pullSHAs[repoId]).
  knownVers: Record<string, string>;
  // The repo's storage backend; undefined = unknown (a server that predates
  // native storage, or a mapping not refreshed since).
  contentBackend?: ContentBackend;
}

/**
 * Builds the sync request body. Every note, data file and deletion carries the
 * ver this vault last saw for its path ("" for a path it has never synced), so
 * the server can refuse a write that would overwrite a newer version. Assets
 * are last-writer-wins server-side and never carry a base_ver.
 *
 * Deletions use the {path, base_ver} object form only for native repos: a
 * backend that predates native storage decodes deleted_paths as plain
 * strings and refuses the whole request otherwise, and git repos ignore a
 * deletion's base_ver anyway. `versioned` and the files' base_ver are extra
 * keys an old backend's JSON decoder ignores, so they are always sent.
 */
export function buildSyncPayload(input: SyncPayloadInput): SyncPayload {
  const baseVer = (p: string) => input.knownVers[p] ?? '';
  return {
    versioned: true,
    files: input.files.map(f => ({ ...f, base_ver: baseVer(f.path) })),
    assets: input.assets.map(({ path, content }) => ({ path, content })),
    data_files: input.dataFiles.map(d => ({ ...d, base_ver: baseVer(d.path) })),
    deleted_paths: input.contentBackend === 'native'
      ? input.deletedPaths.map(path => ({ path, base_ver: baseVer(path) }))
      : [...input.deletedPaths],
  };
}

const MAX_LISTED_CONFLICTS = 5;

function listPaths(paths: string[]): string {
  const listed = paths.slice(0, MAX_LISTED_CONFLICTS).join(', ');
  const rest = paths.length > MAX_LISTED_CONFLICTS ? ` and ${paths.length - MAX_LISTED_CONFLICTS} more` : '';
  return listed + rest;
}

export function conflictNoticeText(repoName: string, paths: string[]): string {
  return `Pentaflake: the server has newer changes to ${paths.length} file(s) in "${repoName}": ${listPaths(paths)}. ` +
    'Nothing was pushed and no local file was changed; sync again to pull the server versions.';
}

/** Extension of the sibling file a "both changed" conflict saves the server version to. */
export const CONFLICT_COPY_EXTENSION = 'pubobs-conflict';

/**
 * Vault path of the conflict copy for `vaultPath` at server ver `ver`:
 * "<original filename>.server-<first 7 of ver>.pubobs-conflict". The
 * extension is neither "md" nor a valid data-file extension (it has a
 * hyphen, which parseDataFileExtensions drops), so it is never synced.
 */
export function conflictCopyPath(vaultPath: string, ver: string): string {
  return `${vaultPath}.server-${ver.slice(0, 7)}.${CONFLICT_COPY_EXTENSION}`;
}

export function bothChangedNoticeText(repoName: string, paths: string[]): string {
  return `Pentaflake: ${paths.length} file(s) in "${repoName}" changed both here and on the server: ${listPaths(paths)}. ` +
    `The server's version was saved next to each as "<name>.server-<version>.${CONFLICT_COPY_EXTENSION}", and your ` +
    'local version will be published on the next successful sync (the server keeps the overwritten version in its ' +
    'history, so nothing is lost). Obsidian hides these copies unless "Detect all file extensions" is on ' +
    '(Settings → Files and links).';
}

export function restoredNoticeText(repoName: string, paths: string[]): string {
  return `Pentaflake: restored ${paths.length} file(s) in "${repoName}" that were deleted here but changed on the server since: ` +
    `${listPaths(paths)}.`;
}

/**
 * Maps a failed sync request to a dedicated notice, or null when the caller's
 * generic "sync failed — <reason>" notice is the right message.
 */
export function syncFailureNotice(
  e: unknown, repoName: string, backend: ContentBackend | undefined,
): { kind: 'conflict' | 'migrating' | 'busy' | 'credential'; text: string } | null {
  const err = e as { status?: number; message?: string; body?: { error?: string; paths?: unknown } };
  const reason = e instanceof Error ? e.message : String(e);
  if (err?.status === 409 && err.body?.error === 'conflict' && Array.isArray(err.body.paths)) {
    return { kind: 'conflict', text: conflictNoticeText(repoName, err.body.paths.map(String)) };
  }
  if (err?.status === 503) {
    if (/migrating/i.test(reason)) {
      return { kind: 'migrating', text: 'Pentaflake: this repository is being migrated; try again in a few minutes.' };
    }
    return { kind: 'busy', text: `Pentaflake: the server is busy syncing "${repoName}" — try again in a moment.` };
  }
  // A 403 can mean strict-mode "no git credential configured", an ordinary
  // authorization denial (e.g. the editor role was revoked), or the git
  // remote refusing the push (a token without write access to this repo, a
  // protected branch). Only the first is fixed in Settings, and it is the
  // only one phrased as an instruction to configure one — so match that
  // wording specifically. A looser /credential/i test also swallowed the
  // remote-refusal message, whose quoted reason from the git host is the
  // only thing that says what actually needs fixing. Native repos have no
  // git credential at all.
  if (err?.status === 403 && showsGitCredentialUI(backend) && /configure your git credential/i.test(reason)) {
    return {
      kind: 'credential',
      text: `Pentaflake: configure your git credential for "${repoName}" in Settings before publishing.`,
    };
  }
  return null;
}

/** Git credentials only exist for git-backed repos; a server that predates the field is git. */
export function showsGitCredentialUI(backend: ContentBackend | undefined): boolean {
  return (backend ?? 'git') === 'git';
}

/** How a successful sync names the write: "version N" for native repos, a short SHA for git. */
export function syncVersionLabel(result: Pick<SyncResult, 'commit_sha' | 'seq'>): string {
  if (typeof result.seq === 'number') return `version ${result.seq}`;
  return result.commit_sha.slice(0, 7);
}

// FNV-1a 32-bit hash — fast, good enough for change detection
export function fnv1a(s: string): string {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 16777619) >>> 0;
  }
  return h.toString(36);
}

/**
 * Whether a local file has edits that have not been pushed. It has none when
 * its hash matches the last push (syncHashes), or when its bytes are exactly
 * the ver this vault last pulled or pushed (e.g. pulled, but the push that
 * would have recorded its hash was refused). A file never pushed (no
 * syncHashes entry) is edited iff it differs from the ver it was pulled at.
 * With neither, this vault has never synced the file (two devices created the
 * same note, or plugin data was cleared): it counts as edited, so the server
 * version never silently overwrites it — the caller adopts identical content
 * and saves differing server content as a conflict copy.
 */
export async function hasUnpushedEdits(
  localContent: string, lastSyncedHash: string | undefined, knownVer: string | undefined,
): Promise<boolean> {
  if (lastSyncedHash === undefined) {
    // Never pushed: compare with the ver it was pulled at, if any.
    return knownVer === undefined || await gitBlobSha(localContent) !== knownVer;
  }
  if (fnv1a(localContent) === lastSyncedHash) return false;
  if (knownVer !== undefined && await gitBlobSha(localContent) === knownVer) return false;
  return true;
}
