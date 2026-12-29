import { FolderGuard } from '../src/folderguard';
import { MarkerFS, parseMarker, serializeMarker, Marker } from '../src/folders';
import type { PubObsSettings, RepoMapping } from '../src/types';

// In-memory vault: `files` holds every path; `dirs` holds explicit empty folders.
function vault(initial: Record<string, string>, emptyDirs: string[] = []) {
  const files: Record<string, string> = { ...initial };
  const dirs = new Set<string>(emptyDirs);
  const parent = (p: string) => (p.includes('/') ? p.slice(0, p.lastIndexOf('/')) : '');
  const allDirs = () => {
    const s = new Set<string>(['']);
    for (const p of [...Object.keys(files), ...dirs]) {
      const parts = p.split('/');
      for (let i = 1; i <= parts.length; i++) s.add(parts.slice(0, i).join('/'));
    }
    for (const f of Object.keys(files)) s.delete(f);
    return s;
  };
  let lists = 0;
  const fs: MarkerFS = {
    async list(dir) {
      lists++;
      return {
        files: Object.keys(files).filter(f => parent(f) === dir),
        folders: [...allDirs()].filter(d => d !== '' && parent(d) === dir),
      };
    },
    async exists(p) { return p in files || allDirs().has(p); },
    async read(p) { return files[p]; },
    async write(p, d) { files[p] = d; },
    async remove(p) { delete files[p]; },
  };
  const rename = (from: string, to: string) => {
    for (const k of Object.keys(files)) {
      if (k.startsWith(from + '/')) { files[to + k.slice(from.length)] = files[k]; delete files[k]; }
    }
  };
  return { fs, files, rename, lists: () => lists };
}

const mk = (repo_id: string, folder_id: string, repo_name = repo_id): Marker => ({ v: 1, repo_id, folder_id, repo_name });
const mkText = (m: Marker) => serializeMarker(m);
const note = { 'x.md': '# n' };

function setup(
  files: Record<string, string>,
  mappings: Record<string, RepoMapping>,
  emptyDirs: string[] = [],
) {
  const v = vault(files, emptyDirs);
  const settings = { repoMappings: mappings, syncHashes: {}, pullSHAs: {}, noteKeys: {} } as unknown as PubObsSettings;
  const save = jest.fn(async () => {});
  const upsert = jest.fn(async (_r: string, _f: string, _s: string) => {});
  const notify = jest.fn();
  let t = 1000;
  const clock = { now: () => t, advance: (ms: number) => { t += ms; } };
  const guard = new FolderGuard(v.fs, settings, save, upsert, notify, clock.now);
  return { v, settings, save, upsert, notify, guard, clock };
}
const rm = (name: string, vaultFolder: string, folderId?: string): RepoMapping =>
  ({ repoName: name, vaultFolder, subfolder: '', ...(folderId ? { folderId } : {}) });

