import { App, PluginSettingTab, Setting, Notice, Modal } from 'obsidian';
import { FolderSuggest } from './foldersuggest';
import { NewProjectModal, EditProjectModal } from './projectmodals';
import { canCreate, canEdit, canRename } from './projects';
import type PubObsPlugin from './main';
import type { Me, RepoInfo } from './types';
import { showsGitCredentialUI } from './versioning';
import { createFolderCommitter } from './folders';

class ConfirmModal extends Modal {
  constructor(
    app: App, private message: string, private confirmLabel: string,
    private onConfirm: () => void, private onCancel: () => void = () => {},
  ) {
    super(app);
  }

  onOpen(): void {
    for (const line of this.message.split('\n')) this.contentEl.createEl('p', { text: line });
    new Setting(this.contentEl)
      .addButton(b => b.setButtonText('Cancel').onClick(() => this.close()))
      .addButton(b => b.setButtonText(this.confirmLabel).setWarning().onClick(() => {
        this.confirmed = true;
        this.close();
        this.onConfirm();
      }));
  }

  private confirmed = false;

  onClose(): void {
    this.contentEl.empty();
    // Cancel, Escape and a click outside all come here.
    if (!this.confirmed) this.onCancel();
  }
}

export class PubObsSettingTab extends PluginSettingTab {
  constructor(app: App, private plugin: PubObsPlugin) {
    super(app, plugin);
  }

