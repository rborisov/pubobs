jest.mock('obsidian', () => ({
  setIcon: (el: any, icon: string) => { el.icon = icon; },
  TFile: class {},
}));

import { FolderSigns } from '../src/foldersign';
import { fnv1a, gitBlobSha } from '../src/versioning';

class El {
  children: El[] = [];
  parent: El | null = null;
  style: any = {};
  attrs: Record<string, string> = {};
  icon = '';
  onclick?: (e: any) => void;
  createSpan(): El { const e = new El(); e.parent = this; this.children.push(e); return e; }
  setAttribute(k: string, v: string) { this.attrs[k] = v; }
  remove() { if (this.parent) this.parent.children = this.parent.children.filter(c => c !== this); this.parent = null; }
}

async function world() {
  const disk: Record<string, { text: string; mtime: number }> = { 'P/a.md': { text: 'a', mtime: 1 } };
  const folder = new El();
  const app: any = {
    vault: {
      getFiles: () => Object.entries(disk).map(([path, f]) => ({
        path, extension: path.split('.').pop(), stat: { mtime: f.mtime, size: f.text.length },
      })),
      cachedRead: jest.fn(async (f: any) => disk[f.path].text),
    },
    workspace: { getLeavesOfType: () => [{ view: { fileItems: { P: { selfEl: folder } } } }] },
  };
  const server = { head: 1 as number | null, role: 'editor', files: [{ path: 'a.md', sha: await gitBlobSha('a') }] };
  const client: any = {
    listRepos: jest.fn(async () => [{ id: 'r', role: server.role, head_seq: server.head }]),
    listFiles: jest.fn(async () => server.files),
    listDataFiles: jest.fn(async () => ({ files: [], skipped: [] })),
  };
  const settings: any = {
    accessToken: 't',
    repoMappings: { r: { repoName: 'P', vaultFolder: 'P', subfolder: '', contentBackend: 'native' } },
    syncHashes: { r: { 'a.md': fnv1a('a') } },
    pullSHAs: { r: { 'a.md': await gitBlobSha('a') } },
    dataFileExtensions: 'csv',
    dataFileMaxMB: 5,
  };
  const sync = jest.fn();
  const signs = new FolderSigns({ app, client, settings, sync });
  const badge = () => folder.children[0];
  const edit = (path: string, text: string) => { disk[path] = { text, mtime: (disk[path]?.mtime ?? 0) + 1 }; };
  const serverEdit = async (path: string, text: string) => {
    server.head = (server.head ?? 0) + 1;
    server.files = [...server.files.filter(f => f.path !== path), { path, sha: await gitBlobSha(text) }];
  };
  return { app, client, server, settings, sync, signs, folder, badge, disk, edit, serverEdit };
}

describe('the folder sign', () => {
  it('shows one up-to-date mark with the permission', async () => {
    const w = await world();
    await w.signs.check();
    await w.signs.check();
    expect(w.folder.children).toHaveLength(1);
    expect(w.badge().icon).toBe('check');
    expect(w.badge().style.color).toBe('var(--color-green)');
    expect(w.badge().attrs['aria-label']).toContain('you can edit');
  });

  it('is a small mark right after the folder name', async () => {
    const w = await world();
    await w.signs.check();
    expect(w.badge().style.marginLeft).toBe('6px');
    expect(w.badge().style.width).toBe('14px');
    expect(w.badge().style.height).toBe('14px');
  });

  it('notices your edits, new files and deletions without asking the server', async () => {
    const w = await world();
    await w.signs.check();
    w.edit('P/a.md', 'changed');
    await w.signs.refresh();
    expect(w.badge().icon).toBe('arrow-up');
    w.edit('P/a.md', 'a');
    await w.signs.refresh();
    expect(w.badge().icon).toBe('check');
    w.edit('P/new.md', 'n');
    await w.signs.refresh();
    expect(w.badge().icon).toBe('arrow-up');
    delete w.disk['P/new.md'];
    delete w.disk['P/a.md'];
    await w.signs.refresh();
    expect(w.badge().icon).toBe('arrow-up');
    expect(w.client.listRepos).toHaveBeenCalledTimes(1);
  });

  it('shows a newer server version, and downloads the list only when it changes', async () => {
    const w = await world();
    await w.signs.check();
    await w.signs.check();
    expect(w.client.listFiles).toHaveBeenCalledTimes(1);
    await w.serverEdit('a.md', 'from someone else');
    await w.signs.check();
    expect(w.badge().icon).toBe('arrow-down');
    w.edit('P/a.md', 'mine');
    await w.signs.refresh();
    expect(w.badge().icon).toBe('arrow-up-down');
  });

  it('is up to date again after a sync, and sees a server deletion', async () => {
    const w = await world();
    await w.signs.check();
    w.edit('P/a.md', 'mine');
    await w.serverEdit('a.md', 'mine');
    w.settings.syncHashes.r['a.md'] = fnv1a('mine');
    w.settings.pullSHAs.r['a.md'] = await gitBlobSha('mine');
    await w.signs.check();
    expect(w.badge().icon).toBe('check');
    w.server.head = 9;
    w.server.files = [];
    await w.signs.check();
    expect(w.badge().icon).toBe('arrow-down');
  });

  it('asks the server about a folder linked since the last check', async () => {
    const w = await world();
    w.settings.repoMappings.r.vaultFolder = '';
    await w.signs.check();
    w.settings.repoMappings.r.vaultFolder = 'P';
    await w.signs.update();
    expect(w.badge().icon).toBe('check');
    await w.signs.update();
    expect(w.client.listRepos).toHaveBeenCalledTimes(1);
  });

  it('marks admin and read-only access by the ring', async () => {
    const w = await world();
    w.server.role = 'admin';
    await w.signs.check();
    expect(w.badge().style.border).toContain('solid');
    w.server.role = 'reader';
    await w.signs.check();
    expect(w.badge().style.border).toContain('dashed');
    expect(w.badge().attrs['aria-label']).toContain('read only');
  });

  it('says when the server cannot be checked', async () => {
    const w = await world();
    w.client.listRepos.mockRejectedValue(new Error('offline'));
    await w.signs.check();
    expect(w.badge().icon).toBe('help-circle');
    w.edit('P/a.md', 'mine');
    await w.signs.refresh();
    expect(w.badge().icon).toBe('arrow-up');
    expect(w.badge().attrs['aria-label']).toContain('not checked');
  });

  it('on an older server shows your changes only, and says so', async () => {
    const w = await world();
    w.server.head = undefined as any;
    await w.signs.check();
    expect(w.badge().icon).toBe('check');
    expect(w.badge().attrs['aria-label']).toContain('cannot be checked');
    expect(w.client.listFiles).not.toHaveBeenCalled();
  });

  it('syncs the project when clicked, without toggling the folder', async () => {
    const w = await world();
    await w.signs.check();
    const event = { stopPropagation: jest.fn(), preventDefault: jest.fn() };
    w.badge().onclick!(event);
    expect(w.sync).toHaveBeenCalledWith('r');
    expect(event.stopPropagation).toHaveBeenCalled();
  });

  it('goes away when the folder is unlinked, and on unload', async () => {
    const w = await world();
    await w.signs.check();
    w.settings.repoMappings.r.vaultFolder = '';
    await w.signs.refresh();
    expect(w.folder.children).toHaveLength(0);
    w.settings.repoMappings.r.vaultFolder = 'P';
    await w.signs.refresh();
    w.signs.destroy();
    expect(w.folder.children).toHaveLength(0);
  });
});