describe('claim', () => {
  it('writes marker and mapping', async () => {
    const s = setup({ 'Notes/Wiki/a.md': 'x' }, { r1: rm('Wiki', '') });
    expect(await s.guard.claim('r1', 'Notes/Wiki/')).toEqual({ ok: true });
    const id = s.settings.repoMappings.r1.folderId!;
    expect(id).toBeTruthy();
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('Notes/Wiki');
    expect(parseMarker(await s.v.fs.read('Notes/Wiki/.pubobs'))).toEqual(mk('r1', id, 'Wiki'));
    expect(s.upsert).toHaveBeenCalledTimes(1);
    expect(s.upsert).toHaveBeenCalledWith('r1', 'Notes/Wiki', '');
    expect(s.save).toHaveBeenCalled();
  });

  it('refuses nested folder and changes nothing', async () => {
    const s = setup(
      { 'Notes/Wiki/.pubobs': mkText(mk('r1', 'F1', 'Wiki')), 'Notes/Wiki/sub/a.md': 'x' },
      { r1: rm('Wiki', 'Notes/Wiki', 'F1'), r2: rm('Other', '') },
    );
    const before = JSON.stringify(s.settings);
    const filesBefore = { ...s.v.files };
    const r = await s.guard.claim('r2', 'Notes/Wiki/sub');
    expect(r.ok).toBe(false);
    expect(s.v.files).toEqual(filesBefore);
    expect(JSON.stringify(s.settings)).toBe(before);
    expect(s.upsert).not.toHaveBeenCalled();
  });

  it('adopts an existing marker of the same repo', async () => {
    const s = setup({ 'A/.pubobs': mkText(mk('r1', 'F9', 'Old')) }, { r1: rm('Wiki', '') });
    expect(await s.guard.claim('r1', 'A')).toEqual({ ok: true });
    expect(s.settings.repoMappings.r1.folderId).toBe('F9');
    expect(parseMarker(s.v.files['A/.pubobs'])!.repo_name).toBe('Wiki');
  });

  it('removes the old marker when switching folders', async () => {
    const s = setup(
      { 'Old/.pubobs': mkText(mk('r1', 'F1', 'Wiki')), 'Old/a.md': 'x', 'New/b.md': 'y' },
      { r1: rm('Wiki', 'Old', 'F1') },
    );
    expect(await s.guard.claim('r1', 'New')).toEqual({ ok: true });
    expect('Old/.pubobs' in s.v.files).toBe(false);
    expect(s.v.files['Old/a.md']).toBe('x');
    expect(s.settings.repoMappings.r1.folderId).not.toBe('F1');
    expect(parseMarker(s.v.files['New/.pubobs'])!.folder_id).toBe(s.settings.repoMappings.r1.folderId);
  });

  it('keeps the old marker if its folder_id does not match', async () => {
    const s = setup(
      { 'Old/.pubobs': mkText(mk('zz', 'OTHER', 'Z')), 'New/b.md': 'y' },
      { r1: rm('Wiki', 'Old', 'F1') },
    );
    expect(await s.guard.claim('r1', 'New')).toEqual({ ok: true });
    expect('Old/.pubobs' in s.v.files).toBe(true);
  });

  it('rolls back when saveSettings rejects', async () => {
    const s = setup(
      { 'Old/.pubobs': mkText(mk('r1', 'F1', 'Wiki')), 'Old/a.md': 'x', 'New/b.md': 'y' },
      { r1: rm('Wiki', 'Old', 'F1') },
    );
    s.save.mockRejectedValue(new Error('disk full'));
    const r = await s.guard.claim('r1', 'New');
    expect(r.ok).toBe(false);
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('Old');
    expect(s.settings.repoMappings.r1.folderId).toBe('F1');
    expect('New/.pubobs' in s.v.files).toBe(false);
    expect('Old/.pubobs' in s.v.files).toBe(true);
    expect(s.upsert).not.toHaveBeenCalled();
  });

  it('rollback keeps an adopted pre-existing marker', async () => {
    const s = setup({ 'A/.pubobs': mkText(mk('r1', 'F9', 'Wiki')) }, { r1: rm('Wiki', '') });
    s.save.mockRejectedValue(new Error('x'));
    expect((await s.guard.claim('r1', 'A')).ok).toBe(false);
    expect('A/.pubobs' in s.v.files).toBe(true);
    expect(s.settings.repoMappings.r1.folderId).toBeUndefined();
  });

  it('same-path re-claim keeps the live marker when save rejects', async () => {
    const text = mkText(mk('r1', 'F1', 'Wiki'));
    const s = setup({ 'W/.pubobs': text, 'W/a.md': 'x' }, { r1: rm('Wiki', 'W', 'F1') });
    s.save.mockRejectedValue(new Error('x'));
    expect((await s.guard.claim('r1', 'W')).ok).toBe(false);
    expect(s.v.files['W/.pubobs']).toBe(text);
    expect(s.settings.repoMappings.r1).toEqual(rm('Wiki', 'W', 'F1'));
  });

  it('same-path re-claim removes the marker it created when save rejects', async () => {
    const s = setup({ 'W/a.md': 'x' }, { r1: rm('Wiki', 'W', 'F1') });
    s.save.mockRejectedValue(new Error('x'));
    expect((await s.guard.claim('r1', 'W')).ok).toBe(false);
    expect('W/.pubobs' in s.v.files).toBe(false);
    expect(s.settings.repoMappings.r1).toEqual(rm('Wiki', 'W', 'F1'));
  });

  it('removes the old marker only after settings are saved', async () => {
    const s = setup(
      { 'Old/.pubobs': mkText(mk('r1', 'F1', 'Wiki')), 'New/b.md': 'y' },
      { r1: rm('Wiki', 'Old', 'F1') },
    );
    let oldPresentAtSave: boolean | null = null;
    s.save.mockImplementation(async () => { oldPresentAtSave = 'Old/.pubobs' in s.v.files; });
    expect(await s.guard.claim('r1', 'New')).toEqual({ ok: true });
    expect(oldPresentAtSave).toBe(true);
    expect('Old/.pubobs' in s.v.files).toBe(false);
  });

  it('swallows upsertMapping errors', async () => {
    const s = setup({ 'A/a.md': 'x' }, { r1: rm('Wiki', '') });
    s.upsert.mockRejectedValue(new Error('offline'));
    expect(await s.guard.claim('r1', 'A')).toEqual({ ok: true });
  });
});

