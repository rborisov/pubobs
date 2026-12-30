import { Plugin, Notice, TAbstractFile, TFile, TFolder } from 'obsidian';
import { HISTORY_VIEW, HistoryView, canHaveHistory, openHistory } from './historyview';
import { resolveHistoryTarget } from './history';
import { fileMenu, type FileAction } from './filemenu';
import { shareCopiedText } from './projects';
import { FolderSigns } from './foldersign';
import { BackendClient } from './client';
import { AuthFlow } from './auth';
import { SyncManager } from './sync';
import { switchAccount } from './account';
import { FolderGuard } from './folderguard';
import { coalesce } from './coalesce';
import type { MarkerFS } from './folders';
import { PubObsSettingTab } from './settings';
import { DEFAULT_SETTINGS } from './types';
import type { PubObsSettings, RepoInfo } from './types';

export default class PubObsPlugin extends Plugin {
  settings!: PubObsSettings;
  client!: BackendClient;
  authFlow!: AuthFlow;
  syncManager!: SyncManager;
  folderGuard!: FolderGuard;
  private reconcileTimer: ReturnType<typeof setTimeout> | null = null;
  private settingTab!: PubObsSettingTab;
  private signs: FolderSigns | null = null;
  private signTimer: ReturnType<typeof setTimeout> | null = null;

  async onload(): Promise<void> {
    await this.loadSettings();

    this.client = new BackendClient(this.settings, () => this.saveSettings());
    this.authFlow = new AuthFlow(this.client, () => this.settings.backendUrl, () => this.syncManager.idle());
    this.folderGuard = new FolderGuard(
      this.app.vault.adapter as unknown as MarkerFS,
      this.settings,
      () => this.saveSettings(),
      (id, folder, sub) => this.client.upsertFolderMapping(id, folder, sub),
      msg => new Notice(`Pentaflake: ${msg}`, 10000),
    );
    this.syncManager = new SyncManager(this.app, this.client, this.settings, () => this.saveSettings(), this.folderGuard);

    const reconcile = coalesce(async () => {
      try {
        await this.folderGuard.reconcileAll();
      } catch (e: unknown) {
        new Notice(`Pentaflake: folder check failed — ${e instanceof Error ? e.message : String(e)}`);
      }
    });

    this.app.workspace.onLayoutReady(async () => {
      // Registered only now: Obsidian fires a create event per existing file
      // while the vault loads, which must not trigger a reconcile each.
      // Only folder changes can move or remove a marker; note edits are ignored.
      const onFolderEvent = (file: TAbstractFile) => {
        if (!(file instanceof TFolder) && 'extension' in file) return;
        this.folderGuard.invalidate();
        if (this.reconcileTimer) clearTimeout(this.reconcileTimer);
        this.reconcileTimer = setTimeout(() => {
          this.reconcileTimer = null;
          void reconcile();
        }, 1000);
      };
      this.registerEvent(this.app.vault.on('rename', onFolderEvent));
      this.registerEvent(this.app.vault.on('delete', onFolderEvent));
      this.registerEvent(this.app.vault.on('create', onFolderEvent));

      try {
        await this.folderGuard.bootstrap();
      } catch (e: unknown) {
        new Notice(`Pentaflake: folder check failed — ${e instanceof Error ? e.message : String(e)}`);
      }
      await reconcile();
      this.startFolderSigns();
    });

    this.registerObsidianProtocolHandler('pubobs-callback', async params => {
      await this.authFlow.handleCallback(
        params,
        async () => {
          await this.saveSettings();
          new Notice('Pentaflake: signed in successfully');
          await this.refreshRepoList();
          this.settingTab.display();
          this.refreshHistoryTabs();
        },
        msg => new Notice(`Pentaflake auth error: ${msg}`),
      );
    });

    this.registerView(HISTORY_VIEW, leaf => new HistoryView(leaf, this));

    this.addCommand({
      id: 'sync-all',
      name: 'Sync all repos',
      callback: async () => {
        await this.syncAllRepos();
      },
    });

    this.addCommand({
      id: 'force-resync-all',
      name: 'Force re-sync all notes',
      callback: async () => {
        await this.syncAllRepos({ force: true });
      },
    });

    this.addCommand({
      id: 'copy-share-link',
      name: 'Copy share link for this note',
      // checkCallback lets Obsidian hide/disable this command from the
      // palette entirely when the active file isn't a currently-synced note
      // in a currently-configured repo, rather than showing it and failing.
      checkCallback: (checking: boolean) => {
        const target = this.resolveActiveNoteTarget();
        if (!target) return false;
        if (!checking) void this.copyShareLinkForNote(target.repoId, target.repoPath);
        return true;
      },
    });

    this.addCommand({
      id: 'show-file-history',
      name: 'Show file history',
      checkCallback: (checking: boolean) => {
        const file = this.app.workspace.getActiveFile();
        if (!file || !canHaveHistory(file, this.settings)) return false;
        if (!checking) this.showHistory(file);
        return true;
      },
    });

    this.registerEvent(this.app.workspace.on('file-menu', (menu, file) => {
      if (!(file instanceof TFile)) return;
      const entries = fileMenu(file, this.settings);
      if (!entries) return;
      const { repoId, repoPath } = entries;
      const items: Record<FileAction, [title: string, icon: string, run: () => void]> = {
        'sync-file': ['Sync file', 'upload-cloud', () => void this.syncOne(repoId, { only: repoPath })],
        'sync-project': ['Sync project', 'refresh-cw', () => void this.syncOne(repoId)],
        share: ['Copy share link', 'link', () => void this.copyShareLinkForNote(repoId, repoPath)],
        history: ['File history', 'history', () => this.showHistory(file)],
      };
      for (const action of entries.actions) {
        const [title, icon, run] = items[action];
        // One section, so Obsidian draws them as a block of their own.
        menu.addItem(item => item.setSection('pubobs').setTitle(title).setIcon(icon).onClick(run));
      }
    }));

    this.settingTab = new PubObsSettingTab(this.app, this);
    this.addSettingTab(this.settingTab);
  }

