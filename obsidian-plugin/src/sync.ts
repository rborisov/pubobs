import type { FolderGuard } from './folderguard';
import { App, TFile, Notice, Modal, parseYaml, stringifyYaml } from 'obsidian';
import type { BackendClient, SyncFile, SyncAsset, SyncDataFile } from './client';
import {
  gitBlobSha, buildSyncPayload, syncFailureNotice, syncVersionLabel,
  conflictCopyPath, bothChangedNoticeText, restoredNoticeText, hasUnpushedEdits, fnv1a,
} from './versioning';
import type { PubObsSettings } from './types';
import { renderNoteToHTML, extractStyles } from './renderer';
import { parseDataFileExtensions, isDataFilePath, utf8ByteLength } from './datafiles';
import { unsentPaths } from './status';

// ── Exported helpers ─────────────────────────────────────────────────────────

export function semverGte(installed: string, required: string): boolean {
  const parse = (v: string) => v.split('.').map(n => parseInt(n, 10) || 0);
  const [iMaj, iMin, iPat] = parse(installed);
  const [rMaj, rMin, rPat] = parse(required);
  if (iMaj !== rMaj) return iMaj > rMaj;
  if (iMin !== rMin) return iMin > rMin;
  return iPat >= rPat;
}

export function injectPluginFrontmatter(
  content: string,
  plugins: Array<{ id: string; version: string }>,
): string {
  const fmMatch = content.match(/^---\n([\s\S]*?)\n---\n?/);
  if (fmMatch) {
    let fm: Record<string, unknown>;
    try { fm = (parseYaml(fmMatch[1]) as Record<string, unknown>) ?? {}; }
    catch { fm = {}; }

    if (plugins.length > 0) {
      fm['pubobs-plugins'] = plugins;
    } else {
      delete fm['pubobs-plugins'];
      if (!fmMatch[1].includes('pubobs-plugins')) return content;
    }
    const fmStr = stringifyYaml(fm);
    return `---\n${fmStr}---\n${content.slice(fmMatch[0].length)}`;
  }
  if (plugins.length === 0) return content;
  const fmStr = stringifyYaml({ 'pubobs-plugins': plugins });
  return `---\n${fmStr}---\n${content}`;
}

/** The text sync uploads for a note: its plugins listed in the frontmatter. */
export function storedForm(content: string, manifests: Record<string, { version?: string } | undefined>): string {
  return injectPluginFrontmatter(content, pluginList(detectPlugins(content), manifests));
}

function pluginList(
  ids: string[], manifests: Record<string, { version?: string } | undefined>,
): Array<{ id: string; version: string }> {
  return ids.map(id => ({ id, version: manifests[id]?.version ?? '0.0.0' }));
}

export function parseFrontmatterPlugins(content: string): Array<{ id: string; version: string }> {
  const fmMatch = content.match(/^---\n([\s\S]*?)\n---/);
  if (!fmMatch) return [];
  try {
    const fm = parseYaml(fmMatch[1]) as Record<string, unknown>;
    const plugins = fm['pubobs-plugins'];
    if (!Array.isArray(plugins)) return [];
    return plugins.filter(
      (p): p is { id: string; version: string } =>
        typeof p === 'object' && p !== null &&
        'id' in p && typeof (p as Record<string, unknown>).id === 'string' &&
        'version' in p && typeof (p as Record<string, unknown>).version === 'string',
    );
  } catch {
    return [];
  }
}

// ── Plugin compatibility modal ────────────────────────────────────────────────

interface IncompatibleNote {
  path: string;
  missing: string[];
  content: string;
  sha: string;
}

class IncompatibleNotesModal extends Modal {
  constructor(
    app: App,
    private notes: IncompatibleNote[],
    private onCreateCopies: (notes: IncompatibleNote[]) => Promise<void>,
    private onSkip: () => void,
  ) {
    super(app);
  }

  private chose = false;

  onOpen() {
    const { contentEl } = this;
    contentEl.createEl('h2', { text: 'Plugin Compatibility' });
    contentEl.createEl('p', {
      text: `${this.notes.length} note(s) require plugin(s) that are not installed:`,
    });
    const ul = contentEl.createEl('ul');
    for (const n of this.notes) {
      ul.createEl('li', { text: `${n.path} — needs: ${n.missing.join(', ')}` });
    }
    contentEl.createEl('p', { text: 'Create local copies linked to the originals instead of pulling?' });
    const row = contentEl.createDiv({ cls: 'modal-button-container' });
    const copyBtn = row.createEl('button', { text: 'Create Copies', cls: 'mod-cta' });
    copyBtn.onclick = () => { this.chose = true; this.close(); void this.onCreateCopies(this.notes); };
    const skipBtn = row.createEl('button', { text: 'Skip' });
    skipBtn.onclick = () => this.close();
  }

  onClose() {
    this.contentEl.empty();
    // Skip, Escape and a click outside: the sync is waiting for one answer.
    if (!this.chose) this.onSkip();
  }
}

// ── Encryption helpers ────────────────────────────────────────────────────────

function base64urlDecode(s: string): Uint8Array {
  const b64 = s.replace(/-/g, '+').replace(/_/g, '/');
  const padded = b64 + '='.repeat((4 - b64.length % 4) % 4);
  const binary = atob(padded);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return bytes;
}

async function encryptHTML(html: string, keyBytes: Uint8Array): Promise<string> {
  const rawKey = new Uint8Array(keyBytes).buffer as ArrayBuffer;
  const cryptoKey = await crypto.subtle.importKey('raw', rawKey, 'AES-GCM', false, ['encrypt']);
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const ciphertext = await crypto.subtle.encrypt({ name: 'AES-GCM', iv }, cryptoKey, new TextEncoder().encode(html));
  const blob = new Uint8Array(12 + ciphertext.byteLength);
  blob.set(iv, 0);
  blob.set(new Uint8Array(ciphertext), 12);
  return bufferToBase64(blob.buffer);
}

/** The first few paths, and how many more. */
function listed(paths: string[]): string {
  const more = paths.length > 5 ? `, and ${paths.length - 5} more` : '';
  return paths.slice(0, 5).join(', ') + more;
}

// ── SyncManager ───────────────────────────────────────────────────────────────

export class SyncManager {
  constructor(
    private app: App,
    private client: BackendClient,
    private settings: PubObsSettings,
    private saveSettings: () => Promise<void>,
    private guard?: FolderGuard,
  ) {}

  // Per project: the last sync started, which the next one waits for.
  private running = new Map<string, Promise<string[]>>();
  private active = 0;