describe('verify', () => {
  const P = 'Notes/P';
  const base = () => ({ [`${P}/.pubobs`]: mkText(mk('r1', 'F1', 'Wiki')), [`${P}/a.md`]: 'x' });

  it('ok on a healthy marker without writing', async () => {
    const s = setup(base(), { r1: rm('Wiki', P, 'F1') });
    const before = s.v.files[`${P}/.pubobs`];
    expect(await s.guard.verify('r1')).toEqual({ ok: true });
    expect(s.v.files[`${P}/.pubobs`]).toBe(before);
  });

  it('restores a deleted marker', async () => {
    const f = base(); delete f[`${P}/.pubobs`];
    const s = setup(f, { r1: rm('Wiki', P, 'F1') });
    expect(await s.guard.verify('r1')).toEqual({ ok: true });
    expect(parseMarker(s.v.files[`${P}/.pubobs`])).toEqual(mk('r1', 'F1', 'Wiki'));
  });

  it('rewrites a marker with the wrong repo_id', async () => {
    const s = setup({ ...base(), [`${P}/.pubobs`]: mkText(mk('bad', 'F1', 'Wiki')) }, { r1: rm('Wiki', P, 'F1') });
    expect(await s.guard.verify('r1')).toEqual({ ok: true });
    expect(parseMarker(s.v.files[`${P}/.pubobs`])).toEqual(mk('r1', 'F1', 'Wiki'));
  });

  it('survives invalid JSON', async () => {
    const s = setup({ ...base(), [`${P}/.pubobs`]: '{not json' }, { r1: rm('Wiki', P, 'F1') });
    expect(await s.guard.verify('r1')).toEqual({ ok: true });
    expect(parseMarker(s.v.files[`${P}/.pubobs`])).toEqual(mk('r1', 'F1', 'Wiki'));
  });

  it('follows a renamed folder', async () => {
    const s = setup(base(), { r1: rm('Wiki', P, 'F1') });
    s.v.rename(P, 'Moved/Q');
    expect(await s.guard.verify('r1')).toEqual({ ok: true });
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('Moved/Q');
    expect(s.upsert).toHaveBeenCalledWith('r1', 'Moved/Q', '');
    expect(s.notify).toHaveBeenCalledTimes(1);
    expect(s.save).toHaveBeenCalled();
  });

  it('blocks a duplicated marker and modifies neither', async () => {
    const s = setup(
      { 'A/.pubobs': mkText(mk('r1', 'F1', 'Wiki')), 'B/.pubobs': mkText(mk('r1', 'F1', 'Wiki')), 'A/a.md': 'x' },
      { r1: rm('Wiki', 'Gone', 'F1') },
    );
    const before = { ...s.v.files };
    const r = await s.guard.verify('r1');
    expect(r.ok).toBe(false);
    expect(s.v.files).toEqual(before);
    expect(await s.guard.conflicts()).toEqual({ r1: ['A', 'B'] });
  });

  it('upgrades a legacy mapping', async () => {
    const s = setup({ 'L/a.md': 'x' }, { r1: rm('Wiki', 'L') });
    expect(await s.guard.verify('r1')).toEqual({ ok: true });
    const id = s.settings.repoMappings.r1.folderId!;
    expect(parseMarker(s.v.files['L/.pubobs'])).toEqual(mk('r1', id, 'Wiki'));
  });

  it('blocks a legacy mapping nested in another mapped folder', async () => {
    const s = setup(
      { 'Notes/.pubobs': mkText(mk('r2', 'F2', 'Other')), 'Notes/sub/a.md': 'x' },
      { r1: rm('Wiki', 'Notes/sub'), r2: rm('Other', 'Notes', 'F2') },
    );
    const r = await s.guard.verify('r1');
    expect(r.ok).toBe(false);
    expect('Notes/sub/.pubobs' in s.v.files).toBe(false);
    expect(s.settings.repoMappings.r1.folderId).toBeUndefined();
  });

  it('blocks when the folder is missing', async () => {
    const s = setup({}, { r1: rm('Wiki', 'Nowhere', 'F1') });
    expect((await s.guard.verify('r1')).ok).toBe(false);
  });
});

