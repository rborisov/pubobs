// File history as a workspace tab, meant to sit beside the note it is about.
import { App, ItemView, Modal, Notice, Setting, TAbstractFile, TFile, ViewStateResult, WorkspaceLeaf } from 'obsidian';
import type { BackendClient } from './client';
import { diffLines, historyErrorText, resolveHistoryTarget, restoreVersion, stripPluginBlock } from './history';
import { isDataFilePath, parseDataFileExtensions } from './datafiles';
import { storedForm } from './sync';
import type { FolderGuard } from './folderguard';
import type { FileVersion, PubObsSettings } from './types';

export const HISTORY_VIEW = 'pubobs-history';

// The server's history page size: a full page means there may be more.
const PAGE_SIZE = 50;
// Obsidian saves a note every couple of seconds while it is being typed in.
const REDRAW_DELAY = 500;

export interface HistoryHost {
  app: App;
  client: BackendClient;
  settings: PubObsSettings;
  saveSettings(): Promise<void>;
  folderGuard: FolderGuard;
}

export function canHaveHistory(file: TFile, settings: PubObsSettings): boolean {
  return file.extension === 'md'
    || isDataFilePath(file.path, parseDataFileExtensions(settings.dataFileExtensions ?? ''));
}

/**
 * Shows the history of path: in the tab already showing it, or a new one split
 * off beside the note. When the tab follows the current note there is only one.
 */
export async function openHistory(app: App, path: string, follows: boolean): Promise<void> {
  const open = app.workspace.getLeavesOfType(HISTORY_VIEW);
  // getViewState, not view: a tab that was never looked at has no view yet.
  const existing = follows ? open[0] : open.find(l => l.getViewState().state?.path === path);
  const leaf = existing ?? app.workspace.getLeaf('split', 'vertical');
  if (!existing || existing.getViewState().state?.path !== path) {
    await leaf.setViewState({ type: HISTORY_VIEW, state: { path } });
  }
  app.workspace.revealLeaf(leaf);
}

class RestoreConfirm extends Modal {
  private answer = false;

  constructor(app: App, private message: string, private done: (ok: boolean) => void) {
    super(app);
  }

  onOpen(): void {
    this.contentEl.createEl('p', { text: this.message });
    new Setting(this.contentEl)
      .addButton(b => b.setButtonText('Cancel').onClick(() => this.close()))
      .addButton(b => b.setButtonText('Restore').setWarning().onClick(() => {
        this.answer = true;
        this.close();
      }));
  }

  onClose(): void {
    this.contentEl.empty();
    this.done(this.answer);
  }
}

export class HistoryView extends ItemView {
  private path = '';
  private versions: FileVersion[] = [];
  private hasMore = false;
  private selected: number | null = null;
  private oldText: string | null = null;
  private showOld = false;
  // Bumped whenever the list starts over, so a slow answer for the previous
  // file is dropped.
  private generation = 0;
  private redrawTimer: ReturnType<typeof setTimeout> | null = null;
  private fileNameEl!: HTMLElement;
  private listEl!: HTMLElement;
  private moreEl!: HTMLElement;
  private detailEl!: HTMLElement;
  private bodyEl: HTMLElement | null = null;

  constructor(leaf: WorkspaceLeaf, private host: HistoryHost) {
    super(leaf);
  }

  getViewType(): string { return HISTORY_VIEW; }
  getIcon(): string { return 'history'; }

  getDisplayText(): string {
    return this.path ? `History: ${this.path.split('/').pop()}` : 'File history';
  }

  getState(): Record<string, unknown> {
    return { path: this.path };
  }

  async setState(state: unknown, result: ViewStateResult): Promise<void> {
    const path = (state as { path?: unknown } | null)?.path;
    await super.setState(state, result);
    if (typeof path === 'string' && path !== this.path) {
      this.path = path;
      // Not awaited: Obsidian drops a tab change requested while this call is
      // still running, which would leave a following tab on the old note.
      void this.refresh();
    }
  }

  async onOpen(): Promise<void> {
    this.contentEl.empty();
    this.fileNameEl = this.contentEl.createEl('h4');
    this.listEl = this.contentEl.createDiv();
    this.listEl.style.cssText = 'max-height:30vh;overflow-y:auto';
    this.moreEl = this.contentEl.createDiv();
    this.detailEl = this.contentEl.createDiv();

    this.addAction('refresh-cw', 'Refresh', () => { void this.refresh(); });
    const { vault, workspace } = this.host.app;
    this.registerEvent(vault.on('modify', f => { if (f.path === this.path) this.redrawSoon(); }));
    this.registerEvent(vault.on('rename', (f: TAbstractFile, oldPath: string) => {
      if (oldPath === this.path) void this.follow(f.path);
    }));
    this.registerEvent(vault.on('delete', f => { if (f.path === this.path) void this.refresh(); }));
    this.registerEvent(workspace.on('file-open', file => {
      if (!this.host.settings.historyFollowsNote) return;
      if (file && file.path !== this.path && canHaveHistory(file, this.host.settings)) void this.follow(file.path);
    }));
  }