  display(): void {
    const { containerEl } = this;
    containerEl.empty();

    new Setting(containerEl)
      .setName('Backend URL')
      .setDesc('Pentaflake server address, e.g. https://pubobs.example.com')
      .addText(text =>
        text
          .setPlaceholder('https://pubobs.example.com')
          .setValue(this.plugin.settings.backendUrl)
          .onChange(async v => {
            this.plugin.settings.backendUrl = v.trim();
            await this.plugin.saveSettings();
          })
      );

    new Setting(containerEl)
      .setName('History tab follows the current note')
      .setDesc('On: one history tab that shows whichever note you open. Off: each history tab stays on the note it was opened for.')
      .addToggle(toggle =>
        toggle
          .setValue(this.plugin.settings.historyFollowsNote)
          .onChange(async v => {
            this.plugin.settings.historyFollowsNote = v;
            await this.plugin.saveSettings();
          })
      );

    new Setting(containerEl)
      .setName('Data file types')
      .setDesc('Comma-separated extensions synced both ways alongside notes (Bases, CSV, JSON, YAML). Leave empty to sync notes only.')
      .addText(text =>
        text
          .setPlaceholder('base, csv, json, yaml, yml')
          .setValue(this.plugin.settings.dataFileExtensions)
          .onChange(async v => {
            this.plugin.settings.dataFileExtensions = v;
            await this.plugin.saveSettings();
          })
      );

    new Setting(containerEl)
      .setName('Data file size limit (MB)')
      .setDesc('Data files larger than this are skipped in both directions and named in the sync report. The server caps this at 25 MB.')
      .addText(text =>
        text
          .setPlaceholder('5')
          .setValue(String(this.plugin.settings.dataFileMaxMB))
          .onChange(async v => {
            const n = Number(v.trim());
            this.plugin.settings.dataFileMaxMB = Number.isFinite(n) && n > 0 ? n : 5;
            await this.plugin.saveSettings();
          })
      );

    const signedIn = !!this.plugin.settings.accessToken;
    const signIn = async () => {
      if (!this.plugin.settings.backendUrl) {
        new Notice('Set Backend URL first');
        return;
      }
      await this.plugin.authFlow.beginAuth();
    };
    const account = new Setting(containerEl)
      .setName('Authentication')
      .setDesc(signedIn ? 'Authenticated ✓' : 'Not authenticated')
      .addButton(btn => {
        btn.setButtonText(signedIn ? 'Switch account' : 'Sign in').setCta();
        btn.onClick(async () => {
          if (!signedIn) return signIn();
          btn.setDisabled(true);
          try {
            await this.plugin.switchAccount(problems => this.confirmSwitch(problems));
          } finally {
            btn.setDisabled(false);
          }
        });
      });

    // One fetch per display, shared by everything that needs the server.
    const server = this.fetchServer();
    if (signedIn) {
      void server.then(data => {
        if (data?.me?.email) account.setDesc(`Signed in as ${data.me.email}`);
        // Offline, or the session has ended: nothing to sync first.
        if (!data) account.addButton(b => b.setButtonText('Sign in').onClick(signIn));
      });
    }
    const rows = new Map<string, Setting>();

    if (this.plugin.settings.accessToken || Object.keys(this.plugin.settings.repoMappings).length > 0) {
      const heading = new Setting(containerEl).setName('Projects').setHeading();
      void server.then(data => {
        if (!data?.me || !canCreate(data.me)) return;
        heading.addButton(b => b.setButtonText('New project').setCta()
          .onClick(() => new NewProjectModal(this.plugin, () => this.display()).open()));
      });
    }

    if (Object.keys(this.plugin.settings.repoMappings).length > 0) {

      for (const [repoId, mapping] of Object.entries(this.plugin.settings.repoMappings)) {
        // Commit only on Enter, blur, or a picker selection — never per
        // keystroke, so a half-typed path is never claimed (marker written).
        let setField: (v: string) => void = () => {};
        const commit = createFolderCommitter({
          getCommitted: () => this.plugin.settings.repoMappings[repoId]?.vaultFolder ?? '',
          claim: next => this.plugin.folderGuard.claim(repoId, next),
          release: () => this.plugin.folderGuard.release(repoId),
          setField: v => setField(v),
          notify: m => { new Notice(m, 8000); },
        });

        const row = new Setting(containerEl);
        rows.set(repoId, row);
        row
          .setName(mapping.repoName)
          .setDesc(mapping.unavailable
            ? 'Not available to this account. Its folder stays linked.'
            : `Repo ID: ${repoId}`)
          .addText(text => {
            setField = v => text.setValue(v);
            text
              .setPlaceholder('Select vault folder…')
              .setValue(mapping.vaultFolder)
              .setDisabled(!!mapping.unavailable);
            text.inputEl.addEventListener('blur', () => { void commit(text.inputEl.value); });
            text.inputEl.addEventListener('keydown', (e: KeyboardEvent) => {
              if (e.key === 'Enter') { e.preventDefault(); text.inputEl.blur(); }
            });

            const suggest = new FolderSuggest(this.app, text.inputEl);
            suggest.onSelect(async (folder) => {
              text.setValue(folder.path);
              await commit(folder.path);
            });
          });
      }

      void server.then(data => {
        for (const [repoId, row] of rows) {
          const repo = data?.repos.find(r => r.id === repoId);
          const me = data?.me;
          if (repo && me && canEdit(me, repo)) {
            row.addButton(b => b.setButtonText('Edit')
              .onClick(() => new EditProjectModal(this.plugin, repo, canRename(me, repo), () => this.display()).open()));
          }
          if (this.plugin.settings.repoMappings[repoId]?.vaultFolder) {
            row.addButton(b => b.setButtonText('Unlink').onClick(() => this.confirmUnlink(repoId)));
          }
        }
      });

      // Duplicate-marker conflicts (async scan) render into a placeholder.
      const conflictsEl = containerEl.createDiv();
      void this.renderConflicts(conflictsEl);

      // Git credentials (git-backed repos only) are grouped by git provider
      // (host), not by repo: one token typically covers every repo on the
      // same host. Rendered once the server has answered, as it needs each
      // repo's remote URL. Tokens live only in the render closure — never in
      // this.plugin.settings / saveData, and the backend never returns a
      // saved token.
      const gitCredsEl = containerEl.createDiv();
      void server.then(data => { if (data) this.renderGitCredentials(gitCredsEl, data.repos); });
    }

    new Setting(containerEl)
      .setName('Refresh repo list')
      .setDesc('Fetch accessible repos from the backend and update mappings')
      .addButton(btn =>
        btn.setButtonText('Refresh').onClick(async () => {
          try {
            await this.plugin.refreshRepoList();
            this.display();
          } catch (e: unknown) {
            new Notice('Failed: ' + (e instanceof Error ? e.message : String(e)));
          }
        })
      );
  }