  busy(): boolean {
    return this.active > 0;
  }

  /** Resolves when no sync is running. */
  async idle(): Promise<void> {
    while (this.busy()) await Promise.allSettled([...this.running.values()]);
  }

  /** Syncs a project and says what could not be done. */
  async syncAndReport(repoId: string): Promise<string[]> {
    const problems = [...await this.syncRepo(repoId)];
    const unsent = await this.unsent(repoId);
    if (unsent.length > 0) {
      problems.push(`${unsent.length} change(s) not sent: ${listed(unsent)}`);
    }
    return problems;
  }

  private async unsent(repoId: string): Promise<string[]> {
    const m = this.settings.repoMappings[repoId];
    if (!m?.vaultFolder) return [];
    const exts = parseDataFileExtensions(this.settings.dataFileExtensions ?? '');
    const tracked = (path: string) =>
      !path.startsWith('_pubobs/') && (path.endsWith('.md') || isDataFilePath(path, exts));
    const prefix = m.subfolder ? `${m.subfolder.replace(/\/$/, '')}/` : '';
    const here = new Map<string, { hash: string; ver: string }>();
    for (const file of this.app.vault.getFiles()) {
      if (!file.path.startsWith(m.vaultFolder + '/')) continue;
      const path = prefix + file.path.slice(m.vaultFolder.length + 1);
      if (!tracked(path)) continue;
      const text = await this.app.vault.read(file);
      here.set(path, { hash: fnv1a(text), ver: await gitBlobSha(text) });
    }
    return unsentPaths(here, this.settings.syncHashes[repoId] ?? {}, this.settings.pullSHAs[repoId] ?? {}, tracked);
  }

  /** `only` limits the sync to one repo path: nothing else is read, sent or deleted. */
  async syncRepo(repoId: string, opts?: { force?: boolean; only?: string }): Promise<string[]> {
    // A sync writes its state back by path when it ends, so the folder must
    // not change under it.
    const done = this.guard?.hold(repoId);
    this.active++;
    try {
      // Two syncs of one project would overwrite each other's saved state.
      const run = (this.running.get(repoId) ?? Promise.resolve())
        .catch(() => {})
        .then(() => this.syncHeld(repoId, opts));
      this.running.set(repoId, run);
      return await run;
    } finally {
      this.active--;
      done?.();
    }
  }

