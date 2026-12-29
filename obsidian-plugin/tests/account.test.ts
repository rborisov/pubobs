jest.mock('../src/renderer', () => ({
  renderNoteToHTML: jest.fn().mockResolvedValue({ html: '<p/>', assets: new Map() }),
  extractStyles: jest.fn().mockReturnValue(''),
}));
jest.mock('obsidian', () => {
  const notices: string[] = [];
  class TFile {}
  class Base {}
  const opened: unknown[] = [];
  class Modal {
    contentEl = { empty() {} };
    onClose() {}
    open() { opened.push(this); }
    close() { this.onClose(); }
  }
  return {
    __opened: opened,
    TFile, TFolder: class {}, App: Base, Plugin: Base, Modal, PluginSettingTab: Base, Setting: Base,
    AbstractInputSuggest: Base, ItemView: Base, FuzzySuggestModal: Base, MarkdownRenderer: {},
    __notices: notices, requestUrl: jest.fn(),
    Notice: class { constructor(m?: string) { notices.push(m ?? ''); } setMessage() {} hide() {} },
    parseYaml: (s: string) => { try { return JSON.parse(s); } catch { return {}; } }, stringifyYaml: () => '', setIcon: () => {}, normalizePath: (p: string) => p,
  };
});

import PubObsPlugin from '../src/main';
import { SyncManager } from '../src/sync';
import { FolderGuard } from '../src/folderguard';
import { fileMenu } from '../src/filemenu';
import { resolveHistoryTarget } from '../src/history';
import { switchAccount, type SwitchDeps } from '../src/account';
import { gitBlobSha } from '../src/versioning';

const { TFile, __notices, __opened } = jest.requireMock('obsidian');

// A vault with one folder F, and a server project "r" that only user A sees.
function world() {
  const files: Record<string, string> = { 'F/edit.md': 'v1', 'F/gone.md': 'g1' };
  const fs = {
    async list(d: string) {
      if (d === '') return { files: [], folders: ['F'] };
      return { files: Object.keys(files).filter(f => f.startsWith(d + '/')), folders: [] };
    },
    async exists(p: string) { return p in files || p === 'F'; },
    async read(p: string) { return files[p]; },
    async write(p: string, s: string) { files[p] = s; },
    async remove(p: string) { delete files[p]; },
  };
  const tf = (p: string) => Object.assign(new TFile(), { path: p, extension: p.split('.').pop(), basename: p, name: p });
  const vault = {
    getFiles: () => Object.keys(files).filter(p => !p.endsWith('.pubobs')).map(tf),
    getAbstractFileByPath: (p: string) => (p in files ? tf(p) : p === 'F' ? {} : null),
    read: async (f: { path: string }) => files[f.path],
    modify: async (f: { path: string }, s: string) => { files[f.path] = s; },
    create: async (p: string, s: string) => { files[p] = s; },
    createFolder: async () => {},
  };
  const app = { vault, metadataCache: { getFileCache: () => ({}) }, plugins: {} };
  const server: Record<string, string> = { 'edit.md': 'v1', 'gone.md': 'g1' };
  const settings: any = { repoMappings: {}, syncHashes: {}, pullSHAs: {}, noteKeys: {}, dataFileExtensions: '', backendUrl: 'x' };
  const state = { user: 'A', offline: false, refused: false };
  const sent: any[] = [];
  const client: any = {
    listRepos: async () => (state.user === 'A' ? [{ id: 'r', name: 'R', content_backend: 'native' }] : []),
    listFiles: async () => {
      if (state.offline) throw new Error('offline');
      return Promise.all(Object.entries(server).map(async ([path, content]) => ({ path, content, sha: await gitBlobSha(content) })));
    },
    getNoteKey: async () => 'A'.repeat(43),
    sync: async (_id: string, p: any) => {
      if (state.refused) throw new Error('editor role required');
      sent.push(p);
      for (const f of p.files) server[f.path] = f.md_content;
      for (const d of p.deleted_paths) delete server[d.path ?? d];
      return { commit_sha: '2', seq: 2 };
    },
    upsertFolderMapping: async () => {},
  };
  const guard = new FolderGuard(fs as any, settings, async () => {}, async () => {}, () => {});
  const sync = new SyncManager(app as any, client, settings, async () => {}, guard);
  const modal = async () => {
    for (let i = 0; i < 100 && __opened.length === 0; i++) await new Promise(r => setTimeout(r, 1));
    return __opened.pop();
  };
  const plugin: any = Object.assign(Object.create((PubObsPlugin as any).prototype), {
    settings, client, folderGuard: guard, saveSettings: async () => {},
  });
  const link = async () => {
    await plugin.refreshRepoList();
    await guard.claim('r', 'F');
    await sync.syncRepo('r');
    sent.length = 0;
    __notices.length = 0;
  };
  const as = async (user: string) => { state.user = user; await plugin.refreshRepoList(); };
  return { files, server, settings, state, sent, sync, guard, link, as, client, vault, modal };
}