  // Null when offline or signed out: the rows still work, without the
  // server-dependent buttons.
  private async fetchServer(): Promise<{ me: Me | null; repos: RepoInfo[] } | null> {
    if (!this.plugin.settings.accessToken) return null;
    try {
      const [me, repos] = await Promise.all([
        this.plugin.client.getMe().catch(() => null),
        this.plugin.client.listRepos(),
      ]);
      return { me, repos };
    } catch {
      return null;
    }
  }

  private confirmUnlink(repoId: string): void {
    new ConfirmModal(
      this.app,
      'Disconnect this folder? Your notes and the project on the server stay as they are.',
      'Unlink',
      async () => {
        try {
          await this.plugin.folderGuard.release(repoId);
          // Nothing is left to keep for a project this account cannot see.
          if (this.plugin.settings.repoMappings[repoId]?.unavailable) {
            delete this.plugin.settings.repoMappings[repoId];
            await this.plugin.saveSettings();
          }
        } catch (e: unknown) {
          new Notice('Failed: ' + (e instanceof Error ? e.message : String(e)), 8000);
        }
        this.display();
      },
    ).open();
  }

  private confirmSwitch(problems: string[]): Promise<boolean> {
    return new Promise(resolve => {
      new ConfirmModal(
        this.app,
        `Not everything was synced:\n${problems.join('\n')}\nThe files stay in the vault. Switch anyway?`,
        'Switch anyway',
        () => resolve(true),
        () => resolve(false),
      ).open();
    });
  }

  private async renderConflicts(el: HTMLElement): Promise<void> {
    el.empty();
    let conflicts: Record<string, string[]>;
    try {
      conflicts = await this.plugin.folderGuard.conflicts();
    } catch {
      return;
    }
    for (const [repoId, paths] of Object.entries(conflicts)) {
      const name = this.plugin.settings.repoMappings[repoId]?.repoName ?? repoId;
      el.createEl('p', {
        text: `"${name}": the same Pentaflake marker exists in several folders: ${paths.join(', ')}. Sync is paused until you pick one.`,
        cls: 'mod-warning',
      });
      for (const path of paths) {
        new Setting(el).setName(path).addButton(btn =>
          btn.setButtonText('Use this folder').onClick(() => {
            new ConfirmModal(
              this.app,
              'Remove the Pentaflake marker from the other folder(s)? Notes are not touched.',
              'Remove marker',
              async () => {
                try {
                  await this.plugin.folderGuard.resolveDuplicate(repoId, path);
                } catch (e: unknown) {
                  new Notice('Failed: ' + (e instanceof Error ? e.message : String(e)), 8000);
                }
                this.display();
              },
            ).open();
          }),
        );
      }
    }
  }

  // Render one credential entry per git provider (host), covering every
  // mapped repo on that host.
  private renderGitCredentials(el: HTMLElement, repos: RepoInfo[]): void {
    el.empty();
    const mappings = this.plugin.settings.repoMappings;
    const mappedIds = Object.keys(mappings);
    if (mappedIds.length === 0) return;

    const mapped = new Set(mappedIds);
    const byHost = new Map<string, { repoId: string; repoName: string }[]>();
    for (const r of repos) {
      if (!mapped.has(r.id)) continue;
      // Native repos have no git remote or credential; a host whose mapped
      // repos are all native gets no credential section at all.
      if (!showsGitCredentialUI(r.content_backend)) continue;
      const host = hostOf(r.remote_url);
      const list = byHost.get(host) ?? [];
      list.push({ repoId: r.id, repoName: mappings[r.id].repoName });
      byHost.set(host, list);
    }
    if (byHost.size === 0) return;

    el.createEl('h3', { text: 'Git credentials' });
    el.createEl('p', {
      text: 'One credential per git provider — it applies to every mapped repo on that host.',
      cls: 'setting-item-description',
    });
    for (const [host, entries] of byHost) {
      this.renderHostCredential(el, host, entries);
    }
  }