  // Resolves with what kept it from being complete, if anything did.
  private async syncHeld(repoId: string, opts?: { force?: boolean; only?: string }): Promise<string[]> {
    const force = opts?.force ?? false;
    const only = opts?.only;
    const wanted = (path: string) => only === undefined || path === only;
    const mapping = this.settings.repoMappings[repoId];
    if (!mapping) throw new Error(`No folder mapping for repo ${repoId}`);

    if (mapping.unavailable) {
      // Access may be back since the project list was last refreshed.
      const found = (await this.client.listRepos()).some(r => r.id === repoId);
      if (!found) {
        new Notice(`Pentaflake: "${mapping.repoName}" not synced — it is not available to this account.`, 10000);
        return ['it is not available to this account'];
      }
      delete mapping.unavailable;
      await this.saveSettings();
    }

    if (!mapping.vaultFolder) {
      new Notice(`Pentaflake: set the vault folder for "${mapping.repoName}" in settings before syncing.`);
      return [];
    }

    if (this.guard) {
      // A failing guard blocks this repo only; it must never abort a sync-all.
      let blocked: string | null = null;
      try {
        const v = await this.guard.verify(repoId);
        if (!v.ok) blocked = v.reason;
      } catch (e) {
        blocked = e instanceof Error ? e.message : String(e);
      }
      if (blocked !== null) {
        new Notice(`Pentaflake: "${mapping.repoName}" not synced — ${blocked}`, 10000);
        return [blocked];
      }
    }

    // Read after the guard: verify may have repointed the folder (a move).
    const { vaultFolder, subfolder } = this.settings.repoMappings[repoId] ?? mapping;
    if (!vaultFolder) {
      new Notice(`Pentaflake: set the vault folder for "${mapping.repoName}" in settings before syncing.`);
      return [];
    }

    // ── Pull phase ──────────────────────────────────────────────────────────────
    const notice = new Notice('Pentaflake: checking for remote changes…', 0);
    let pullState: Record<string, string> | undefined;
    const problems: string[] = [];
    const missed: string[] = []; // paths the server has that did not arrive
    const incomplete = () => (missed.length > 0 ? [...problems, `could not receive: ${listed(missed)}`] : problems);
    try {
      const remoteFiles = await this.client.listFiles(repoId);
      const storedPullSHAs: Record<string, string> = { ...(this.settings.pullSHAs[repoId] ?? {}) };
      const noteFiles = remoteFiles.filter(f => f.path.endsWith('.md') && !f.path.startsWith('_pubobs/') && wanted(f.path));

      const incompatible: IncompatibleNote[] = [];
      const toPull: typeof noteFiles = [];
      // Paths resolved this pull: "both changed" (server version saved as a
      // conflict copy, local kept and pushed) and delete-vs-modify (server
      // version restored). Reported once each, after both loops.
      const bothChanged: string[] = [];
      const restoring = new Set<string>();
      const restored: string[] = [];

      // Persist whatever this pull decides even if something below throws:
      // a lost adopted base would send the push out with a stale base_ver
      // and have it refused on every sync.
      pullState = storedPullSHAs;

      // Notes the server no longer has (deleted on another device, or dropped
      // by a restore): forget the remembered ver, or a local edit would be
      // pushed against it, refused (the path is absent server-side) and
      // locked out on every sync. Local modify beats server delete — the
      // local file then goes out as new.
      const remotePaths = new Set(remoteFiles.map(f => f.path));
      for (const p of Object.keys(storedPullSHAs)) {
        if (p.endsWith('.md') && !p.startsWith('_pubobs/') && !remotePaths.has(p) && wanted(p)) {
          await this.forgetServerDeletedVer(repoId, p, storedPullSHAs, vaultFolder, subfolder);
        }
      }

      for (const file of noteFiles) {
        // Isolate each file, like the data-file loop below: one note that
        // fails to read or write must not abort the pull.
        try {
          if (storedPullSHAs[file.path] === file.sha) continue;

          // Don't overwrite local unsynchronised changes with the server version.
          // If the local file hash differs from what was last pushed, the user has
          // made edits since the last sync — skip the pull to preserve them.
          const vaultPathForCheck = repoPathToVaultPath(file.path, vaultFolder, subfolder);
          const existingForCheck = this.app.vault.getAbstractFileByPath(vaultPathForCheck);
          if (existingForCheck instanceof TFile) {
            const localContent = await this.app.vault.read(existingForCheck);
            const lastSyncedHash = (this.settings.syncHashes[repoId] ?? {})[file.path];
            if (await hasUnpushedEdits(localContent, lastSyncedHash, storedPullSHAs[file.path])) {
              const outcome = await this.resolveBothChanged(vaultPathForCheck, file, localContent, lastSyncedHash, storedPullSHAs);
              if (outcome === 'copied') bothChanged.push(file.path);
              if (outcome === 'failed') missed.push(file.path);
              continue;
            }
          } else if (
            (this.settings.syncHashes[repoId] ?? {})[file.path] !== undefined
            || (this.settings.pullSHAs[repoId] ?? {})[file.path] !== undefined
          ) {
            // No local file exists at this path, but this vault previously
            // pushed or pulled it (syncHashes / pullSHAs entry). That means
            // the file was deleted or renamed locally and the deletion just
            // hasn't reached the remote yet (e.g. a prior push failed) — NOT
            // that this is genuine new content authored elsewhere. Treat it as
            // a pending deletion: don't resurrect it here. The push phase
            // below will still see this
            // path missing from the vault and re-attempt the deletion on the
            // remote — provided the server still holds exactly what this vault
            // last pushed: its ver is then the deletion's base_ver. Otherwise
            // the server changed the file since (delete vs modify): the server
            // wins, so fall through and restore its version into the vault.
            if (adoptIfServerHoldsLastPush(storedPullSHAs, file, (this.settings.syncHashes[repoId] ?? {})[file.path])) {
              continue;
            }
            restoring.add(file.path);
          }

          const required = parseFrontmatterPlugins(file.content)
            .filter(p => PLUGIN_PATTERNS.some(pp => pp.id === p.id));
          if (required.length > 0) {
            // eslint-disable-next-line @typescript-eslint/no-explicit-any
            const manifests = (this.app as any).plugins?.manifests ?? {};
            const missing = required
              .filter(p => {
                const installedVersion: string | undefined = manifests[p.id]?.version;
                return !installedVersion || !semverGte(installedVersion, p.version);
              })
              .map(p => {
                const entry = PLUGIN_PATTERNS.find(pp => pp.id === p.id);
                return entry ? `${entry.name} v${p.version}` : `${p.id} v${p.version}`;
              });
            if (missing.length > 0) {
              incompatible.push({ path: file.path, missing, content: file.content, sha: file.sha });
              if (restoring.delete(file.path)) {
                // Not restored after all (it needs plugins this vault lacks).
                this.forgetLocalDeletion(repoId, file.path, storedPullSHAs);
              }
              continue;
            }
          }
          toPull.push(file);
        } catch (e) {
          const reason = e instanceof Error ? e.message : String(e);
          console.error(`[Pentaflake] failed to check "${file.path}" for pulling: ${reason}`, e);
          new Notice(`Pentaflake: skipped pulling "${file.path}" — ${reason}`, 10000);
          missed.push(file.path);
        }
      }

      let pulled = 0;
      let pulledData = 0;
      for (const file of toPull) {
        try {
          const vaultPath = repoPathToVaultPath(file.path, vaultFolder, subfolder);
          const dir = vaultPath.split('/').slice(0, -1).join('/');
          if (dir && !this.app.vault.getAbstractFileByPath(dir)) {
            await this.app.vault.createFolder(dir);
          }
          const existing = this.app.vault.getAbstractFileByPath(vaultPath);
          if (existing instanceof TFile) {
            await this.app.vault.modify(existing, file.content);
          } else {
            await this.app.vault.create(vaultPath, file.content);
          }
          storedPullSHAs[file.path] = file.sha;
          if (restoring.has(file.path)) restored.push(file.path);
          pulled++;
        } catch (e) {
          const reason = e instanceof Error ? e.message : String(e);
          console.error(`[Pentaflake] failed to pull "${file.path}": ${reason}`, e);
          missed.push(file.path);
          new Notice(`Pentaflake: skipped pulling "${file.path}" — ${reason}`, 10000);
          // A delete-vs-modify restore that failed: never send the stale
          // deletion; the next sync offers the server version again.
          if (restoring.has(file.path)) this.forgetLocalDeletion(repoId, file.path, storedPullSHAs);
        }
      }
      this.settings.pullSHAs[repoId] = storedPullSHAs;
      await this.saveSettings();

      // Data files are pulled in their own try/catch: a backend that predates
      // this feature returns 404 here, and that must degrade to notes-only
      // syncing rather than failing the whole pull.
      let dataFilesListed = false;
      try {
        const exts = parseDataFileExtensions(this.settings.dataFileExtensions ?? '');
        if (exts.length > 0) {
          const maxBytes = Math.max(1, this.settings.dataFileMaxMB ?? 5) * 1024 * 1024;
          const { files: dataFiles, skipped } = await this.client.listDataFiles(repoId, exts, maxBytes);
          dataFilesListed = true;

          // Same as for notes above, for data files the listing says are
          // gone. Only a path this vault syncs and the server did not skip
          // (too large / not text) is known to be absent.
          const listedData = new Set(dataFiles.map(f => f.path));
          const skippedData = new Set(skipped.map(s => s.path));
          for (const p of Object.keys(storedPullSHAs)) {
            if (p.endsWith('.md') || p.startsWith('_pubobs/') || !isDataFilePath(p, exts)) continue;
            if (listedData.has(p) || skippedData.has(p) || !wanted(p)) continue;
            await this.forgetServerDeletedVer(repoId, p, storedPullSHAs, vaultFolder, subfolder);
          }

          for (const file of dataFiles.filter(f => wanted(f.path))) {
            // Isolate each file: one file that fails to read/write must not
            // abort the rest of the loop (and, critically, must not skip the
            // saveSettings below — a file already written to disk needs its
            // pullSHAs entry persisted too, or it gets re-pulled or wrongly
            // treated as a deletion candidate next run).
            try {
              if (storedPullSHAs[file.path] === file.sha) continue;

              const vaultPath = repoPathToVaultPath(file.path, vaultFolder, subfolder);
              const existing = this.app.vault.getAbstractFileByPath(vaultPath);
              if (existing instanceof TFile) {
                // Same protection notes get: never overwrite edits that were
                // made locally and haven't been pushed yet.
                const localContent = await this.app.vault.read(existing);
                const lastSyncedHash = (this.settings.syncHashes[repoId] ?? {})[file.path];
                if (await hasUnpushedEdits(localContent, lastSyncedHash, storedPullSHAs[file.path])) {
                  // Same "both changed" resolution as notes.
                  const outcome = await this.resolveBothChanged(vaultPath, file, localContent, lastSyncedHash, storedPullSHAs);
                  if (outcome === 'copied') bothChanged.push(file.path);
                  if (outcome === 'failed') missed.push(file.path);
                  continue;
                }
                await this.app.vault.modify(existing, file.content);
              } else if (
                ((this.settings.syncHashes[repoId] ?? {})[file.path] !== undefined
                || (this.settings.pullSHAs[repoId] ?? {})[file.path] !== undefined)
                && adoptIfServerHoldsLastPush(storedPullSHAs, file, (this.settings.syncHashes[repoId] ?? {})[file.path])
              ) {
                // Same pending-deletion handling as notes above: no local file
                // exists at this path, but this vault previously pushed or
                // pulled it, and the repo still holds exactly what this vault
                // last pushed — its absence means a local deletion that hasn't
                // reached the remote yet, not new content to resurrect. The
                // push phase's deletion detection (currentRepoPaths vs.
                // knownPaths) reports it, with the server's ver as base_ver.
                continue;
              } else {
                // A new remote file — or one deleted here that the server has
                // changed since (delete vs modify), which the server wins.
                const deletedHere =
                  (this.settings.syncHashes[repoId] ?? {})[file.path] !== undefined
                  || (this.settings.pullSHAs[repoId] ?? {})[file.path] !== undefined;
                try {
                  const dir = vaultPath.split('/').slice(0, -1).join('/');
                  if (dir && !this.app.vault.getAbstractFileByPath(dir)) {
                    await this.app.vault.createFolder(dir);
                  }
                  await this.app.vault.create(vaultPath, file.content);
                } catch (e) {
                  // Never send the stale deletion of a restore that failed.
                  if (deletedHere) this.forgetLocalDeletion(repoId, file.path, storedPullSHAs);
                  throw e;
                }
                if (deletedHere) restored.push(file.path);
              }
              storedPullSHAs[file.path] = file.sha;
              pulledData++;
            } catch (e) {
              const reason = e instanceof Error ? e.message : String(e);
              console.error(`[Pentaflake] failed to pull data file "${file.path}": ${reason}`, e);
              missed.push(file.path);
              new Notice(`Pentaflake: skipped pulling "${file.path}" — ${reason}`, 10000);
            }
          }

          missed.push(...skipped.filter(s => wanted(s.path)).map(s => s.path));
          if (skipped.some(s => wanted(s.path))) {
            const names = skipped.filter(s => wanted(s.path)).map(s => `${s.path} (${s.reason === 'too_large' ? 'too large' : 'not text'})`);
            new Notice(`Pentaflake: ${names.length} data file(s) skipped — ${names.join(', ')}`, 10000);
          }

          this.settings.pullSHAs[repoId] = storedPullSHAs;
          await this.saveSettings();
        }
      } catch (e) {
        const reason = e instanceof Error ? e.message : String(e);
        // A 404 means this backend predates the data-files feature entirely —
        // an expected, benign state for an older server, not something to
        // alarm the user about on every single sync. Log it and move on.
        if ((e as { status?: number })?.status === 404) {
          console.log('[Pentaflake] backend has no /data-files endpoint — skipping data file pull');
        } else if (dataFilesListed) {
          // The list succeeded and files may already be written to the vault
          // (per-file failures above are isolated and don't reach here) — what
          // actually failed here is persisting pullSHAs, not the data file
          // sync itself, so say that rather than the more alarming "not
          // synced".
          console.error('[Pentaflake] failed to save data file sync state:', e);
          new Notice(`Pentaflake: data files pulled but sync state not saved — ${reason}`, 10000);
        } else {
          console.error('[Pentaflake] data file pull failed:', e);
          problems.push('could not get the data files');
          new Notice(`Pentaflake: data files not synced — ${reason}`, 10000);
        }
      }

      if (bothChanged.length > 0) new Notice(bothChangedNoticeText(mapping.repoName, bothChanged), 15000);
      if (restored.length > 0) new Notice(restoredNoticeText(mapping.repoName, restored), 10000);

      if (incompatible.length > 0) {
        await new Promise<void>(resolve => {
          new IncompatibleNotesModal(
            this.app,
            incompatible,
            async (notes) => {
              for (const n of notes) {
                try {
                  await this.createLocalCopy(vaultFolder, subfolder, n);
                } catch (e) {
                  console.error(`[Pentaflake] failed to copy "${n.path}":`, e);
                  new Notice(`Pentaflake: could not copy "${n.path}" — ${e instanceof Error ? e.message : String(e)}`, 10000);
                  missed.push(n.path);
                }
              }
              resolve();
            },
            () => {
              missed.push(...incompatible.map(n => n.path));
              resolve();
            },
          ).open();
        });
      }

      if (pulled > 0 || pulledData > 0) {
        notice.setMessage(`Pentaflake: pulled ${pulled} note(s), ${pulledData} data file(s), pushing local changes…`);
      }
    } catch (e) {
      const reason = e instanceof Error ? e.message : String(e);
      console.error('[Pentaflake] pull phase failed:', e);
      problems.push('could not get the latest from the server');
      new Notice(`Pentaflake: pull failed — ${reason}. Continuing with local push…`, 10000);
    } finally {
      if (pullState) this.settings.pullSHAs[repoId] = pullState;
    }

    // ── Push phase ────────────────────────────────────────────────────────────
    const vaultFiles = this.app.vault
      .getFiles()
      .filter((f: TFile) => f.extension === 'md' && (vaultFolder === '' || f.path.startsWith(vaultFolder + '/')));

    const storedHashes: Record<string, string> = { ...(this.settings.syncHashes[repoId] ?? {}) };
    // A one-file sync changes that file's entry and keeps all the others.
    const newHashes: Record<string, string> = only === undefined ? {} : { ...storedHashes };
    const currentRepoPaths = new Set<string>();

    notice.setMessage(`Checking ${vaultFiles.length} note(s)…`);
    const syncFiles: Omit<SyncFile, 'base_ver'>[] = [];
    const assetMap = new Map<string, ArrayBuffer>();
    let skipped = 0;
    const failedFiles: Array<{ path: string; reason: string }> = [];

    for (let i = 0; i < vaultFiles.length; i++) {
      const f = vaultFiles[i];

      // Record the path as present BEFORE any fallible work (reading or
      // rendering). currentRepoPaths drives deletion detection below: a path
      // in knownPaths but missing here is treated as a deletion and
      // propagated to git + DB + render store. A file that genuinely exists
      // but momentarily fails to read must never be mistaken for a deletion,
      // so its presence can't hinge on the read succeeding. The path is pure
      // string math off f.path, so it can't throw and is safe outside try.
      let relative = f.path;
      if (vaultFolder && relative.startsWith(vaultFolder + '/')) {
        relative = relative.slice(vaultFolder.length + 1);
      }
      const repoPath = subfolder ? `${subfolder.replace(/\/$/, '')}/${relative}` : relative;
      currentRepoPaths.add(repoPath);
      if (!wanted(repoPath)) continue;

      try {
        const content = await this.app.vault.read(f);
        const hash = fnv1a(content);
        newHashes[repoPath] = hash;

        if (!force && storedHashes[repoPath] === hash) {
          skipped++;
          continue;
        }

        notice.setMessage(`Rendering ${syncFiles.length + 1}: ${f.basename}…`);

        // A file that was created/modified/renamed moments ago may not have
        // been indexed by Obsidian's metadata cache yet. Rendering it too
        // early can trip up community plugins (e.g. Dataview) that assume
        // the cache already exists for the file they're processing, surfacing
        // as an unrelated-looking "no Obsidian file metadata" crash. Give
        // Obsidian a bounded window to finish indexing before we touch it.
        const metadataReady = await this.waitForMetadataReady(f);
        if (!metadataReady) {
          console.warn(`[Pentaflake] metadata cache still not ready for "${f.path}" after waiting — proceeding anyway`);
        }

        const used = detectPlugins(content);
        const { syncFile, assets } = await this.buildSyncFile(f, content, vaultFolder, subfolder, repoId, used);

        syncFiles.push(syncFile);
        for (const [vaultPath, buf] of assets) assetMap.set(vaultPath, buf);
      } catch (e) {
        // Not synced: never record it as such, or later syncs would skip it
        // as unchanged and a server change would be pulled over the
        // unpublished edit. Keep what was actually last pushed, if anything.
        if (storedHashes[repoPath] !== undefined) newHashes[repoPath] = storedHashes[repoPath];
        else delete newHashes[repoPath];
        const reason = e instanceof Error ? e.message : String(e);
        failedFiles.push({ path: f.path, reason });
        console.error(`[Pentaflake] failed to sync "${f.path}": ${reason}`, e);
        new Notice(`Pentaflake: skipped "${f.basename}" — ${reason}`, 10000);
      }
    }

    // ── Data files ────────────────────────────────────────────────────────────
    // Enumerated here, in the same phase as notes, because currentRepoPaths
    // drives deletion detection: a path known from a previous sync but missing
    // from this set is reported in deletedPaths and removed from the repo.
    // Data files live in the same syncHashes map as notes, so if they were not
    // registered here every one of them would be deleted on the next sync.
    const dataExts = parseDataFileExtensions(this.settings.dataFileExtensions ?? '');
    const dataMaxMB = this.settings.dataFileMaxMB ?? 5;
    const dataMaxBytes = Math.max(1, dataMaxMB) * 1024 * 1024;
    const syncDataFiles: Omit<SyncDataFile, 'base_ver'>[] = [];
    const oversized: string[] = [];

    if (dataExts.length > 0) {
      const vaultDataFiles = this.app.vault
        .getFiles()
        .filter((f: TFile) =>
          isDataFilePath(f.path, dataExts) &&
          (vaultFolder === '' || f.path.startsWith(vaultFolder + '/')));

      for (const f of vaultDataFiles) {
        let relative = f.path;
        if (vaultFolder && relative.startsWith(vaultFolder + '/')) {
          relative = relative.slice(vaultFolder.length + 1);
        }
        const repoPath = subfolder ? `${subfolder.replace(/\/$/, '')}/${relative}` : relative;
        currentRepoPaths.add(repoPath);
        if (!wanted(repoPath)) continue;

        try {
          const content = await this.app.vault.read(f);
          const bytes = utf8ByteLength(content);
          if (bytes > dataMaxBytes) {
            oversized.push(`${f.path} (${(bytes / 1024 / 1024).toFixed(1)} MB)`);
            // Keep the hash of what the repo actually holds, since we are
            // not changing it: this is what makes a revert to that same
            // last-pushed content compare equal and correctly skip next time.
            newHashes[repoPath] = storedHashes[repoPath] ?? '';
            continue;
          }
          const hash = fnv1a(content);
          newHashes[repoPath] = hash;
          if (!force && storedHashes[repoPath] === hash) {
            skipped++;
            continue;
          }
          syncDataFiles.push({ path: repoPath, content });
        } catch (e) {
          const reason = e instanceof Error ? e.message : String(e);
          failedFiles.push({ path: f.path, reason });
          console.error(`[Pentaflake] failed to read data file "${f.path}": ${reason}`, e);
        }
      }
    }

    if (oversized.length > 0) {
      new Notice(
        `Pentaflake: ${oversized.length} data file(s) too large for the ${dataMaxMB} MB limit — ${oversized.join(', ')}`,
        10000,
      );
    }

    notice.hide();

    // Paths this vault previously pushed, pulled, or minted a key for but
    // that no longer exist locally — must be reported as deletions even
    // when syncHashes is empty (e.g. a pulled-then-deleted file never got
    // a push hash).
    const knownPaths = new Set<string>(Object.keys(storedHashes));
    for (const p of Object.keys(this.settings.pullSHAs[repoId] ?? {})) {
      knownPaths.add(p);
    }
    for (const p of Object.keys(this.settings.noteKeys?.[repoId] ?? {})) {
      knownPaths.add(p);
    }
    // A one-file sync never deletes: the other files were not looked at.
    const deletedPaths = only !== undefined ? [] : [...knownPaths].filter(p => {
      if (currentRepoPaths.has(p)) return false;
      // A path this sync no longer enumerates is not a deletion. Narrowing or
      // clearing the data-file extension setting means "stop syncing these",
      // never "delete them from the repo" — a filter must not destroy data.
      if (!p.endsWith('.md') && !isDataFilePath(p, dataExts)) return false;
      return true;
    });

    // A data-file extension that is also an embeddable asset (e.g. svg) would
    // put one path in both lists, which the server refuses; the data file
    // already carries its content.
    const dataFilePaths = new Set(syncDataFiles.map(d => d.path));
    const syncAssets: SyncAsset[] = Array.from(assetMap.entries())
      .map(([vaultPath, buf]) => ({
        path: this.assetRepoPath(vaultPath, vaultFolder, subfolder),
        content: bufferToBase64(buf),
      }))
      .filter(a => !dataFilePaths.has(a.path));

    // Capture current Obsidian CSS (theme + plugins) so the reader renders identically
    const css = extractStyles();
    syncAssets.push({
      path: '_pubobs/obsidian.css',
      content: bufferToBase64(new TextEncoder().encode(css).buffer),
    });

    const failedSuffix = failedFiles.length > 0
      ? `, ${failedFiles.length} skipped due to errors (see console)`
      : '';

    if (syncFiles.length === 0 && syncDataFiles.length === 0 && deletedPaths.length === 0) {
      if (failedFiles.length > 0) {
        new Notice(`Pentaflake: nothing changed (${skipped} note(s) up to date${failedSuffix})`);
      } else {
        new Notice(`Pentaflake: nothing changed (${skipped} note(s) up to date)`);
      }
      return incomplete();
    }

    console.log(`[Pentaflake] syncing ${syncFiles.length} changed, ${deletedPaths.length} deleted, ${skipped} unchanged, ${failedFiles.length} failed`);
    // The deletion format depends on the backend (see buildSyncPayload). A
    // mapping saved before the backend was known, or before the repo was
    // migrated to native, would send the old format to a native repo, where
    // a deletion without base_ver is refused — so look it up first.
    if (deletedPaths.length > 0 && mapping.contentBackend !== 'native') {
      await this.refreshContentBackend(repoId);
    }
    // base_ver for every note, data file and deletion comes from pullSHAs —
    // the ver this vault last pulled or pushed for that path. It is read
    // here, before any state changes, and pullSHAs is only touched again
    // after the server accepted the write.
    const payload = buildSyncPayload({
      files: syncFiles,
      assets: syncAssets,
      dataFiles: syncDataFiles,
      deletedPaths,
      knownVers: this.settings.pullSHAs[repoId] ?? {},
      contentBackend: mapping.contentBackend,
    });
    try {
      const result = await this.client.sync(repoId, payload);

      // Remove cached state for notes that no longer exist
      if (this.settings.noteKeys?.[repoId]) {
        for (const p of deletedPaths) {
          delete this.settings.noteKeys[repoId][p];
        }
      }
      if (!this.settings.pullSHAs[repoId]) this.settings.pullSHAs[repoId] = {};
      const pullSHAs = this.settings.pullSHAs[repoId];
      for (const p of deletedPaths) delete pullSHAs[p];

      // The backend is the sole authority on each note's key — always
      // overwrite our local cache with whatever it just returned, even for
      // notes we thought we already had a key for (e.g. an admin
      // unshared/rotated the key via the web UI since our last sync).
      if (result.note_keys) {
        if (!this.settings.noteKeys) this.settings.noteKeys = {};
        if (!this.settings.noteKeys[repoId]) this.settings.noteKeys[repoId] = {};
        for (const [path, key] of Object.entries(result.note_keys)) {
          this.settings.noteKeys[repoId][path] = key;
        }
      }

      // Persist hashes only after a successful sync
      for (const p of deletedPaths) delete newHashes[p];

      // A file the server refused (its own 25 MB ceiling, which this client's
      // dataFileMaxMB setting cannot raise) never reached git, so it must
      // never be recorded as synced: newHashes already holds the hash of the
      // content we tried to send, and persisting that would make every later
      // sync see storedHashes[path] === hash, count the file as unchanged, and
      // silently stop retrying it — permanently, until its content happened to
      // change. Roll each skipped path back to what was actually last pushed
      // (or drop it entirely if there was nothing), so the next sync re-sends
      // it. This mirrors the client-side oversize branch above, which
      // deliberately keeps `storedHashes[repoPath] ?? ''` for the same reason.
      for (const s of result.skipped_paths ?? []) {
        if (storedHashes[s.path] !== undefined) newHashes[s.path] = storedHashes[s.path];
        else delete newHashes[s.path];
      }

      this.settings.syncHashes[repoId] = newHashes;

      // What the server now holds for each written path is exactly the bytes
      // just uploaded, so their git blob SHA is the base_ver of the next
      // push — and it equals the ver the next pull lists, so that pull sees
      // nothing new. A path the server skipped keeps its previous ver.
      const serverSkipped = new Set((result.skipped_paths ?? []).map(s => s.path));
      for (const f of syncFiles) {
        if (!serverSkipped.has(f.path)) pullSHAs[f.path] = await gitBlobSha(f.md_content);
      }
      for (const d of syncDataFiles) {
        if (!serverSkipped.has(d.path)) pullSHAs[d.path] = await gitBlobSha(d.content);
      }
      await this.saveSettings();

      const dataSuffix = syncDataFiles.length > 0 ? `, ${syncDataFiles.length} data file(s)` : '';
      new Notice(`Pentaflake: ${syncFiles.length} synced${dataSuffix}, ${deletedPaths.length} deleted, ${skipped} unchanged${failedSuffix} — ${syncVersionLabel(result)}`);

      // The server enforces its own 25 MB ceiling regardless of this client's
      // setting, and reports anything it dropped. A sync that "succeeded"
      // while quietly omitting a file from the commit is exactly the case
      // this surfaces — never let it pass silently.
      if (result.skipped_paths && result.skipped_paths.length > 0) {
        const names = result.skipped_paths.map(s => s.path).join(', ');
        new Notice(`Pentaflake: the server skipped ${result.skipped_paths.length} file(s) — ${names}`, 10000);
      }
    } catch (e) {
      // Nothing above ran for a failed request: no hash, ver or key cache was
      // updated, so every path is retried (or, after a conflict, pulled) on
      // the next sync. A conflict is not retried here — the pull phase of the
      // next sync is what resolves it.
      const notice = syncFailureNotice(e, mapping.repoName, mapping.contentBackend);
      if (notice) {
        if (notice.kind === 'conflict') console.warn('[Pentaflake] sync conflict:', e);
        new Notice(notice.text, 10000);
      } else {
        const reason = e instanceof Error ? e.message : String(e);
        console.error('[Pentaflake] sync failed:', e);
        new Notice(`Pentaflake: sync failed — ${reason}`, 10000);
      }
    }
    return incomplete();
  }