describe('switching to an account that cannot see a project', () => {
  it('keeps the folder, its marker and its sync record', async () => {
    const w = world();
    await w.link();
    const hashes = { ...w.settings.syncHashes.r };
    await w.as('B');
    expect(w.settings.repoMappings.r).toMatchObject({ vaultFolder: 'F', unavailable: true });
    expect(w.settings.syncHashes.r).toEqual(hashes);
    expect(w.files['F/.pubobs']).toBeDefined();
  });

  it('is not synced', async () => {
    const w = world();
    await w.link();
    await w.as('B');
    w.files['F/edit.md'] = 'v2';
    await w.sync.syncRepo('r');
    expect(w.sent).toEqual([]);
    expect(__notices.join()).toContain('not available to this account');
  });

  it('has no file menu and no history', async () => {
    const w = world();
    await w.link();
    await w.as('B');
    expect(fileMenu({ path: 'F/edit.md', extension: 'md' }, w.settings)).toBeNull();
    expect(resolveHistoryTarget('F/edit.md', w.settings)).toEqual({ reason: 'This project is not available to this account.' });
  });

  it('carries on where it left off after switching back', async () => {
    const w = world();
    await w.link();
    delete w.files['F/gone.md'];
    await w.as('B');
    w.server['edit.md'] = 'v3 from a colleague';
    await w.as('A');
    await w.sync.syncRepo('r');
    expect(w.files['F/edit.md']).toBe('v3 from a colleague');
    expect(w.server['gone.md']).toBeUndefined();
    expect(Object.keys(w.files).some(p => p.includes('conflict'))).toBe(false);
  });

  it('syncs again when access is back but the list was not refreshed', async () => {
    const w = world();
    await w.link();
    await w.as('B');
    w.state.user = 'A';
    w.files['F/edit.md'] = 'v2';
    await w.sync.syncRepo('r');
    expect(w.server['edit.md']).toBe('v2');
    expect(w.settings.repoMappings.r.unavailable).toBeUndefined();
  });

  it('still drops a project that had no folder', async () => {
    const w = world();
    await w.as('A');
    await w.as('B');
    expect(w.settings.repoMappings).toEqual({});
  });
});