  async onClose(): Promise<void> {
    if (this.redrawTimer) clearTimeout(this.redrawTimer);
    this.redrawTimer = null;
    this.generation++;
    this.contentEl.empty();
  }

  // Through the leaf, so the tab's title and saved state change with it.
  private async follow(path: string): Promise<void> {
    await this.leaf.setViewState({ type: HISTORY_VIEW, state: { path } });
  }

  private file(): TFile | null {
    const f = this.host.app.vault.getAbstractFileByPath(this.path);
    return f instanceof TFile ? f : null;
  }

  private target(): { repoId: string; repoPath: string } | { reason: string } {
    if (!this.file()) return { reason: 'This file is no longer in the vault.' };
    return resolveHistoryTarget(this.path, this.host.settings);
  }

  /** Loads the history again, keeping the picked version if it is still listed. */
  async refresh(): Promise<void> {
    const generation = ++this.generation;
    this.fileNameEl.setText(this.path.split('/').pop() ?? '');
    // Obsidian renames the tab itself, but not the title bar inside it.
    (this as unknown as { titleEl?: HTMLElement }).titleEl?.setText(this.getDisplayText());
    this.versions = [];
    this.hasMore = false;
    this.moreEl.empty();
    const target = this.target();
    if ('reason' in target) {
      this.clearSelection();
      this.listEl.setText(target.reason);
      return;
    }
    this.listEl.setText('Loading…');
    await this.loadPage(generation);
    if (generation !== this.generation) return;
    const picked = this.versions.find(v => v.seq === this.selected);
    if (picked) await this.show(picked);
    else this.clearSelection();
  }

  private clearSelection(): void {
    this.selected = null;
    this.oldText = null;
    this.bodyEl = null;
    this.detailEl.empty();
  }

  private async loadPage(generation: number): Promise<void> {
    const target = this.target();
    if ('reason' in target) return;
    const before = this.versions[this.versions.length - 1]?.seq;
    try {
      const page = await this.host.client.fileHistory(target.repoId, target.repoPath, before);
      if (generation !== this.generation) return;
      this.versions.push(...page);
      this.hasMore = page.length === PAGE_SIZE;
      this.renderList();
    } catch (e) {
      if (generation !== this.generation) return;
      if (before === undefined) this.listEl.setText(historyErrorText(e));
      else new Notice(`Pentaflake: ${historyErrorText(e)}`);
    }
  }

  private renderList(): void {
    this.listEl.empty();
    if (this.versions.length === 0) this.listEl.setText('No versions yet.');
    this.versions.forEach((v, i) => {
      const parts = [new Date(v.created_at).toLocaleString(), v.author_name];
      if (v.kind === 'deleted') parts.push('(deleted)');
      if (i === 0) parts.push('(current)');
      const row = this.listEl.createEl('button', { text: parts.join(' · ') });
      row.style.cssText = 'display:block;width:100%;text-align:left;margin-bottom:2px';
      if (v.seq === this.selected) row.addClass('mod-cta');
      row.onclick = () => {
        this.selected = v.seq;
        this.showOld = false;
        this.renderList();
        void this.show(v);
      };
    });
    this.moreEl.empty();
    if (this.hasMore) {
      const more = this.moreEl.createEl('button', { text: 'Show more' });
      more.onclick = () => { more.disabled = true; void this.loadPage(this.generation); };
    }
  }

  private async show(v: FileVersion): Promise<void> {
    this.oldText = null;
    this.bodyEl = null;
    this.detailEl.empty();
    if (v.kind === 'deleted') {
      this.detailEl.createEl('p', { text: 'The file was deleted in this version.' });
      return;
    }
    const target = this.target();
    if ('reason' in target) return;
    this.detailEl.setText('Loading…');
    const generation = this.generation;
    // A later click wins over a slow earlier one.
    const stale = () => generation !== this.generation || this.selected !== v.seq;
    let text: string;
    try {
      text = await this.host.client.readVersion(target.repoId, v.seq, target.repoPath);
    } catch (e) {
      if (!stale()) this.detailEl.setText(historyErrorText(e));
      return;
    }
    if (stale()) return;
    this.oldText = text;
    await this.renderDetail();
  }

