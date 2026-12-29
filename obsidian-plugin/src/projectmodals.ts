import { Modal, Notice, Setting } from 'obsidian';
import type PubObsPlugin from './main';
import { FolderSuggest } from './foldersuggest';
import type { RepoInfo } from './types';

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

export class NewProjectModal extends Modal {
  private name = '';
  private folder = '';

  constructor(private plugin: PubObsPlugin, private done: () => void) {
    super(plugin.app);
  }

  onOpen(): void {
    this.titleEl.setText('New project');
    new Setting(this.contentEl)
      .setName('Name')
      .addText(t => t.onChange(v => { this.name = v.trim(); }));
    new Setting(this.contentEl)
      .setName('Vault folder')
      .setDesc('The notes in this folder are synced to the project.')
      .addText(t => {
        t.setPlaceholder('Select vault folder…').onChange(v => { this.folder = v.trim(); });
        new FolderSuggest(this.app, t.inputEl).onSelect(f => {
          t.setValue(f.path);
          this.folder = f.path;
        });
      });
    new Setting(this.contentEl)
      .addButton(b => b.setButtonText('Create').setCta().onClick(async () => {
        if (!this.name || !this.folder) {
          new Notice('Enter a name and pick a folder');
          return;
        }
        b.setDisabled(true);
        try {
          await this.create();
        } catch (e) {
          new Notice(`PubObs: could not create the project — ${errText(e)}`, 8000);
          b.setDisabled(false);
        }
      }));
  }

  private async create(): Promise<void> {
    const { id } = await this.plugin.client.createRepo(this.name);
    // The project exists from here on: a failure below must not invite a
    // second Create.
    this.close();
    try {
      await this.plugin.refreshRepoList();
      const linked = await this.plugin.folderGuard.claim(id, this.folder);
      new Notice(linked.ok
        ? `PubObs: created "${this.name}". Sync to publish the folder.`
        : `PubObs: created "${this.name}", but the folder was not linked — ${linked.reason}`, 8000);
    } catch (e) {
      new Notice(`PubObs: created "${this.name}", but linking it failed — ${errText(e)}. Use "Refresh repo list".`, 8000);
    }
    this.done();
  }

  onClose(): void {
    this.contentEl.empty();
  }
}

export class EditProjectModal extends Modal {
  private name: string;
  private guest: boolean;

  constructor(
    private plugin: PubObsPlugin,
    private repo: RepoInfo,
    private renameAllowed: boolean,
    private done: () => void,
  ) {
    super(plugin.app);
    this.name = repo.name;
    this.guest = !!repo.allow_guest;
  }

  onOpen(): void {
    this.titleEl.setText(`Edit ${this.repo.name}`);
    const nameRow = new Setting(this.contentEl)
      .setName('Name')
      .addText(t => t.setValue(this.name).setDisabled(!this.renameAllowed).onChange(v => { this.name = v.trim(); }));
    if (!this.renameAllowed) nameRow.setDesc('Update the PubObs server to rename git projects.');
    new Setting(this.contentEl)
      .setName('Guest access')
      .setDesc('Anyone can read this project without signing in.')
      .addToggle(t => t.setValue(this.guest).onChange(v => { this.guest = v; }));
    new Setting(this.contentEl)
      .addButton(b => b.setButtonText('Save').setCta().onClick(async () => {
        if (!this.name) {
          new Notice('Enter a name');
          return;
        }
        b.setDisabled(true);
        try {
          if (this.name !== this.repo.name) await this.plugin.client.updateRepo(this.repo, this.name);
          if (this.guest !== !!this.repo.allow_guest) await this.plugin.client.setGuestAccess(this.repo.id, this.guest);
          this.close();
          await this.plugin.refreshRepoList();
          this.done();
        } catch (e) {
          new Notice(`PubObs: could not save — ${errText(e)}`, 8000);
          b.setDisabled(false);
        }
      }));
  }

  onClose(): void {
    this.contentEl.empty();
  }
}