  private renderHostCredential(
    el: HTMLElement, host: string, entries: { repoId: string; repoName: string }[],
  ): void {
    let username = '';
    let token = '';
    const repoList = entries.map(e => e.repoName).join(', ');

    el.createEl('h4', { text: `Git credential — ${host}` });
    const statusEl = el.createEl('p', { text: 'Checking…', cls: 'setting-item-description' });

    const renderStatus = (statuses: { configured: boolean; verify_status: string }[]) => {
      const configured = statuses.filter(s => s.configured).length;
      const verified = statuses.filter(s => s.verify_status === 'verified').length;
      if (configured === 0) {
        statusEl.setText(`Not set · applies to: ${repoList}`);
      } else {
        statusEl.setText(
          `Credential set for ${configured}/${entries.length} repo(s) · ` +
          `write-verified ${verified}/${entries.length} · applies to: ${repoList}`,
        );
      }
    };
    void Promise.all(
      entries.map(e =>
        this.plugin.client
          .getGitCredentialStatus(e.repoId)
          .catch(() => ({ configured: false, verify_status: '' })),
      ),
    ).then(renderStatus);

    new Setting(el)
      .setName('Username')
      .addText(text =>
        text.setPlaceholder('Git username').onChange(v => { username = v.trim(); }),
      );

    new Setting(el)
      .setName('Token')
      .addText(text => {
        text.setPlaceholder('Personal access token').onChange(v => { token = v.trim(); });
        text.inputEl.type = 'password';
      });

    new Setting(el)
      .setDesc('Stored securely on the backend and never saved in Obsidian settings.')
      .addButton(btn =>
        btn
          .setButtonText('Save & verify')
          .setCta()
          .onClick(async () => {
            if (!username || !token) {
              new Notice('Enter a username and token first');
              return;
            }
            try {
              let verified = 0;
              const failed: string[] = [];
              for (const e of entries) {
                await this.plugin.client.setGitCredential(e.repoId, { username, token });
                const result = await this.plugin.client.verifyGitCredential(e.repoId);
                if (result.status === 'verified') verified++;
                else failed.push(e.repoName);
              }
              if (failed.length === 0) {
                new Notice(`Credential saved — write access verified for all ${entries.length} repo(s) on ${host}`);
              } else {
                new Notice(`Credential saved — write access failed for: ${failed.join(', ')}`);
              }
              renderStatus(
                entries.map((_, i) => ({
                  configured: true,
                  verify_status: i < verified ? 'verified' : 'auth_failed',
                })),
              );
            } catch (e: unknown) {
              new Notice('Failed: ' + (e instanceof Error ? e.message : String(e)));
            }
          }),
      )
      .addButton(btn =>
        btn
          .setButtonText('Remove')
          .setWarning()
          .onClick(async () => {
            try {
              for (const e of entries) {
                await this.plugin.client.deleteGitCredential(e.repoId);
              }
              new Notice(`Credential removed for ${host}`);
              renderStatus(entries.map(() => ({ configured: false, verify_status: '' })));
            } catch (e: unknown) {
              new Notice('Failed: ' + (e instanceof Error ? e.message : String(e)));
            }
          }),
      );
  }
}

// hostOf extracts the provider host from a git remote URL. Handles both
// https (`https://host/path`) and scp-style ssh (`git@host:path`) remotes,
// falling back to the raw URL if it can't be parsed so distinct remotes are
// never merged under one blank key.
function hostOf(remoteUrl: string): string {
  try {
    return new URL(remoteUrl).host;
  } catch {
    const m = remoteUrl.match(/@([^:/]+)[:/]/);
    return m ? m[1] : remoteUrl;
  }
}