  onunload(): void {
    if (this.reconcileTimer) clearTimeout(this.reconcileTimer);
    this.reconcileTimer = null;
    if (this.signTimer) clearTimeout(this.signTimer);
    this.signTimer = null;
    this.signs?.destroy();
    this.signs = null;
  }

  private startFolderSigns(): void {
    this.signs = new FolderSigns({
      app: this.app,
      client: this.client,
      settings: this.settings,
      sync: id => void this.syncOne(id),
    });
    const changed = () => this.redrawSignsSoon();
    this.registerEvent(this.app.vault.on('modify', changed));
    this.registerEvent(this.app.vault.on('create', changed));
    this.registerEvent(this.app.vault.on('delete', changed));
    this.registerEvent(this.app.vault.on('rename', changed));
    // The explorer can be opened or rebuilt at any time.
    this.registerEvent(this.app.workspace.on('layout-change', () => this.signs?.paint()));
    this.registerInterval(window.setInterval(() => void this.signs?.check(), 5 * 60 * 1000));
    void this.signs.check();
  }

  private redrawSignsSoon(): void {
    if (this.signTimer) clearTimeout(this.signTimer);
    this.signTimer = setTimeout(() => {
      this.signTimer = null;
      void this.signs?.update();
    }, 1000);
  }

  private async syncAllRepos(opts?: { force?: boolean }): Promise<void> {
    const repoIds = Object.keys(this.settings.repoMappings);
    if (repoIds.length === 0) {
      new Notice('Pentaflake: no repos configured — open Settings to add one');
      return;
    }
    for (const id of repoIds) await this.syncOne(id, opts);
  }

  private async syncOne(repoId: string, opts?: { force?: boolean; only?: string }): Promise<void> {
    try {
      await this.syncManager.syncRepo(repoId, opts);
    } catch (e: unknown) {
      new Notice(`Pentaflake sync failed (${repoId}): ` + (e instanceof Error ? e.message : String(e)));
    }
    this.refreshHistoryTabs();
    void this.signs?.check();
  }

  private showHistory(file: TFile): void {
    const target = resolveHistoryTarget(file.path, this.settings);
    if ('reason' in target) {
      new Notice(`Pentaflake: ${target.reason}`);
      return;
    }
    void openHistory(this.app, file.path, this.settings.historyFollowsNote);
  }

  private refreshHistoryTabs(): void {
    for (const leaf of this.app.workspace.getLeavesOfType(HISTORY_VIEW)) {
      // A tab that was never looked at loads fresh when it is.
      if (leaf.view instanceof HistoryView) void leaf.view.refresh();
    }
  }

