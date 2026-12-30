// The sign next to a project's folder in the file explorer.
import { App, TFile, setIcon } from 'obsidian';
import type { BackendClient } from './client';
import { coalesce } from './coalesce';
import { isDataFilePath, parseDataFileExtensions } from './datafiles';
import { accessOf, remoteNewer, signFor, statusOf, unsentPaths, Access, ServerCheck, Sign } from './status';
import type { PubObsSettings, RepoMapping } from './types';
import { fnv1a, gitBlobSha } from './versioning';

export interface SignHost {
  app: App;
  client: BackendClient;
  settings: PubObsSettings;
  sync(repoId: string): void;
}

interface Remote {
  access: Access;
  server: ServerCheck;
  // The file list as of version `head`.
  head?: number;
  files: Map<string, string>;
  skipped: Set<string>;
}

interface Hashed { mtime: number; size: number; hash: string; ver: string }

export class FolderSigns {
  private remotes = new Map<string, Remote>();
  private hashes = new Map<string, Hashed>();
  private signs = new Map<string, Sign>();
  private badges = new Map<string, HTMLElement>();
  private homes = new Map<string, HTMLElement>(); // the folder each badge is on
  private checkedAt = 0;

  constructor(private host: SignHost) {}

  /** Asks the server, then redraws. */
  check = coalesce(async () => {
    await this.fetchRemotes();
    await this.refresh();
  });

  /** Redraws from the vault and what the server last said. */
  refresh = coalesce(async () => {
    const signs = new Map<string, Sign>();
    for (const [repoId, m] of Object.entries(this.host.settings.repoMappings)) {
      if (!m.vaultFolder) continue;
      signs.set(repoId, await this.signOf(repoId, m));
    }
    this.signs = signs;
    this.paint();
  });

  /** Redraws, asking the server first about a project it has not been asked about. */
  async update(): Promise<void> {
    if (this.linked().some(id => !this.remotes.has(id))) await this.check();
    else await this.refresh();
  }

  private linked(): string[] {
    return Object.entries(this.host.settings.repoMappings).filter(([, m]) => m.vaultFolder).map(([id]) => id);
  }

  private async fetchRemotes(): Promise<void> {
    const ids = this.linked();
    if (ids.length === 0 || !this.host.settings.accessToken) return;
    let repos;
    try {
      repos = await this.host.client.listRepos();
    } catch {
      for (const id of ids) this.remote(id).server = 'offline';
      return;
    }
    this.checkedAt = Date.now();
    for (const id of ids) {
      const repo = repos.find(r => r.id === id);
      const known = this.remote(id);
      if (!repo) { known.server = 'offline'; continue; }
      known.access = accessOf(repo.role);
      if (typeof repo.head_seq !== 'number') { known.server = 'unsupported'; continue; }
      if (repo.head_seq === known.head) { known.server = 'ok'; continue; }
      try {
        await this.fetchFiles(id, known);
        known.head = repo.head_seq;
        known.server = 'ok';
      } catch {
        known.server = 'offline';
      }
    }
  }

  private async fetchFiles(repoId: string, into: Remote): Promise<void> {
    const { client, settings } = this.host;
    const notes = await client.listFiles(repoId);
    const files = new Map(notes.filter(f => f.path.endsWith('.md')).map(f => [f.path, f.sha]));
    const skipped = new Set<string>();
    const exts = parseDataFileExtensions(settings.dataFileExtensions ?? '');
    if (exts.length > 0) {
      const data = await client.listDataFiles(repoId, exts, this.maxDataBytes());
      for (const f of data.files) files.set(f.path, f.sha);
      for (const s of data.skipped) skipped.add(s.path);
    }
    into.files = files;
    into.skipped = skipped;
  }

  private remote(repoId: string): Remote {
    let r = this.remotes.get(repoId);
    if (!r) {
      r = { access: 'unknown', server: 'offline', files: new Map(), skipped: new Set() };
      this.remotes.set(repoId, r);
    }
    return r;
  }

  private maxDataBytes(): number {
    return Math.max(1, this.host.settings.dataFileMaxMB ?? 5) * 1024 * 1024;
  }

