import { Modal, Notice, Setting } from 'obsidian';
import type PubObsPlugin from './main';
import { FolderSuggest } from './foldersuggest';
import { createLinkedProject } from './projects';
import type { RepoInfo } from './types';

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

export class NewProjectModal extends Modal {
  private name = '';
  private folderInput?: HTMLInputElement;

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
        t.setPlaceholder('Select vault folder…');
        this.folderInput = t.inputEl;
        new FolderSuggest(this.app, t.inputEl);
      });
    new Setting(this.contentEl)
      .addButton(b => b.setButtonText('Create').setCta().onClick(async () => {
        // Read what the field shows: the picker fills it without a change event.
        const folder = this.folderInput?.value.trim() ?? '';
        if (!this.name || !folder) {
          new Notice('Enter a name and pick a folder');
          return;
        }
        b.setDisabled(true);
        try {
          if (!await this.create(folder)) b.setDisabled(false);
        } catch (e) {
          new Notice(`Pentaflake: could not create the project — ${errText(e)}`, 8000);
          b.setDisabled(false);
        }
      }));
  }

  /** False when nothing was created, so the dialog stays for another try. */
  private async create(folder: string): Promise<boolean> {
    const result = await createLinkedProject({
      check: f => this.plugin.folderGuard.check(f),
      create: name => this.plugin.client.createRepo(name),
      refresh: () => this.plugin.refreshRepoList(),
      claim: (id, f) => this.plugin.folderGuard.claim(id, f),
    }, this.name, folder);
    if (!result.created) {
      new Notice(`Pentaflake: ${result.reason}`, 8000);
      return false;
    }
    this.close();
    new Notice(result.unlinked
      ? `Pentaflake: created "${this.name}", but the folder was not linked — ${result.unlinked}`
      : `Pentaflake: created "${this.name}". Sync to publish the folder.`, 8000);
    this.done();
    return true;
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
    if (!this.renameAllowed) nameRow.setDesc('Update the Pentaflake server to rename git projects.');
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
          new Notice(`Pentaflake: could not save — ${errText(e)}`, 8000);
          b.setDisabled(false);
        }
      }));
  }

  onClose(): void {
    this.contentEl.empty();
  }
}