  /**
   * Resolves a file changed both locally (unpushed edits) and on the server
   * (ver differs from the remembered one) by adopting the server ver as the
   * base, so the local version is published by the next successful push.
   * Silent when the server holds this vault's last push or the very same
   * content as the local file; otherwise the server version is first saved
   * as a conflict copy. Returns 'copied' when a conflict copy is in place (the
   * caller reports it), 'adopted' when nothing needed saving, and 'failed' when
   * the copy could not be written — then nothing is adopted and the push may 409.
   */
  private async resolveBothChanged(
    vaultPath: string, remote: { path: string; content: string; sha: string },
    localContent: string, lastSyncedHash: string | undefined, vers: Record<string, string>,
  ): Promise<'copied' | 'adopted' | 'failed'> {
    if (adoptIfServerHoldsLastPush(vers, remote, lastSyncedHash)) return 'adopted';
    if (await gitBlobSha(localContent) === remote.sha) {
      vers[remote.path] = remote.sha;
      return 'adopted';
    }
    if (!await this.saveConflictCopy(vaultPath, remote)) return 'failed';
    vers[remote.path] = remote.sha;
    return 'copied';
  }

  /**
   * Drops the remembered ver of `path`, which the server no longer has, when
   * the file still exists here, so a local edit of it is pushed as a new file
   * instead of being refused. An unedited local copy is recorded as pushed,
   * so it is left alone (not re-published), as before. A file deleted here
   * too keeps its ver: deleting an absent path is a no-op server-side, and
   * that sync then clears the path's state as usual.
   */
  private async forgetServerDeletedVer(
    repoId: string, path: string, vers: Record<string, string>, vaultFolder: string, subfolder: string,
  ): Promise<void> {
    const local = this.app.vault.getAbstractFileByPath(repoPathToVaultPath(path, vaultFolder, subfolder));
    if (!(local instanceof TFile)) return;
    try {
      const content = await this.app.vault.read(local);
      const hashes = this.settings.syncHashes[repoId] ?? (this.settings.syncHashes[repoId] = {});
      if (!await hasUnpushedEdits(content, hashes[path], vers[path])) hashes[path] = fnv1a(content);
    } catch (e) {
      // Unreadable now: the push phase reports it; the ver is dropped anyway.
      console.error(`[Pentaflake] failed to read "${path}":`, e);
    }
    delete vers[path];
  }