  private async hashed(file: TFile): Promise<Hashed> {
    const cached = this.hashes.get(file.path);
    if (cached && cached.mtime === file.stat.mtime && cached.size === file.stat.size) return cached;
    const text = await this.host.app.vault.cachedRead(file);
    const made = { mtime: file.stat.mtime, size: file.stat.size, hash: fnv1a(text), ver: await gitBlobSha(text) };
    this.hashes.set(file.path, made);
    return made;
  }

  private async signOf(repoId: string, m: RepoMapping): Promise<Sign> {
    if (m.unavailable) {
      return { icon: 'lock', color: 'var(--text-faint)', border: '1px solid transparent', label: 'Pentaflake: not available to this account' };
    }
    const { app, settings } = this.host;
    const exts = parseDataFileExtensions(settings.dataFileExtensions ?? '');
    // What sync carries; anything else is neither a change nor a deletion.
    const tracked = (path: string) =>
      !path.startsWith('_pubobs/') && (path.endsWith('.md') || isDataFilePath(path, exts));
    const synced = settings.syncHashes[repoId] ?? {};
    const vers = settings.pullSHAs[repoId] ?? {};
    const prefix = m.subfolder ? `${m.subfolder.replace(/\/$/, '')}/` : '';

    const here = new Map<string, { hash: string | undefined; ver: string | undefined }>();
    const local = new Map<string, string>(); // repo path → ver of the content here
    for (const file of app.vault.getFiles()) {
      if (!file.path.startsWith(m.vaultFolder + '/')) continue;
      const path = prefix + file.path.slice(m.vaultFolder.length + 1);
      if (!tracked(path)) continue;
      // Too large to sync: present, but never a change to send.
      if (!path.endsWith('.md') && file.stat.size > this.maxDataBytes()) {
        local.set(path, vers[path] ?? '');
        here.set(path, { hash: synced[path], ver: vers[path] });
        continue;
      }
      const h = await this.hashed(file);
      local.set(path, h.ver);
      here.set(path, h);
    }
    const changed = unsentPaths(here, synced, vers, tracked).length > 0;

    const r = this.remote(repoId);
    const newer = r.head !== undefined && remoteNewer(r.files, r.skipped, vers, local, tracked);
    const when = this.checkedAt ? `server checked at ${new Date(this.checkedAt).toLocaleTimeString()}` : '';
    return signFor(statusOf(changed, newer, r.server), r.access, r.server, when);
  }

  /** Puts the signs on the explorer's folders; cheap, so it can run often. */
  paint(): void {
    const seen = new Set<string>();
    this.host.app.workspace.getLeavesOfType('file-explorer').forEach((leaf, at) => {
      // Not in Obsidian's public API. Its folder elements outlive scrolling.
      const items = (leaf.view as unknown as { fileItems?: Record<string, { selfEl?: HTMLElement }> }).fileItems;
      for (const [repoId, sign] of this.signs) {
        const folder = items?.[this.host.settings.repoMappings[repoId]?.vaultFolder ?? '']?.selfEl;
        if (!folder) continue;
        const key = `${at}:${repoId}`;
        seen.add(key);
        let badge = this.badges.get(key);
        if (!badge || this.homes.get(key) !== folder) {
          badge?.remove();
          badge = folder.createSpan();
          this.badges.set(key, badge);
          this.homes.set(key, folder);
          badge.onclick = e => {
            // Not a click on the folder: it must not open or close.
            e.stopPropagation();
            e.preventDefault();
            this.host.sync(repoId);
          };
        }
        badge.style.cssText = '';
        Object.assign(badge.style, {
          display: 'inline-flex', flexShrink: '0', alignSelf: 'center', marginLeft: '6px',
          borderRadius: '50%', color: sign.color, border: sign.border, cursor: 'pointer',
          boxSizing: 'border-box', width: '14px', height: '14px',
          alignItems: 'center', justifyContent: 'center',
        });
        setIcon(badge, sign.icon);
        // Obsidian sizes its icons from this variable.
        badge.style.setProperty?.('--icon-size', '9px');
        badge.setAttribute('aria-label', sign.label);
      }
    });
    for (const [key, badge] of this.badges) {
      if (seen.has(key)) continue;
      badge.remove();
      this.badges.delete(key);
      this.homes.delete(key);
    }
  }

  destroy(): void {
    this.signs = new Map();
    this.paint();
  }
}
