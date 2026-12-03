import {
  parseMarker, serializeMarker, findMarkers, pathRelation, checkCandidate,
  decideSync, describeFolderChange, MarkerFS, Marker, FoundMarker, MARKER_NAME,
} from '../src/folders';
import type { RepoMapping } from '../src/types';

function memFS(files: Record<string, string>): MarkerFS {
  const dirs = new Set<string>(['']);
  for (const f of Object.keys(files)) {
    const parts = f.split('/');
    for (let i = 1; i < parts.length; i++) dirs.add(parts.slice(0, i).join('/'));
  }
  const parent = (p: string) => (p.includes('/') ? p.slice(0, p.lastIndexOf('/')) : '');
  return {
    async list(dir) {
      return {
        files: Object.keys(files).filter(f => parent(f) === dir),
        folders: [...dirs].filter(d => d !== '' && parent(d) === dir),
      };
    },
    async exists(p) { return p in files || dirs.has(p); },
    async read(p) { return files[p]; },
    async write(p, d) { files[p] = d; },
    async remove(p) { delete files[p]; },
  };
}

const mk = (repo_id: string, folder_id: string, repo_name = repo_id): Marker =>
  ({ v: 1, repo_id, folder_id, repo_name });
const fm = (path: string, m: Marker): FoundMarker => ({ path, marker: m });
const map = (vaultFolder: string, repoName = 'r', folderId = 'F'): RepoMapping & { folderId: string } =>
  ({ repoName, vaultFolder, subfolder: '', folderId });

describe('parseMarker', () => {
  it('rejects bad input', () => {
    expect(parseMarker('{')).toBeNull();
    expect(parseMarker('{"v":2,"repo_id":"a","folder_id":"b","repo_name":"c"}')).toBeNull();
    expect(parseMarker('{"v":1,"repo_id":"a","repo_name":"c"}')).toBeNull();
    expect(parseMarker('{"v":1,"repo_id":"","folder_id":"b","repo_name":"c"}')).toBeNull();
    expect(parseMarker('null')).toBeNull();
  });
  it('round-trips', () => {
    const m = mk('a', 'b', 'c');
    expect(parseMarker(serializeMarker(m))).toEqual(m);
  });
});

describe('findMarkers unlistable directories', () => {
  it('skips a directory whose listing throws and still finds the others', async () => {
    const base = memFS({
      'Good/.pubobs': serializeMarker(mk('r1', 'f1')),
      'Bad/x.md': 'x',
      'Bad/.pubobs': serializeMarker(mk('r2', 'f2')),
    });
    const fs: MarkerFS = {
      ...base,
      async list(dir) {
        if (dir === 'Bad') throw new Error("ENOENT: no such file or directory, stat '/v/Bad/link'");
        return base.list(dir);
      },
    };
    expect((await findMarkers(fs)).map(f => f.path)).toEqual(['Good']);
  });

  it('still throws when the vault root cannot be listed', async () => {
    const fs: MarkerFS = { ...memFS({}), async list() { throw new Error('boom'); } };
    await expect(findMarkers(fs)).rejects.toThrow('boom');
  });
});

describe('findMarkers', () => {
  it('skips dot folders', async () => {
    const fs = memFS({
      [`.obsidian/x/${MARKER_NAME}`]: serializeMarker(mk('a', 'b')),
      [`Notes/Wiki/${MARKER_NAME}`]: serializeMarker(mk('c', 'd')),
      [`Notes/Bad/${MARKER_NAME}`]: '{',
    });
    const found = await findMarkers(fs);
    expect(found.map(f => f.path)).toEqual(['Notes/Wiki']);
  });
  it('finds a root marker with empty path', async () => {
    const fs = memFS({ [MARKER_NAME]: serializeMarker(mk('a', 'b')) });
    expect((await findMarkers(fs)).map(f => f.path)).toEqual(['']);
  });
});

describe('pathRelation', () => {
  it('uses whole segments', () => {
    expect(pathRelation('Notes/ab', 'Notes/a')).toBe('apart');
    expect(pathRelation('Notes/a/b', 'Notes/a')).toBe('inside');
    expect(pathRelation('Notes', 'Notes/a')).toBe('contains');
    expect(pathRelation('Notes/a', 'Notes/a')).toBe('same');
  });
});

describe('checkCandidate', () => {
  const mappings = { other: map('Notes/Other', 'OtherRepo', 'X'), self: map('Mine', 'Me', 'S') };
  it('rejects child of another repo folder', () => {
    const r = checkCandidate('Notes/Other/sub', [], mappings, 'self');
    expect(r.ok).toBe(false);
    if (!r.ok) expect(r.reason).toContain('OtherRepo');
  });
  it('rejects a parent', () => {
    expect(checkCandidate('Notes', [], mappings, 'self').ok).toBe(false);
  });
  it('rejects a folder holding another repo marker', () => {
    const r = checkCandidate('Elsewhere', [fm('Elsewhere', mk('zzz', 'q', 'ZRepo'))], mappings, 'self');
    expect(r.ok).toBe(false);
    if (!r.ok) expect(r.reason).toContain('ZRepo');
  });
  it('accepts an unrelated folder', () => {
    expect(checkCandidate('Free', [], mappings, 'self')).toEqual({ ok: true });
  });
  it('adopts own marker', () => {
    const m = mk('self', 'F9');
    expect(checkCandidate('Free', [fm('Free', m)], mappings, 'self')).toEqual({ ok: true, adopt: m });
  });
  it('accepts own current folder', () => {
    expect(checkCandidate('Mine', [], mappings, 'self').ok).toBe(true);
  });
  it('rejects a child of own mapped folder', () => {
    expect(checkCandidate('Mine/sub', [], mappings, 'self').ok).toBe(false);
  });
  it('rejects a parent of own mapped folder', () => {
    const r = checkCandidate('Mine', [], { self: map('Mine/deep', 'Me', 'S') }, 'self');
    expect(r.ok).toBe(false);
  });
  it('rejects overlap (not same) with own marker', () => {
    const own = mk('self', 'F9');
    expect(checkCandidate('Free/sub', [fm('Free', own)], mappings, 'self').ok).toBe(false);
    expect(checkCandidate('Free', [fm('Free/sub', own)], mappings, 'self').ok).toBe(false);
  });
  it('treats a mapping of "/" or " " as unset', () => {
    const m = { other: map('/', 'O', 'X'), o2: map(' ', 'O2', 'Y') };
    expect(checkCandidate('Free', [], m, 'self')).toEqual({ ok: true });
  });
});

