jest.mock('obsidian', () => ({ requestUrl: jest.fn(), Notice: class {}, Modal: class {}, TFile: class {} }));

import { resolveHistoryTarget, diffLines, historyErrorText, restoreVersion } from '../src/history';
import { fnv1a } from '../src/versioning';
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
    expect(resolveHistoryTarget('Elsewhere/a.md', settings())).toEqual({ reason: 'This file is not in a PubObs folder.' });
    expect(resolveHistoryTarget('Team/Wiki/new.md', settings())).toEqual({ reason: 'This file has not been synced yet.' });
    for (const backend of ['git', undefined] as const) {
      const s = settings();
      s.repoMappings.r1.contentBackend = backend;
      expect(resolveHistoryTarget('Team/Wiki/a.md', s)).toEqual({ reason: 'History is available only for projects stored in PubObs.' });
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
      .toBe('The PubObs server needs updating to show history.');
  });
  it('passes on what the server said', () => {
    expect(historyErrorText(Object.assign(new Error('repo not found'), { status: 404, body: { error: 'repo not found' } })))
      .toBe('repo not found');
  });
});

describe('restoreVersion', () => {
  const deps = (local: string, synced: string, answer = false) => ({
    read: jest.fn(async () => local),
    write: jest.fn(async () => {}),
    confirm: jest.fn(async () => answer),
    lastSyncedHash: fnv1a(synced),
    knownVer: undefined,
  });

  it('writes without asking when nothing is unsynced', async () => {
    const d = deps('now', 'now');
    expect(await restoreVersion(d, 'old')).toBe(true);
    expect(d.confirm).not.toHaveBeenCalled();
    expect(d.write).toHaveBeenCalledWith('old');
  });
  it('asks before losing unsynced edits, and keeps them if declined', async () => {
    const d = deps('edited', 'synced');
    expect(await restoreVersion(d, 'old')).toBe(false);
    expect(d.confirm).toHaveBeenCalledWith('This file has changes that are not synced. Restoring will lose them.');
    expect(d.write).not.toHaveBeenCalled();
  });
  it('writes when the loss is accepted', async () => {
    const d = deps('edited', 'synced', true);
    expect(await restoreVersion(d, 'old')).toBe(true);
    expect(d.write).toHaveBeenCalledWith('old');
  });
});