  /** Best-effort refresh of the mapping's content backend from /api/repos. */
  private async refreshContentBackend(repoId: string): Promise<void> {
    try {
      const repo = (await this.client.listRepos()).find(r => r.id === repoId);
      if (repo) this.settings.repoMappings[repoId].contentBackend = repo.content_backend;
    } catch (e) {
      console.warn('[Pentaflake] could not refresh the repo backend; using the saved one', e);
    }
  }

  /**
   * Forgets that this vault ever had `path`, so a local deletion of it is
   * never sent. Used when a delete-vs-modify restore did not happen: the
   * server's newer version must not be deleted against a stale base, and the
   * next sync offers it like any new remote file.
   */
  private forgetLocalDeletion(repoId: string, path: string, vers: Record<string, string>): void {
    delete vers[path];
    delete (this.settings.syncHashes[repoId] ?? {})[path];
    delete (this.settings.noteKeys?.[repoId] ?? {})[path];
  }

  /**
   * Saves the server's version of a "both changed" file next to the local
   * one (see conflictCopyPath) so it is not lost when the local version is
   * pushed over it. An existing copy of the same server ver is left as is.
   * Returns false, after telling the user, if the copy could not be written —
   * the caller must then not adopt the server ver.
   */
  private async saveConflictCopy(vaultPath: string, remote: { path: string; content: string; sha: string }): Promise<boolean> {
    const copyPath = conflictCopyPath(vaultPath, remote.sha);
    try {
      if (!this.app.vault.getAbstractFileByPath(copyPath)) {
        await this.app.vault.create(copyPath, remote.content);
      }
      return true;
    } catch (e) {
      const reason = e instanceof Error ? e.message : String(e);
      console.error(`[Pentaflake] failed to save conflict copy "${copyPath}": ${reason}`, e);
      new Notice(`Pentaflake: could not save the server version of "${remote.path}" — ${reason}`, 10000);
      return false;
    }
  }

