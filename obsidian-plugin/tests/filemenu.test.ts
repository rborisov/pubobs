import { fileMenu } from '../src/filemenu';

const settings = (over: Record<string, unknown> = {}): any => ({
  dataFileExtensions: 'csv',
  repoMappings: {
    r: { repoName: 'P', vaultFolder: 'P', subfolder: 'posts/', contentBackend: 'native' },
    g: { repoName: 'G', vaultFolder: 'G', subfolder: '', contentBackend: 'git' },
    u: { repoName: 'U', vaultFolder: '', subfolder: '' },
  },
  syncHashes: { r: { 'posts/a.md': 'h', 'posts/d.csv': 'h' } },
  pullSHAs: {},
  ...over,
});
const file = (path: string): any => ({ path, extension: path.split('.').pop() });

describe('the file menu block', () => {
  it('offers everything for a synced note', () => {
    expect(fileMenu(file('P/a.md'), settings())).toEqual({
      repoId: 'r', repoPath: 'posts/a.md', actions: ['sync-file', 'sync-project', 'share', 'history'],
    });
  });
  it('has no share link before the note is synced, or for a data file', () => {
    expect(fileMenu(file('P/new.md'), settings())?.actions).toEqual(['sync-file', 'sync-project', 'history']);
    expect(fileMenu(file('P/d.csv'), settings())?.actions).toEqual(['sync-file', 'sync-project', 'history']);
  });
  it('has no history for a git project', () => {
    expect(fileMenu(file('G/a.md'), settings())?.actions).toEqual(['sync-file', 'sync-project']);
  });
  it('offers only the project sync for a file sync does not carry', () => {
    expect(fileMenu(file('P/pic.png'), settings())?.actions).toEqual(['sync-project']);
  });
  it('is absent outside project folders', () => {
    expect(fileMenu(file('Other/a.md'), settings())).toBeNull();
    expect(fileMenu(file('Pa.md'), settings())).toBeNull();
  });
});
