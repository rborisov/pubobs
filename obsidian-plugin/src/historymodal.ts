import { App, Modal, Notice, Setting, TFile } from 'obsidian';
import type { BackendClient } from './client';
import { diffLines, historyErrorText, restoreVersion, stripPluginBlock } from './history';
import { storedForm } from './sync';
import type { FolderGuard } from './folderguard';
import type { FileVersion, PubObsSettings } from './types';

// The server's history page size: a full page means there may be more.
const PAGE_SIZE = 50;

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

export class HistoryModal extends Modal {
  private versions: FileVersion[] = [];
  private selected: number | null = null;
  private listEl!: HTMLElement;
  private detailEl!: HTMLElement;
  private moreEl!: HTMLElement;

  constructor(
    app: App,
    private client: BackendClient,
    private settings: PubObsSettings,
    private file: TFile,
    private target: { repoId: string; repoPath: string },
    private saveSettings: () => Promise<void>,
    private guard: FolderGuard,
  ) {
    super(app);
  }

  onOpen(): void {
    this.modalEl.style.width = 'min(800px, 90vw)';
    this.titleEl.setText(`History: ${this.file.name}`);
    this.listEl = this.contentEl.createDiv();
    this.listEl.style.cssText = 'max-height:30vh;overflow-y:auto';
    this.moreEl = this.contentEl.createDiv();
    this.detailEl = this.contentEl.createDiv();
    this.listEl.setText('Loading…');
    void this.load();
  }

  onClose(): void {
    this.contentEl.empty();
  }

  private async load(): Promise<void> {
    const before = this.versions[this.versions.length - 1]?.seq;
    try {
      const page = await this.client.fileHistory(this.target.repoId, this.target.repoPath, before);
      this.versions.push(...page);
      this.renderList(page.length === PAGE_SIZE);
    } catch (e) {
      if (before === undefined) this.listEl.setText(historyErrorText(e));
      else new Notice(`PubObs: ${historyErrorText(e)}`);
    }
  }

  private renderList(hasMore: boolean): void {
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
        this.renderList(hasMore);
        void this.show(v);
      };
    });
    this.moreEl.empty();
    if (hasMore) {
      const more = this.moreEl.createEl('button', { text: 'Show more' });
      more.onclick = () => { more.disabled = true; void this.load(); };
    }
  }

  private async show(v: FileVersion): Promise<void> {
    this.detailEl.empty();
    if (v.kind === 'deleted') {
      this.detailEl.createEl('p', { text: 'The file was deleted in this version.' });
      return;
    }
    this.detailEl.setText('Loading…');
    let oldText: string;
    let local: string;
    try {
      oldText = await this.client.readVersion(this.target.repoId, v.seq, this.target.repoPath);
      local = await this.app.vault.read(this.file);
      if (this.file.extension === 'md') {
        // Compare like with like: sync rewrites a note that uses plugins.
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        local = stripPluginBlock(storedForm(local, (this.app as any).plugins?.manifests ?? {}));
        oldText = stripPluginBlock(oldText);
      }
    } catch (e) {
      if (this.selected === v.seq) this.detailEl.setText(historyErrorText(e));
      return;
    }
    // A later click wins over a slow earlier one.
    if (this.selected !== v.seq) return;
    this.renderDetail(oldText, local);
  }

  private renderDetail(oldText: string, local: string): void {
    this.detailEl.empty();
    const diff = diffLines(oldText, local);
    const heading = this.detailEl.createEl('p');
    const body = this.detailEl.createEl('pre');
    body.style.cssText = 'max-height:35vh;overflow:auto;white-space:pre-wrap;user-select:text';
    let showOld = diff === null;

    const draw = () => {
      body.empty();
      if (showOld || !diff) {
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

    const actions = new Setting(this.detailEl);
    if (diff) {
      actions.addButton(b => b.setButtonText('Show old text').onClick(() => {
        showOld = !showOld;
        b.setButtonText(showOld ? 'Show changes' : 'Show old text');
        draw();
      }));
    }
    actions.addButton(b => b.setButtonText('Restore').setCta().onClick(() => void this.restore(oldText)));
  }

  private async restore(oldText: string): Promise<void> {
    const { repoId, repoPath } = this.target;
    if (this.guard.isBusy(repoId)) {
      new Notice('PubObs: this project is syncing; try again when it finishes.');
      return;
    }
    try {
      const done = await restoreVersion({
        settings: this.settings,
        repoId,
        repoPath,
        saveSettings: this.saveSettings,
        newest: async () => {
          const top = this.versions[0];
          return top.kind === 'deleted' ? null : this.client.readVersion(repoId, top.seq, repoPath);
        },
        read: () => this.app.vault.read(this.file),
        write: text => this.app.vault.modify(this.file, text),
        confirm: message => new Promise(resolve => new RestoreConfirm(this.app, message, resolve).open()),
      }, oldText);
      if (!done) return;
      new Notice(`PubObs: restored "${this.file.name}". Sync to publish it.`);
      this.close();
    } catch (e) {
      new Notice(`PubObs: restore failed — ${historyErrorText(e)}`);
    }
  }
}