  private async createLocalCopy(
    vaultFolder: string,
    subfolder: string,
    note: IncompatibleNote,
  ): Promise<void> {
    const vaultPath = repoPathToVaultPath(note.path, vaultFolder, subfolder);
    const ext = '.md';
    const base = vaultPath.slice(0, -ext.length);

    let copyPath = `${base}-local-copy${ext}`;
    let suffix = 2;
    while (this.app.vault.getAbstractFileByPath(copyPath)) {
      copyPath = `${base}-local-copy-${suffix}${ext}`;
      suffix++;
    }

    const fmMatch = note.content.match(/^---\n([\s\S]*?)\n---\n?/);
    let copyContent: string;
    if (fmMatch) {
      let fm: Record<string, unknown>;
      try { fm = (parseYaml(fmMatch[1]) as Record<string, unknown>) ?? {}; } catch { fm = {}; }
      fm['pubobs-parent'] = note.path;
      const fmStr = stringifyYaml(fm);
      copyContent = `---\n${fmStr}---\n${note.content.slice(fmMatch[0].length)}`;
    } else {
      const fmStr = stringifyYaml({ 'pubobs-parent': note.path });
      copyContent = `---\n${fmStr}---\n${note.content}`;
    }

    const dir = copyPath.split('/').slice(0, -1).join('/');
    if (dir && !this.app.vault.getAbstractFileByPath(dir)) {
      await this.app.vault.createFolder(dir);
    }

    const existing = this.app.vault.getAbstractFileByPath(copyPath);
    if (existing instanceof TFile) {
      await this.app.vault.modify(existing, copyContent);
    } else {
      await this.app.vault.create(copyPath, copyContent);
    }
  }