describe('scan cache', () => {
  it('caches within 5 s and re-scans after', async () => {
    const s = setup({ 'A/.pubobs': mkText(mk('r1', 'F1')) }, {});
    await s.guard.scan();
    const n = s.v.lists();
    s.clock.advance(4000);
    await s.guard.scan();
    expect(s.v.lists()).toBe(n);
    s.clock.advance(1500); // 5.5 s since the scan
    await s.guard.scan();
    expect(s.v.lists()).toBeGreaterThan(n);
  });

  it('verify does not trust a stale cache', async () => {
    const P = 'P';
    const s = setup({ [`${P}/.pubobs`]: mkText(mk('r1', 'F1', 'W')), [`${P}/a.md`]: 'x' }, { r1: rm('W', P, 'F1') });
    expect(await s.guard.verify('r1')).toEqual({ ok: true });
    s.v.rename(P, 'Q');
    s.clock.advance(6000);
    expect(await s.guard.verify('r1')).toEqual({ ok: true });
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('Q');
  });

  it('shares one walk across verifies within 5 s', async () => {
    const s = setup(
      { 'A/.pubobs': mkText(mk('r1', 'F1', 'W1')), 'B/.pubobs': mkText(mk('r2', 'F2', 'W2')) },
      { r1: rm('W1', 'A', 'F1'), r2: rm('W2', 'B', 'F2') },
    );
    await s.guard.verify('r1');
    const n = s.v.lists();
    await s.guard.verify('r2');
    expect(s.v.lists()).toBe(n);
  });

  it('invalidate() and writes force a re-scan', async () => {
    const s = setup({ 'A/a.md': 'x' }, { r1: rm('W', '') });
    await s.guard.scan();
    const n = s.v.lists();
    s.guard.invalidate();
    await s.guard.scan();
    expect(s.v.lists()).toBeGreaterThan(n);
    await s.guard.claim('r1', 'A');
    const found = await s.guard.scan();
    expect(found.map(f => f.path)).toEqual(['A']);
  });
});

describe('bootstrap', () => {
  it('adopts a single marker for an unmapped repo', async () => {
    const s = setup({ 'W/.pubobs': mkText(mk('r1', 'F1', 'Wiki')) }, { r1: rm('Wiki', '') });
    expect(await s.guard.bootstrap()).toEqual(['r1']);
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('W');
    expect(s.settings.repoMappings.r1.folderId).toBe('F1');
    expect(s.save).toHaveBeenCalled();
  });
  it('does not adopt when two markers exist', async () => {
    const s = setup(
      { 'W/.pubobs': mkText(mk('r1', 'F1')), 'V/.pubobs': mkText(mk('r1', 'F2')) },
      { r1: rm('Wiki', '') },
    );
    expect(await s.guard.bootstrap()).toEqual([]);
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('');
  });
  it('leaves already-mapped repos alone', async () => {
    const s = setup({ 'W/.pubobs': mkText(mk('r1', 'F1')) }, { r1: rm('Wiki', 'Else', 'F0') });
    expect(await s.guard.bootstrap()).toEqual([]);
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('Else');
  });
});