describe('what a sync could not do', () => {
  it('reports nothing after a clean sync', async () => {
    const w = world();
    await w.link();
    w.files['F/edit.md'] = 'v2';
    expect(await w.sync.syncAndReport('r')).toEqual([]);
  });

  it('lists changes and deletions the server refused', async () => {
    const w = world();
    await w.link();
    w.files['F/edit.md'] = 'v2';
    delete w.files['F/gone.md'];
    w.state.refused = true;
    expect(await w.sync.syncAndReport('r')).toEqual(['2 change(s) not sent: edit.md, gone.md']);
  });

  it('says when the latest could not be received', async () => {
    const w = world();
    await w.link();
    w.state.offline = true;
    expect(await w.sync.syncAndReport('r')).toEqual(['could not get the latest from the server']);
  });

  it('lists a file that could not be written here', async () => {
    const w = world();
    await w.link();
    w.server['new.md'] = 'n';
    w.vault.create = async () => { throw new Error('invalid file name'); };
    expect(await w.sync.syncAndReport('r')).toEqual(['could not receive: new.md']);
  });

  it('lists data files that could not be fetched or were skipped', async () => {
    const w = world();
    await w.link();
    w.settings.dataFileExtensions = 'csv';
    w.client.listDataFiles = async () => { throw Object.assign(new Error('boom'), { status: 500 }); };
    expect(await w.sync.syncAndReport('r')).toEqual(['could not get the data files']);
    w.client.listDataFiles = async () => ({ files: [], skipped: [{ path: 'big.csv', reason: 'too_large' }] });
    expect(await w.sync.syncAndReport('r')).toEqual(['could not receive: big.csv']);
    w.client.listDataFiles = async () => { throw Object.assign(new Error('old server'), { status: 404 }); };
    expect(await w.sync.syncAndReport('r')).toEqual([]);
  });

  const needsPlugin = '---\n{"pubobs-plugins":[{"id":"dataview","version":"1.0.0"}]}\n---\nq';

  it('does not hang when the plugin dialog is dismissed, and lists the note', async () => {
    const w = world();
    await w.link();
    w.server['q.md'] = needsPlugin;
    const report = w.sync.syncAndReport('r');
    (await w.modal()).close(); // Escape
    expect(await report).toEqual(['could not receive: q.md']);
    expect(w.sync.busy()).toBe(false);
  });

  it('does not hang when making local copies fails', async () => {
    const w = world();
    await w.link();
    w.server['q.md'] = needsPlugin;
    w.vault.create = async () => { throw new Error('disk full'); };
    const report = w.sync.syncAndReport('r');
    const dialog = await w.modal();
    dialog.chose = true;
    dialog.close();
    void dialog.onCreateCopies(dialog.notes);
    expect(await report).toEqual(['could not receive: q.md']);
  });

  it('is busy while syncing, and idle() waits for it', async () => {
    const w = world();
    await w.link();
    w.files['F/edit.md'] = 'v2';
    const run = w.sync.syncRepo('r');
    expect(w.sync.busy()).toBe(true);
    await w.sync.idle();
    expect(w.sync.busy()).toBe(false);
    expect(w.server['edit.md']).toBe('v2');
    await run;
  });
});

describe('switchAccount', () => {
  function deps(over: Partial<SwitchDeps> = {}) {
    const log: string[] = [];
    const d: SwitchDeps = {
      busy: () => false,
      projects: () => [{ id: 'a', name: 'A' }, { id: 'b', name: 'B' }],
      sync: async id => { log.push(`sync ${id}`); return []; },
      confirm: async lines => { log.push(`confirm ${lines.join(' | ')}`); return false; },
      signIn: async () => { log.push('sign in'); },
      notify: m => { log.push(m); },
      ...over,
    };
    return { d, log };
  }

  it('syncs every project, then signs in', async () => {
    const { d, log } = deps();
    await switchAccount(d);
    expect(log).toEqual(['sync a', 'sync b', 'sign in']);
  });

  const failingB = async (id: string) => (id === 'b' ? ['1 change(s) not sent: x.md'] : []);

  it('asks before leaving something behind, and can be cancelled', async () => {
    const { d, log } = deps({ sync: failingB });
    await switchAccount(d);
    expect(log).toEqual(['confirm B: 1 change(s) not sent: x.md']);
  });

  it('signs in when the user goes on anyway', async () => {
    const { d, log } = deps({ sync: failingB, confirm: async () => true });
    await switchAccount(d);
    expect(log).toEqual(['sign in']);
  });

  it('reports a sync that threw', async () => {
    const { d, log } = deps({ sync: async () => { throw new Error('Token refresh failed'); } });
    await switchAccount(d);
    expect(log[0]).toBe('confirm A: Token refresh failed | B: Token refresh failed');
  });

  it('does nothing while a sync is running', async () => {
    const { d, log } = deps({ busy: () => true });
    await switchAccount(d);
    expect(log).toEqual(['A sync is running. Switch when it finishes.']);
  });
});