  /**
   * Waits for Obsidian to finish indexing `file`'s metadata cache, up to
   * `timeoutMs`. Resolves `true` as soon as `getFileCache` returns a value,
   * or `false` if the timeout elapses first — callers should treat `false`
   * as "proceed anyway, best-effort" rather than a hard failure, since most
   * of what we read from the cache (frontmatter) is optional.
   */
  private waitForMetadataReady(file: TFile, timeoutMs = 4000): Promise<boolean> {
    if (this.app.metadataCache.getFileCache(file)) return Promise.resolve(true);

    return new Promise<boolean>(resolve => {
      let settled = false;
      const finish = (ready: boolean) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        this.app.metadataCache.offref(ref);
        resolve(ready);
      };
      const ref = this.app.metadataCache.on('resolve', resolvedFile => {
        if (resolvedFile.path === file.path && this.app.metadataCache.getFileCache(file)) {
          finish(true);
        }
      });
      const timer = setTimeout(() => finish(!!this.app.metadataCache.getFileCache(file)), timeoutMs);
    });
  }

  private async buildSyncFile(
    file: TFile,
    content: string,
    vaultFolder: string,
    subfolder: string,
    repoId: string,
    detectedPluginIds: string[] = [],
  ): Promise<{ syncFile: Omit<SyncFile, 'base_ver'>; assets: Map<string, ArrayBuffer> }> {
    const cache = this.app.metadataCache.getFileCache(file);
    const { position: _pos, ...frontmatter } = ((cache?.frontmatter ?? {}) as Record<string, unknown>);

    let relative = file.path;
    if (vaultFolder && relative.startsWith(vaultFolder + '/')) {
      relative = relative.slice(vaultFolder.length + 1);
    }
    const repoPath = subfolder ? `${subfolder.replace(/\/$/, '')}/${relative}` : relative;

    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const manifests = (this.app as any).plugins?.manifests ?? {};
    const pluginsMeta = pluginList(detectedPluginIds, manifests);

    if (pluginsMeta.length > 0) {
      frontmatter['pubobs-plugins'] = pluginsMeta;
    } else {
      delete frontmatter['pubobs-plugins'];
    }

    const mdContent = injectPluginFrontmatter(content, pluginsMeta);

    // ── Backend-authoritative encryption key ────────────────────────────────────
    // Prefer a cached key from an earlier sync's response. For a brand-new
    // note (no cached key yet — first sync ever, or plugin data was
    // cleared), fetch-or-mint one from the backend BEFORE we can encrypt
    // this file's payload: the main sync request can't mint it for us here,
    // since by the time the server would generate it, the client already
    // needs to have sent the (necessarily already-encrypted) content.
    //
    // Fetch the key *before* rendering so a backend/key failure skips the
    // expensive (and potentially crash-prone) MarkdownRenderer pass for
    // this file — per-file isolation then reports it as a skip Notice.
    if (!this.settings.noteKeys) this.settings.noteKeys = {};
    if (!this.settings.noteKeys[repoId]) this.settings.noteKeys[repoId] = {};
    let keyB64 = this.settings.noteKeys[repoId][repoPath];
    if (!keyB64) {
      keyB64 = await this.client.getNoteKey(repoId, repoPath);
      this.settings.noteKeys[repoId][repoPath] = keyB64;
    }

    const { html, assets } = await renderNoteToHTML(this.app, content, file.path, repoId, vaultFolder, subfolder, this.settings.noteKeys?.[repoId]);

    const encryptedHTML = await encryptHTML(html, base64urlDecode(keyB64));

    return {
      syncFile: { path: repoPath, md_content: mdContent, encrypted_html: encryptedHTML, frontmatter },
      assets,
    };
  }

  private assetRepoPath(vaultPath: string, vaultFolder: string, subfolder: string): string {
    let p = vaultPath;
    if (vaultFolder && p.startsWith(vaultFolder + '/')) {
      p = p.slice(vaultFolder.length + 1);
    }
    if (subfolder) {
      p = `${subfolder.replace(/\/$/, '')}/${p}`;
    }
    return p;
  }
}