describe('release', () => {
  it('removes only a matching marker and keeps notes', async () => {
    const s = setup({ 'W/.pubobs': mkText(mk('r1', 'F1')), 'W/a.md': 'x' }, { r1: rm('Wiki', 'W', 'F1') });
    await s.guard.release('r1');
    expect('W/.pubobs' in s.v.files).toBe(false);
    expect(s.v.files['W/a.md']).toBe('x');
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('');
    expect(s.settings.repoMappings.r1.folderId).toBeUndefined();
  });
  it('leaves a marker with a different folder_id', async () => {
    const s = setup({ 'W/.pubobs': mkText(mk('r9', 'OTHER')), 'W/a.md': 'x' }, { r1: rm('Wiki', 'W', 'F1') });
    await s.guard.release('r1');
    expect('W/.pubobs' in s.v.files).toBe(true);
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('');
  });
});

describe('reconcileAll', () => {
  it('verifies every mapped repo and notifies on blocked', async () => {
    const s = setup(
      { 'A/.pubobs': mkText(mk('r1', 'F1', 'W1')) },
      { r1: rm('W1', 'A', 'F1'), r2: rm('W2', 'Gone', 'F2'), r3: rm('W3', '') },
    );
    await s.guard.reconcileAll();
    expect(s.notify).toHaveBeenCalledTimes(1);
    expect(s.notify.mock.calls[0][0]).toContain('W2');
  });
});

describe('reconcileAll resilience', () => {
  it('a throwing verify is reported and does not abort the remaining repos', async () => {
    const s = setup(
      { 'A/.pubobs': mkText(mk('r1', 'F1', 'W1')), 'B/.pubobs': mkText(mk('r2', 'F2', 'W2')) },
      { r1: rm('W1', 'A', 'F1'), r2: rm('W2', 'B', 'F2') },
    );
    const real = (s.guard as any).verifyUnlocked.bind(s.guard);
    const spy = jest.spyOn(s.guard as any, 'verifyUnlocked').mockImplementation(async (id: string) => {
      if (id === 'r1') throw new Error('boom');
      return real(id);
    });
    await expect(s.guard.reconcileAll()).resolves.toBeUndefined();
    expect(spy).toHaveBeenCalledWith('r2');
    expect(s.notify).toHaveBeenCalledTimes(1);
    expect(s.notify.mock.calls[0][0]).toContain('W1');
    expect(s.notify.mock.calls[0][0]).toContain('boom');
  });
});

describe('resolveDuplicate', () => {
  it('keeps the chosen marker, removes the other, repoints mapping', async () => {
    const s = setup(
      { 'A/.pubobs': mkText(mk('r1', 'F1')), 'B/.pubobs': mkText(mk('r1', 'F1')), 'A/a.md': 'x', 'B/b.md': 'y' },
      { r1: rm('Wiki', 'Gone', 'F1') },
    );
    await s.guard.resolveDuplicate('r1', 'B');
    expect('B/.pubobs' in s.v.files).toBe(true);
    expect('A/.pubobs' in s.v.files).toBe(false);
    expect(s.v.files['A/a.md']).toBe('x');
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('B');
    expect(s.upsert).toHaveBeenCalledWith('r1', 'B', '');
  });
});

describe('resolveDuplicate and sync state', () => {
  const dup = () => setup(
    { 'A/.pubobs': mkText(mk('r1', 'F1')), 'B/.pubobs': mkText(mk('r1', 'F1')) },
    { r1: rm('Wiki', 'A', 'F1') },
  );
  it('forgets what was synced when another copy is kept', async () => {
    const s = dup();
    s.settings.syncHashes = { r1: { 'a.md': 'h' } };
    await s.guard.resolveDuplicate('r1', 'B');
    expect(s.settings.syncHashes.r1).toBeUndefined();
  });
  it('keeps it when the same folder is kept', async () => {
    const s = dup();
    s.settings.syncHashes = { r1: { 'a.md': 'h' } };
    await s.guard.resolveDuplicate('r1', 'A');
    expect(s.settings.syncHashes.r1).toEqual({ 'a.md': 'h' });
  });
});

describe('check, before a project exists', () => {
  it('accepts a free folder and writes nothing', async () => {
    const s = setup({ 'Notes/a.md': 'x' }, {});
    expect(await s.guard.check('Notes/')).toEqual({ ok: true });
    expect(s.v.files).toEqual({ 'Notes/a.md': 'x' });
    expect(s.save).not.toHaveBeenCalled();
  });
  it('refuses a missing folder and a folder another project syncs', async () => {
    const s = setup({ 'Notes/.pubobs': mkText(mk('r1', 'F1', 'Wiki')) }, { r1: rm('Wiki', 'Notes', 'F1') });
    expect(await s.guard.check('Fle')).toEqual({ ok: false, reason: 'folder does not exist' });
    expect((await s.guard.check('Notes')).ok).toBe(false);
    expect((await s.guard.check('')).ok).toBe(false);
  });
});

