jest.mock('obsidian', () => ({ requestUrl: jest.fn(), Notice: class {}, Modal: class {}, TFile: class {} }));

import { resolveHistoryTarget, diffLines, historyErrorText, restoreVersion, stripPluginBlock } from '../src/history';
import { fnv1a, gitBlobSha } from '../src/versioning';
import { DEFAULT_SETTINGS } from '../src/types';
import type { PubObsSettings } from '../src/types';

const settings = (backend: 'native' | 'git' | undefined = 'native'): PubObsSettings => ({
  ...DEFAULT_SETTINGS,
  dataFileExtensions: 'csv',
  repoMappings: { r1: { repoName: 'Wiki', vaultFolder: 'Team/Wiki', subfolder: 'docs/', contentBackend: backend } },
  syncHashes: { r1: { 'docs/a.md': 'h' } },
  pullSHAs: { r1: { 'docs/t.csv': 'v' } },
});

describe('resolveHistoryTarget', () => {
  it('resolves a synced note and a data file with the subfolder', () => {
    expect(resolveHistoryTarget('Team/Wiki/a.md', settings())).toEqual({ repoId: 'r1', repoPath: 'docs/a.md' });
    expect(resolveHistoryTarget('Team/Wiki/t.csv', settings())).toEqual({ repoId: 'r1', repoPath: 'docs/t.csv' });
  });
  it('says why it cannot', () => {
    expect(resolveHistoryTarget('Elsewhere/a.md', settings())).toEqual({ reason: 'This file is not in a Pentaflake folder.' });
    expect(resolveHistoryTarget('Team/Wiki/new.md', settings())).toEqual({ reason: 'This file has not been synced yet.' });
    for (const backend of ['git', undefined] as const) {
      const s = settings();
      s.repoMappings.r1.contentBackend = backend;
      expect(resolveHistoryTarget('Team/Wiki/a.md', s)).toEqual({ reason: 'History is available only for projects stored in Pentaflake.' });
    }
  });
  it('refuses other attachments', () => {
    expect(resolveHistoryTarget('Team/Wiki/p.png', settings())).toEqual({ reason: 'History is available only for notes and data files.' });
  });
});

describe('diffLines', () => {
  const show = (a: string, b: string) => diffLines(a, b)!.map(l => ({ same: ' ', add: '+', del: '-' }[l.type] + l.text));
  it('marks added, removed and unchanged lines', () => {
    expect(show('a\nb\nc\n', 'a\nc\nd\n')).toEqual([' a', '-b', ' c', '+d']);
  });
  it('treats CRLF like LF', () => {
    expect(show('a\r\nb', 'a\nb')).toEqual([' a', ' b']);
  });
  it('handles an empty old text', () => {
    expect(show('', 'x')).toEqual(['+x']);
  });
  it('gives up on huge inputs', () => {
    const big = 'x\n'.repeat(2001);
    expect(diffLines(big, big + 'y')).toBeNull();
  });
});

describe('historyErrorText', () => {
  it('names an old server', () => {
    expect(historyErrorText(Object.assign(new Error('non-JSON'), { status: 404 })))
      .toBe('The Pentaflake server needs updating to show history.');
  });
  it('passes on what the server said', () => {
    expect(historyErrorText(Object.assign(new Error('repo not found'), { status: 404, body: { error: 'repo not found' } })))
      .toBe('repo not found');
  });
});

describe('restoreVersion', () => {
  const deps = (local: string, synced: string, answer = false, newest: string | null = 'newest') => {
    const s = settings();
    s.syncHashes = { r1: { 'docs/a.md': fnv1a(synced) } };
    s.pullSHAs = { r1: {} };
    return {
      settings: s,
      repoId: 'r1',
      repoPath: 'docs/a.md',
      saveSettings: jest.fn(async () => {}),
      read: jest.fn(async () => local),
      write: jest.fn(async () => {}),
      confirm: jest.fn(async () => answer),
      newest: jest.fn(async () => newest),
    };
  };

  it('writes without asking when nothing is unsynced, and marks the file to publish', async () => {
    const d = deps('now', 'now');
    expect(await restoreVersion(d, 'old')).toBe(true);
    expect(d.confirm).not.toHaveBeenCalled();
    expect(d.write).toHaveBeenCalledWith('old');
    expect(d.settings.pullSHAs.r1['docs/a.md']).toBe(await gitBlobSha('newest'));
    expect(d.settings.syncHashes.r1['docs/a.md']).toBe('');
    expect(d.saveSettings).toHaveBeenCalled();
  });
  it('asks before losing unsynced edits, and changes nothing if declined', async () => {
    const d = deps('edited', 'synced');
    expect(await restoreVersion(d, 'old')).toBe(false);
    expect(d.confirm).toHaveBeenCalledWith('This file has changes that are not synced. Restoring will lose them.');
    expect(d.write).not.toHaveBeenCalled();
    expect(d.saveSettings).not.toHaveBeenCalled();
  });
  it('writes when the loss is accepted', async () => {
    const d = deps('edited', 'synced', true);
    expect(await restoreVersion(d, 'old')).toBe(true);
    expect(d.write).toHaveBeenCalledWith('old');
  });
  it('publishes as a new file when the server has since deleted it', async () => {
    const d = deps('now', 'now', false, null);
    await restoreVersion(d, 'old');
    expect('docs/a.md' in d.settings.pullSHAs.r1).toBe(false);
    expect('docs/a.md' in d.settings.syncHashes.r1).toBe(false);
  });
  it('changes nothing when the newest version cannot be read', async () => {
    const d = deps('now', 'now');
    d.newest.mockRejectedValue(new Error('offline'));
    await expect(restoreVersion(d, 'old')).rejects.toThrow('offline');
    expect(d.write).not.toHaveBeenCalled();
    expect(d.saveSettings).not.toHaveBeenCalled();
  });
});

describe('stripPluginBlock', () => {
  const block = 'pubobs-plugins:\n  - id: dataview\n    version: 1.0.0\n';
  it('removes the block sync added, and empty frontmatter with it', () => {
    expect(stripPluginBlock(`---\n${block}---\nbody\n`)).toBe('body\n');
  });
  it('keeps the rest of the frontmatter', () => {
    expect(stripPluginBlock(`---\ntitle: T\n${block}tags:\n  - a\n---\nbody`)).toBe('---\ntitle: T\ntags:\n  - a\n---\nbody');
  });
  it('leaves other text alone', () => {
    for (const t of ['body', '---\ntitle: T\n---\nbody', 'pubobs-plugins: in the body']) expect(stripPluginBlock(t)).toBe(t);
  });
});