describe('decideSync', () => {
  const P = 'Notes/P';
  it('ok without rewrite for a matching marker', () => {
    expect(decideSync('r1', map(P, 'r', 'F'), [fm(P, mk('r1', 'F', 'r'))], true))
      .toEqual({ kind: 'ok', rewrite: false });
  });
  it('rewrite for wrong repo_id', () => {
    expect(decideSync('r1', map(P, 'r', 'F'), [fm(P, mk('wrong', 'F', 'r'))], true))
      .toEqual({ kind: 'ok', rewrite: true });
  });
  it('rewrite for wrong repo_name', () => {
    expect(decideSync('r1', map(P, 'r', 'F'), [fm(P, mk('r1', 'F', 'old'))], true))
      .toEqual({ kind: 'ok', rewrite: true });
  });
  it('restore when no marker and folder exists', () => {
    expect(decideSync('r1', map(P), [], true)).toEqual({ kind: 'restore' });
  });
  it('blocked when no marker and folder gone', () => {
    expect(decideSync('r1', map(P), [], false).kind).toBe('blocked');
  });
  it('moved when exactly one match elsewhere', () => {
    expect(decideSync('r1', map(P), [fm('New/Q', mk('r1', 'F'))], false))
      .toEqual({ kind: 'moved', to: 'New/Q' });
  });
  it('blocked with duplicates for two matches', () => {
    const d = decideSync('r1', map(P), [fm('A', mk('r1', 'F')), fm('B', mk('r1', 'F'))], true);
    expect(d.kind).toBe('blocked');
    if (d.kind === 'blocked') expect(d.duplicates).toEqual(expect.arrayContaining(['A', 'B']));
  });
  it('blocked when a different marker is nested above or below P', () => {
    const here = fm(P, mk('r1', 'F'));
    expect(decideSync('r1', map(P), [here, fm('Notes', mk('o', 'G'))], true).kind).toBe('blocked');
    expect(decideSync('r1', map(P), [here, fm(P + '/deep', mk('o', 'G'))], true).kind).toBe('blocked');
  });
  it('blocked when P holds a different repo marker', () => {
    const d = decideSync('r1', map(P), [fm(P, mk('o', 'G', 'Other'))], true);
    expect(d.kind).toBe('blocked');
    if (d.kind === 'blocked') expect(d.reason).toMatch(/\.pubobs/);
  });
  it('rewrites a same-repo marker with a foreign folder_id when no marker carries F', () => {
    expect(decideSync('r1', map(P), [fm(P, mk('r1', 'G'))], true)).toEqual({ kind: 'ok', rewrite: true });
  });
  it('blocks a same-repo foreign-id marker at P when F lives elsewhere', () => {
    expect(decideSync('r1', map(P), [fm(P, mk('r1', 'G')), fm('Copy', mk('r1', 'F'))], true).kind).toBe('blocked');
  });
  it('blocks with duplicates when a copy exists next to a valid marker at P', () => {
    const d = decideSync('r1', map(P), [fm(P, mk('r1', 'F')), fm('Copy', mk('r1', 'F'))], true);
    expect(d.kind).toBe('blocked');
    if (d.kind === 'blocked') expect(d.duplicates).toEqual([P, 'Copy']);
  });
  it('blocks a copy nested inside the synced folder', () => {
    const d = decideSync('r1', map(P), [fm(P, mk('r1', 'F')), fm(P + '/Backup', mk('r1', 'F'))], true);
    expect(d.kind).toBe('blocked');
  });
  it('does not move when P still exists and the marker is elsewhere', () => {
    expect(decideSync('r1', map(P), [fm('New/Q', mk('r1', 'F'))], true).kind).toBe('blocked');
  });
  it('never moves to the vault root', () => {
    const d = decideSync('r1', map(P), [fm('', mk('r1', 'F'))], false);
    expect(d.kind).toBe('blocked');
    if (d.kind === 'blocked') expect(d.reason).toMatch(/vault root/);
  });
  it('unrelated markers do not block', () => {
    expect(decideSync('r1', map(P), [fm(P, mk('r1', 'F')), fm('Other', mk('o', 'G'))], true).kind).toBe('ok');
  });
});

describe('describeFolderChange', () => {
  it('classifies changes', () => {
    expect(describeFolderChange('Notes/', ' Notes ')).toBe('noop');
    expect(describeFolderChange('Notes', '')).toBe('release');
    expect(describeFolderChange('Notes', '/')).toBe('release');
    expect(describeFolderChange('', 'Notes')).toBe('claim');
    expect(describeFolderChange('A', 'B')).toBe('claim');
    expect(describeFolderChange('', '')).toBe('noop');
  });
});