  private redrawSoon(): void {
    if (this.redrawTimer) clearTimeout(this.redrawTimer);
    this.redrawTimer = setTimeout(() => {
      this.redrawTimer = null;
      void this.renderDetail();
    }, REDRAW_DELAY);
  }

  /** Compares the picked version with the file as it is now. */
  private async renderDetail(): Promise<void> {
    const file = this.file();
    const raw = this.oldText;
    if (raw === null || !file) return;
    let oldText = raw;
    let local: string;
    try {
      local = await this.host.app.vault.read(file);
    } catch (e) {
      this.detailEl.setText(historyErrorText(e));
      return;
    }
    if (this.oldText !== raw) return;
    if (file.extension === 'md') {
      // Compare like with like: sync rewrites a note that uses plugins.
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      local = stripPluginBlock(storedForm(local, (this.host.app as any).plugins?.manifests ?? {}));
      oldText = stripPluginBlock(oldText);
    }

    const scroll = this.bodyEl?.scrollTop ?? 0;
    this.detailEl.empty();
    const diff = diffLines(oldText, local);
    const heading = this.detailEl.createEl('p');
    const actions = new Setting(this.detailEl);
    const body = this.bodyEl = this.detailEl.createEl('pre');
    body.style.cssText = 'white-space:pre-wrap;user-select:text';

    const draw = () => {
      body.empty();
      if (this.showOld || !diff) {
        heading.setText(diff ? 'This version' : 'This version (too large to compare)');
        body.createEl('div', { text: oldText });
        return;
      }
      const same = diff.every(l => l.type === 'same');
      heading.setText(same ? 'Same as your file.' : 'Changes from this version to your file');
      for (const line of diff) {
        const el = body.createEl('div', { text: `${{ same: ' ', add: '+', del: '-' }[line.type]} ${line.text}` });
        if (line.type === 'add') el.style.color = 'var(--color-green)';
        if (line.type === 'del') el.style.color = 'var(--color-red)';
      }
    };
    draw();
    body.scrollTop = scroll;

    if (diff) {
      actions.addButton(b => b.setButtonText(this.showOld ? 'Show changes' : 'Show old text').onClick(() => {
        this.showOld = !this.showOld;
        b.setButtonText(this.showOld ? 'Show changes' : 'Show old text');
        draw();
      }));
    }
    actions.addButton(b => b.setButtonText('Restore').setCta().onClick(() => void this.restore(oldText)));
  }

  // What is typed but not yet on disk would otherwise be lost unasked.
  private async saveEditors(file: TFile): Promise<void> {
    for (const leaf of this.host.app.workspace.getLeavesOfType('markdown')) {
      const view = leaf.view as unknown as { file?: TFile; save?: () => Promise<void> };
      if (view.file === file) await view.save?.();
    }
  }

  private async restore(oldText: string): Promise<void> {
    const file = this.file();
    const target = this.target();
    if (!file || 'reason' in target) {
      new Notice(`Pentaflake: ${'reason' in target ? target.reason : 'This file is no longer in the vault.'}`);
      return;
    }
    const { repoId, repoPath } = target;
    const { client, settings, folderGuard, app } = this.host;
    if (folderGuard.isBusy(repoId)) {
      new Notice('Pentaflake: this project is syncing; try again when it finishes.');
      return;
    }
    try {
      // The tab can be old: never publish over a version it has not listed.
      const latest = await client.fileHistory(repoId, repoPath);
      if (latest[0]?.seq !== this.versions[0]?.seq) {
        new Notice('Pentaflake: a newer version has arrived. Check the list, then restore again.', 8000);
        await this.refresh();
        return;
      }
      await this.saveEditors(file);
      const done = await restoreVersion({
        settings,
        repoId,
        repoPath,
        saveSettings: () => this.host.saveSettings(),
        newest: async () => {
          const top = this.versions[0];
          return top.kind === 'deleted' ? null : client.readVersion(repoId, top.seq, repoPath);
        },
        read: () => app.vault.read(file),
        write: text => app.vault.modify(file, text),
        confirm: message => new Promise(resolve => new RestoreConfirm(app, message, resolve).open()),
      }, oldText);
      if (!done) return;
      new Notice(`Pentaflake: restored "${file.name}". Sync to publish it.`);
      await this.renderDetail();
    } catch (e) {
      new Notice(`Pentaflake: restore failed — ${historyErrorText(e)}`);
    }
  }
}