describe('final review fixes', () => {
  it('claim refuses a missing path with no side effects', async () => {
    const s = setup({}, { r1: rm('Wiki', '') });
    expect(await s.guard.claim('r1', 'Nowhere')).toEqual({ ok: false, reason: 'folder does not exist' });
    expect(s.v.files).toEqual({});
    expect(s.save).not.toHaveBeenCalled();
    expect(s.upsert).not.toHaveBeenCalled();
  });

  it('claim refuses a path that is a file when stat is available', async () => {
    const s = setup({ 'a.md': 'x' }, { r1: rm('Wiki', '') });
    (s.v.fs as any).stat = async (p: string) => (p === 'a.md' ? { type: 'file' } : null);
    const r = await s.guard.claim('r1', 'a.md');
    expect(r.ok).toBe(false);
    expect(s.v.files['a.md/.pubobs']).toBeUndefined();
  });

  it('bootstrap skips a root marker', async () => {
    const s = setup({ '.pubobs': mkText(mk('r1', 'F1')) }, { r1: rm('Wiki', '') });
    expect(await s.guard.bootstrap()).toEqual([]);
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('');
  });

  it('verify does not follow a move to the vault root', async () => {
    const s = setup({ '.pubobs': mkText(mk('r1', 'F1')), 'a.md': 'x' }, { r1: rm('Wiki', 'Gone', 'F1') });
    const r = await s.guard.verify('r1');
    expect(r.ok).toBe(false);
    expect(s.settings.repoMappings.r1.vaultFolder).toBe('Gone');
  });

  it('verify blocks a copy next to a valid marker', async () => {
    const s = setup(
      { 'A/.pubobs': mkText(mk('r1', 'F1', 'Wiki')), 'B/.pubobs': mkText(mk('r1', 'F1', 'Wiki')) },
      { r1: rm('Wiki', 'A', 'F1') },
    );
    expect((await s.guard.verify('r1')).ok).toBe(false);
    expect(await s.guard.conflicts()).toEqual({ r1: ['A', 'B'] });
    await s.guard.resolveDuplicate('r1', 'A');
    expect('B/.pubobs' in s.v.files).toBe(false);
    expect((await s.guard.verify('r1')).ok).toBe(true);
  });

  it('verify rewrites a same-repo marker carrying a foreign folder_id', async () => {
    const s = setup({ 'A/.pubobs': mkText(mk('r1', 'G', 'Wiki')) }, { r1: rm('Wiki', 'A', 'F1') });
    expect(await s.guard.verify('r1')).toEqual({ ok: true });
    expect(parseMarker(s.v.files['A/.pubobs'])!.folder_id).toBe('F1');
  });

  it('verify blocks a marker of a different repo at P', async () => {
    const s = setup({ 'A/.pubobs': mkText(mk('r2', 'G', 'Other')) }, { r1: rm('Wiki', 'A', 'F1') });
    expect((await s.guard.verify('r1')).ok).toBe(false);
    expect(parseMarker(s.v.files['A/.pubobs'])!.folder_id).toBe('G');
  });

  it('two concurrent verifies on a legacy mapping yield one folder id', async () => {
    const s = setup({ 'L/a.md': 'x' }, { r1: rm('Wiki', 'L') });
    const slowWrite = s.v.fs.write;
    s.v.fs.write = async (p, d) => { await new Promise(r => setTimeout(r, 5)); return slowWrite(p, d); };
    const [a, b] = await Promise.all([s.guard.verify('r1'), s.guard.verify('r1')]);
    expect(a.ok && b.ok).toBe(true);
    expect(parseMarker(s.v.files['L/.pubobs'])!.folder_id).toBe(s.settings.repoMappings.r1.folderId);
  });

  it('concurrent claims do not interleave', async () => {
    const s = setup({ 'A/x.md': '1', 'B/y.md': '2' }, { r1: rm('One', ''), r2: rm('Two', '') });
    const events: string[] = [];
    const w = s.v.fs.write;
    s.v.fs.write = async (p, d) => { events.push('w ' + p); await new Promise(r => setTimeout(r, 5)); return w(p, d); };
    s.save.mockImplementation(async () => { events.push('save'); await new Promise(r => setTimeout(r, 5)); });
    await Promise.all([s.guard.claim('r1', 'A'), s.guard.claim('r2', 'B')]);
    expect(events).toEqual(['w A/.pubobs', 'save', 'w B/.pubobs', 'save']);
  });

  it('lock is released after a throw', async () => {
    const s = setup({ 'A/x.md': '1' }, { r1: rm('One', '') });
    s.save.mockRejectedValueOnce(new Error('boom'));
    expect((await s.guard.claim('r1', 'A')).ok).toBe(false);
    expect(await s.guard.claim('r1', 'A')).toEqual({ ok: true });
  });

  it('reconcileAll (which verifies internally) does not deadlock', async () => {
    const s = setup({ 'L/a.md': 'x' }, { r1: rm('Wiki', 'L') });
    await s.guard.reconcileAll();
    expect(s.settings.repoMappings.r1.folderId).toBeTruthy();
  });
});