/**
 * When the server's copy of a path is exactly what this vault last pushed,
 * its ver is the correct base_ver for the next push of that path. Plugins
 * before 0.4.0 never recorded the ver of their own pushes, so a file edited
 * again since its last push would otherwise go out with the stale ver it
 * last pulled and be refused as a conflict on every sync. Returns whether
 * the ver was adopted.
 */
function adoptIfServerHoldsLastPush(
  vers: Record<string, string>, remote: { path: string; content: string; sha: string },
  lastSyncedHash: string | undefined,
): boolean {
  if (lastSyncedHash === undefined || fnv1a(remote.content) !== lastSyncedHash) return false;
  vers[remote.path] = remote.sha;
  return true;
}

function bufferToBase64(buf: ArrayBuffer): string {
  const bytes = new Uint8Array(buf);
  let binary = '';
  for (let i = 0; i < bytes.byteLength; i++) {
    binary += String.fromCharCode(bytes[i]);
  }
  return btoa(binary);
}

// Registry of known plugins and the markdown patterns that indicate their usage.
// Each entry maps a community plugin ID to one or more patterns found in note content.
const PLUGIN_PATTERNS: Array<{ id: string; name: string; patterns: RegExp[] }> = [
  { id: 'dataview',                    name: 'Dataview',         patterns: [/^```dataviewjs?\b/m, /`=[^`]+`/] },
  { id: 'obsidian-excalidraw-plugin',  name: 'Excalidraw',       patterns: [/!\[\[.*\.excalidraw(\|[^\]]*)?\]\]/] },
  { id: 'obsidian-kanban',             name: 'Kanban',           patterns: [/%% kanban:settings/] },
  { id: 'templater-obsidian',          name: 'Templater',        patterns: [/<%[-_]?\s/] },
  { id: 'obsidian-tasks-plugin',       name: 'Tasks',            patterns: [/^```tasks\b/m] },
  { id: 'obsidian-charts',             name: 'Charts',           patterns: [/^```chart\b/m] },
  { id: 'obsidian-admonition',         name: 'Admonition',       patterns: [/^```ad-\w/m] },
  { id: 'obsidian-map-view',           name: 'Map View',         patterns: [/^```mapview\b/m] },
  { id: 'obsidian-leaflet-plugin',     name: 'Leaflet',          patterns: [/^```leaflet\b/m] },
  { id: 'obsidian-outliner',           name: 'Outliner',         patterns: [] }, // no detectable syntax
];

function detectPlugins(content: string): string[] {
  return PLUGIN_PATTERNS
    .filter(p => p.patterns.length > 0 && p.patterns.some(re => re.test(content)))
    .map(p => p.id);
}

/**
 * Maps a repo-relative file path back to a vault path.
 * Inverse of the sync-out transform: vaultPath → repoPath.
 *
 * sync-out: strip vaultFolder prefix, add subfolder prefix
 * sync-in:  strip subfolder prefix, add vaultFolder prefix
 */
export function repoPathToVaultPath(repoPath: string, vaultFolder: string, subfolder: string): string {
  let p = repoPath;
  const sub = subfolder.replace(/\/$/, '');
  if (sub && p.startsWith(sub + '/')) {
    p = p.slice(sub.length + 1);
  }
  return vaultFolder ? `${vaultFolder}/${p}` : p;
}
