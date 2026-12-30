import {
  gitBlobSha, buildSyncPayload, conflictNoticeText, showsGitCredentialUI, syncFailureNotice, syncVersionLabel,
} from '../src/versioning';

describe('gitBlobSha', () => {
  test('known vector: "hello\\n"', async () => {
    expect(await gitBlobSha('hello\n')).toBe('ce013625030ba8dba906f756967f9e9ca394464a');
  });

  test('known vector: empty content', async () => {
    expect(await gitBlobSha('')).toBe('e69de29bb2d1d6434b8b29ae775ad8c2e48c5391');
  });

  test('hashes the UTF-8 bytes (byte length, not string length)', async () => {
    // `printf 'привет\n' | git hash-object --stdin`
    expect(await gitBlobSha('привет\n')).toBe(await gitBlobSha(new TextEncoder().encode('привет\n')));
    expect(await gitBlobSha('привет\n')).toBe('d0f56e135b2282bfdd87b1cae5d0238b6a193ab5');
  });
});

describe('buildSyncPayload', () => {
  const file = (path: string) => ({ path, md_content: 'x', encrypted_html: 'h', frontmatter: {} });

  test('always marks the request versioned and fills base_ver from the remembered vers', () => {
    const p = buildSyncPayload({
      files: [file('new.md'), file('changed.md')],
      assets: [{ path: 'img.png', content: 'AA==' }],
      dataFiles: [{ path: 'd.csv', content: 'a,b' }, { path: 'new.csv', content: '' }],
      deletedPaths: ['gone.md', 'never-pulled.md'],
      knownVers: { 'changed.md': 'sha-changed', 'd.csv': 'sha-csv', 'gone.md': 'sha-gone', 'img.png': 'sha-img' },
      contentBackend: 'native',
    });
    expect(p.versioned).toBe(true);
    expect(p.files.map(f => [f.path, f.base_ver])).toEqual([['new.md', ''], ['changed.md', 'sha-changed']]);
    expect(p.data_files).toEqual([
      { path: 'd.csv', content: 'a,b', base_ver: 'sha-csv' },
      { path: 'new.csv', content: '', base_ver: '' },
    ]);
    expect(p.deleted_paths).toEqual([
      { path: 'gone.md', base_ver: 'sha-gone' },
      { path: 'never-pulled.md', base_ver: '' },
    ]);
  });

  // A backend that predates native storage decodes deleted_paths as []string
  // and 400s the whole request on the object form, so only native repos get
  // objects. versioned/base_ver are unknown fields there, which Go's decoder
  // ignores, so they are safe to send to any backend.
  test('deleted_paths are objects only for native repos', () => {
    const input = {
      files: [file('a.md')], assets: [], dataFiles: [{ path: 'd.csv', content: 'x' }],
      deletedPaths: ['gone.md'], knownVers: { 'gone.md': 'sha-gone', 'a.md': 'sha-a' },
    };
    expect(buildSyncPayload({ ...input, contentBackend: 'native' }).deleted_paths)
      .toEqual([{ path: 'gone.md', base_ver: 'sha-gone' }]);
    for (const backend of ['git', undefined] as const) {
      const p = buildSyncPayload({ ...input, contentBackend: backend });
      expect(p.deleted_paths).toEqual(['gone.md']);
      // The old-server-safe shape: the fields an old backend decodes keep
      // their old types; the new ones are extra keys it ignores.
      expect(p.files[0]).toEqual({ path: 'a.md', md_content: 'x', encrypted_html: 'h', frontmatter: {}, base_ver: 'sha-a' });
      expect(p.data_files[0]).toEqual({ path: 'd.csv', content: 'x', base_ver: '' });
      expect(p.versioned).toBe(true);
    }
  });

  test('assets carry no base_ver (last writer wins server-side)', () => {
    const p = buildSyncPayload({
      files: [], assets: [{ path: 'img.png', content: 'AA==' }], dataFiles: [], deletedPaths: [],
      knownVers: { 'img.png': 'sha-img' },
    });
    expect(p.assets).toEqual([{ path: 'img.png', content: 'AA==' }]);
    expect('base_ver' in p.assets[0]).toBe(false);
  });
});

describe('conflictNoticeText', () => {
  test('lists every path when there are few', () => {
    const t = conflictNoticeText('Blog', ['a.md', 'b.md']);
    expect(t).toContain('a.md');
    expect(t).toContain('b.md');
    expect(t).toContain('Blog');
    expect(t).not.toContain('more');
  });

  test('caps the list at five and counts the rest', () => {
    const paths = ['1.md', '2.md', '3.md', '4.md', '5.md', '6.md', '7.md'];
    const t = conflictNoticeText('Blog', paths);
    expect(t).toContain('5.md');
    expect(t).not.toContain('6.md');
    expect(t).toContain('and 2 more');
  });
});

describe('syncFailureNotice', () => {
  const err = (status: number, message: string, body?: unknown) =>
    Object.assign(new Error(message), { status, body });

  test('409 conflict names the conflicting paths', () => {
    const n = syncFailureNotice(err(409, 'conflict', { error: 'conflict', paths: ['a.md'] }), 'Blog', 'native');
    expect(n?.kind).toBe('conflict');
    expect(n?.text).toContain('a.md');
  });

  test('503 while migrating', () => {
    const n = syncFailureNotice(err(503, 'repo is migrating'), 'Blog', 'native');
    expect(n?.text).toBe('Pentaflake: this repository is being migrated; try again in a few minutes.');
  });

  test('503 contention asks to retry shortly', () => {
    const n = syncFailureNotice(err(503, 'too much contention, sync again'), 'Blog', 'native');
    expect(n?.text).toMatch(/try again/i);
    expect(n?.text).not.toMatch(/migrated/);
  });

  test('git credential hint only for git repos', () => {
    const e = err(403, 'configure your git credential for this repo before publishing');
    expect(syncFailureNotice(e, 'Blog', 'git')?.text).toContain('Settings before publishing');
    expect(syncFailureNotice(e, 'Blog', undefined)?.text).toContain('Settings before publishing');
    expect(syncFailureNotice(e, 'Blog', 'native')).toBeNull();
  });

  test('anything else is left to the generic failure notice', () => {
    expect(syncFailureNotice(err(500, 'boom'), 'Blog', 'native')).toBeNull();
  });
});

describe('showsGitCredentialUI', () => {
  test('git repos (and old servers without the field) show credentials; native repos do not', () => {
    expect(showsGitCredentialUI('git')).toBe(true);
    expect(showsGitCredentialUI(undefined)).toBe(true);
    expect(showsGitCredentialUI('native')).toBe(false);
  });
});

describe('syncVersionLabel', () => {
  test('native responses show the version number', () => {
    expect(syncVersionLabel({ commit_sha: '42', seq: 42 })).toBe('version 42');
  });
  test('git responses show the short commit sha', () => {
    expect(syncVersionLabel({ commit_sha: 'abc1234567890' })).toBe('abc1234');
  });
});