describe('sync state on release and folder change', () => {
  const seed = (s: ReturnType<typeof setup>) => {
    for (const id of ['r1', 'r2']) {
      s.settings.syncHashes[id] = { 'a.md': 'h' };
      s.settings.pullSHAs[id] = { 'a.md': 'v' };
      s.settings.noteKeys[id] = { 'a.md': 'k' };
    }
  };
  const stateOf = (s: ReturnType<typeof setup>, id: string) =>
    [s.settings.syncHashes[id], s.settings.pullSHAs[id], s.settings.noteKeys[id]];
  const cleared = [undefined, undefined, undefined];
  const kept = [{ 'a.md': 'h' }, { 'a.md': 'v' }, { 'a.md': 'k' }];

  it('release clears only that repo', async () => {
    const s = setup({ 'A/a.md': 'x' }, { r1: rm('Wiki', 'A', 'F1'), r2: rm('Other', '') });
    seed(s);
    await s.guard.release('r1');
    expect(stateOf(s, 'r1')).toEqual(cleared);
    expect(stateOf(s, 'r2')).toEqual(kept);
  });

  it('claim of a different folder clears', async () => {
    const s = setup({ 'A/a.md': 'x', 'B/b.md': 'y' }, { r1: rm('Wiki', 'A', 'F1') });
    seed(s);
    expect(await s.guard.claim('r1', 'B')).toEqual({ ok: true });
    expect(stateOf(s, 'r1')).toEqual(cleared);
  });

  it('claim from no folder clears leftover state', async () => {
    const s = setup({ 'B/b.md': 'y' }, { r1: rm('Wiki', '') });
    seed(s);
    await s.guard.claim('r1', 'B');
    expect(stateOf(s, 'r1')).toEqual(cleared);
  });

  it('claim of the same folder keeps state', async () => {
    const s = setup({ 'A/a.md': 'x' }, { r1: rm('Wiki', 'A', 'F1') });
    seed(s);
    await s.guard.claim('r1', 'A');
    expect(stateOf(s, 'r1')).toEqual(kept);
  });

  it('claim of a moved folder carrying the marker keeps state', async () => {
    const s = setup({ 'B/.pubobs': mkText(mk('r1', 'F1', 'Wiki')), 'B/a.md': 'x' }, { r1: rm('Wiki', 'A', 'F1') });
    seed(s);
    expect(await s.guard.claim('r1', 'B')).toEqual({ ok: true });
    expect(stateOf(s, 'r1')).toEqual(kept);
  });

  it('a claim whose settings save fails keeps state', async () => {
    const s = setup({ 'A/a.md': 'x', 'B/b.md': 'y' }, { r1: rm('Wiki', 'A', 'F1') });
    seed(s);
    s.save.mockRejectedValueOnce(new Error('disk'));
    expect((await s.guard.claim('r1', 'B')).ok).toBe(false);
    expect(stateOf(s, 'r1')).toEqual(kept);
  });
});