  async loadSettings(): Promise<void> {
    this.settings = Object.assign({}, DEFAULT_SETTINGS, await this.loadData());
  }

  async saveSettings(): Promise<void> {
    await this.saveData(this.settings);
    // A folder may have been linked or unlinked. A newly linked one has not
    // been asked about yet; an unchanged project costs one request.
    this.redrawSignsSoon();
  }

  // resolveActiveNoteTarget determines whether the active file maps to a
  // currently-synced note in a currently-configured repo, mirroring the same
  // vaultFolder/subfolder → repoPath transform SyncManager uses, and the same
  // "vaultFolder must be set" precondition SyncManager.syncRepo enforces
  // before it will sync a repo at all. Returns null when the active file
  // isn't under any configured repo mapping, or hasn't been synced yet
  // (no stored hash for it) — the /share endpoint needs the note to already
  // exist server-side.
  private resolveActiveNoteTarget(): { repoId: string; repoPath: string } | null {
    const file = this.app.workspace.getActiveFile();
    if (!file || file.extension !== 'md') return null;

    for (const [repoId, mapping] of Object.entries(this.settings.repoMappings)) {
      const { vaultFolder, subfolder } = mapping;
      if (mapping.unavailable || !vaultFolder || !file.path.startsWith(vaultFolder + '/')) continue;
      const relative = file.path.slice(vaultFolder.length + 1);
      const repoPath = subfolder ? `${subfolder.replace(/\/$/, '')}/${relative}` : relative;
      if (!this.settings.syncHashes[repoId]?.[repoPath]) continue;
      return { repoId, repoPath };
    }
    return null;
  }

  private async copyShareLinkForNote(repoId: string, repoPath: string): Promise<void> {
    try {
      await this.client.shareNote(repoId, repoPath, 'restricted');
      const base = this.settings.backendUrl.replace(/\/$/, '');
      const url = `${base}/#/read/${repoId}/${repoPath}`;
      await navigator.clipboard.writeText(url);
      const repo = await this.client.listRepos().then(r => r.find(x => x.id === repoId), () => undefined);
      new Notice(shareCopiedText(repo ? !!repo.allow_guest : undefined), 8000);
    } catch (e: unknown) {
      new Notice(`Pentaflake: failed to copy share link — ${e instanceof Error ? e.message : String(e)}`);
    }
  }

  /** Syncs what the current account can, then opens the sign-in page. */
  async switchAccount(confirm: (problems: string[]) => Promise<boolean>): Promise<void> {
    await switchAccount({
      busy: () => this.syncManager.busy(),
      projects: () => Object.entries(this.settings.repoMappings)
        .filter(([, m]) => m.vaultFolder && !m.unavailable)
        .map(([id, m]) => ({ id, name: m.repoName })),
      sync: id => this.syncManager.syncAndReport(id),
      confirm,
      signIn: () => this.authFlow.beginAuth(),
      notify: m => { new Notice(`Pentaflake: ${m}`, 8000); },
    });
    this.refreshHistoryTabs();
    void this.signs?.check();
  }

  async refreshRepoList(): Promise<void> {
    const repos: RepoInfo[] = await this.client.listRepos();
    const liveIds = new Set(repos.map(r => r.id));

    // Projects this account does not get: gone, or another account's.
    for (const [id, mapping] of Object.entries(this.settings.repoMappings)) {
      if (liveIds.has(id)) continue;
      // Dropping a linked folder would lose what was synced to it, and the next
      // sync would publish old files over newer ones. Only Unlink does that.
      if (mapping.vaultFolder) {
        mapping.unavailable = true;
        continue;
      }
      await this.folderGuard.release(id);
      delete this.settings.repoMappings[id];
    }

    for (const repo of repos) {
      if (!this.settings.repoMappings[repo.id]) {
        this.settings.repoMappings[repo.id] = {
          repoName: repo.name,
          vaultFolder: '',
          subfolder: '',
          contentBackend: repo.content_backend,
        };
      } else {
        this.settings.repoMappings[repo.id].repoName = repo.name;
        this.settings.repoMappings[repo.id].contentBackend = repo.content_backend;
        delete this.settings.repoMappings[repo.id].unavailable;
      }
    }
    // The refresh must never fail because of the marker scan.
    try { await this.folderGuard.bootstrap(); } catch (e) { console.error('[Pentaflake] marker bootstrap failed:', e); }
    await this.saveSettings();
    void this.signs?.check();
  }
}
