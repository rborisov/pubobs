// Mock renderer to avoid DOM dependency (document.styleSheets)
jest.mock('../src/renderer', () => ({
  renderNoteToHTML: jest.fn().mockResolvedValue({ html: '<p>mock</p>', assets: new Map() }),
  extractStyles: jest.fn().mockReturnValue(''),
}));

// Mock obsidian before importing sync so the module loads without errors
jest.mock('obsidian', () => ({
  App: class {},
  TFile: class {},
  __notices: [] as string[],
  // Mirrors the __notices pattern: the mock fn lives on the mocked module so
  // the factory (hoisted above every import) never closes over a
  // still-in-TDZ outer const. Tests reach it via jest.requireMock('obsidian').
  __requestUrlMock: jest.fn(),
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  requestUrl: (...args: any[]) => (require('obsidian').__requestUrlMock)(...args),
  Notice: class {
    constructor(message?: string) {
      // eslint-disable-next-line @typescript-eslint/no-var-requires
      (require('obsidian').__notices as string[]).push(message ?? '');
    }
    setMessage() {}
    hide() {}
  },
  Modal: class {
    constructor(public app: unknown) {}
    open() {}
    close() {}
    get contentEl() { return { createEl: () => ({ createEl: () => {} }), createDiv: () => ({ createEl: () => {} }), empty: () => {} }; }
  },
  parseYaml: (s: string) => {
    // Minimal YAML parser for tests: handle simple key: value pairs and lists
    const result: Record<string, unknown> = {};
    const lines = s.split('\n');
    let i = 0;
    while (i < lines.length) {
      const line = lines[i];
      const kv = line.match(/^([^:]+):\s*(.*)/);
      if (kv) {
        const key = kv[1].trim();
        const val = kv[2].trim();
        if (val === '' || val === '|' || val === '>') {
          // Could be a list or block — collect child lines
          const children: Array<Record<string, string>> = [];
          i++;
          let obj: Record<string, string> = {};
          while (i < lines.length && (lines[i].startsWith('  ') || lines[i].startsWith('\t'))) {
            const child = lines[i].trim();
            if (child.startsWith('- ')) {
              if (Object.keys(obj).length > 0) { children.push(obj); obj = {}; }
              const rest = child.slice(2);
              const m = rest.match(/^([^:]+):\s*(.*)/);
              if (m) obj[m[1].trim()] = m[2].trim().replace(/^["']|["']$/g, '');
            } else {
              const m = child.match(/^([^:]+):\s*(.*)/);
              if (m) obj[m[1].trim()] = m[2].trim().replace(/^["']|["']$/g, '');
            }
            i++;
          }
          if (Object.keys(obj).length > 0) children.push(obj);
          result[key] = children.length > 0 ? children : undefined;
          continue;
        } else {
          result[key] = val.replace(/^["']|["']$/g, '');
        }
      }
      i++;
    }
    return result;
  },
  stringifyYaml: (obj: Record<string, unknown>) => {
    let out = '';
    for (const [k, v] of Object.entries(obj)) {
      if (Array.isArray(v)) {
        out += `${k}:\n`;
        for (const item of v) {
          if (typeof item === 'object' && item !== null) {
            const entries = Object.entries(item as Record<string, unknown>);
            entries.forEach(([ik, iv], idx) => {
              out += idx === 0 ? `  - ${ik}: ${iv}\n` : `    ${ik}: ${iv}\n`;
            });
          } else {
            out += `  - ${item}\n`;
          }
        }
      } else {
        out += `${k}: ${v}\n`;
      }
    }
    return out;
  },
}));

import { repoPathToVaultPath, SyncManager, storedForm, semverGte, injectPluginFrontmatter, parseFrontmatterPlugins } from '../src/sync';
import { renderNoteToHTML } from '../src/renderer';
import { BackendClient } from '../src/client';
import { gitBlobSha } from '../src/versioning';
import { FolderGuard } from '../src/folderguard';
import { restoreVersion, stripPluginBlock } from '../src/history';

// FNV-1a 32-bit, mirroring sync.ts's private fnv1a() exactly — needed here
// because the pull's overwrite protection compares fnv1a(localContent)
// against the stored lastSyncedHash, and that comparison can only be
// exercised for real (rather than vacuously, via an undefined hash) if the
// test supplies a hash that actually matches or actually differs.
function fnv1aForTest(s: string): string {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 16777619) >>> 0;
  }
  return h.toString(36);
}

describe('repoPathToVaultPath', () => {
  test('no vaultFolder, no subfolder — returns path unchanged', () => {
    expect(repoPathToVaultPath('notes/foo.md', '', '')).toBe('notes/foo.md');
  });

  test('vaultFolder only — prepends folder', () => {
    expect(repoPathToVaultPath('foo.md', 'Published', '')).toBe('Published/foo.md');
  });

  test('subfolder only — strips subfolder prefix', () => {
    expect(repoPathToVaultPath('posts/foo.md', '', 'posts')).toBe('foo.md');
  });

  test('both vaultFolder and subfolder — strips subfolder, prepends vaultFolder', () => {
    expect(repoPathToVaultPath('posts/foo.md', 'Published', 'posts')).toBe('Published/foo.md');
  });

  test('subfolder with trailing slash is normalized', () => {
    expect(repoPathToVaultPath('posts/foo.md', 'Published', 'posts/')).toBe('Published/foo.md');
  });

  test('nested path with subfolder', () => {
    expect(repoPathToVaultPath('posts/2026/05/foo.md', 'Published', 'posts')).toBe('Published/2026/05/foo.md');
  });

  test('file not under subfolder — returned as-is under vaultFolder', () => {
    expect(repoPathToVaultPath('other/bar.md', 'Published', 'posts')).toBe('Published/other/bar.md');
  });
});

describe('semverGte', () => {
  test('equal versions', () => expect(semverGte('1.2.3', '1.2.3')).toBe(true));
  test('installed higher patch', () => expect(semverGte('1.2.4', '1.2.3')).toBe(true));
  test('installed lower patch', () => expect(semverGte('1.2.2', '1.2.3')).toBe(false));
  test('installed higher minor', () => expect(semverGte('1.3.0', '1.2.9')).toBe(true));
  test('installed lower minor', () => expect(semverGte('1.1.9', '1.2.0')).toBe(false));
  test('installed higher major', () => expect(semverGte('2.0.0', '1.9.9')).toBe(true));
  test('installed lower major', () => expect(semverGte('1.9.9', '2.0.0')).toBe(false));
});

describe('injectPluginFrontmatter', () => {
  test('adds pubobs-plugins to existing frontmatter', () => {
    const content = '---\ntitle: Test\n---\n\n# Hello';
    const plugins = [{ id: 'dataview', version: '0.5.55' }];
    const result = injectPluginFrontmatter(content, plugins);
    expect(result).toContain('pubobs-plugins:');
    expect(result).toContain('dataview');
    expect(result).toContain('# Hello');
  });

  test('creates frontmatter when absent', () => {
    const content = '# Hello\nNo frontmatter';
    const plugins = [{ id: 'dataview', version: '0.5.55' }];
    const result = injectPluginFrontmatter(content, plugins);
    expect(result.startsWith('---\n')).toBe(true);
    expect(result).toContain('pubobs-plugins:');
    expect(result).toContain('# Hello');
  });

  test('removes pubobs-plugins when no plugins detected', () => {
    const content = '---\ntitle: Test\npubobs-plugins:\n  - id: dataview\n    version: 0.5.55\n---\n\n# Hello';
    const result = injectPluginFrontmatter(content, []);
    expect(result).not.toContain('pubobs-plugins');
    expect(result).toContain('title: Test');
  });

  test('no-op when no plugins and no existing pubobs-plugins', () => {
    const content = '---\ntitle: Test\n---\n\n# Hello';
    const result = injectPluginFrontmatter(content, []);
    expect(result).toBe(content);
  });
});

describe('parseFrontmatterPlugins', () => {
  test('returns empty for note without frontmatter', () => {
    expect(parseFrontmatterPlugins('# Hello')).toEqual([]);
  });

  test('returns empty for frontmatter without pubobs-plugins', () => {
    expect(parseFrontmatterPlugins('---\ntitle: Test\n---\n# Hello')).toEqual([]);
  });

  test('returns plugins from frontmatter', () => {
    const content = '---\npubobs-plugins:\n  - id: dataview\n    version: "0.5.55"\n---\n# Hello';
    expect(parseFrontmatterPlugins(content)).toEqual([{ id: 'dataview', version: '0.5.55' }]);
  });

  test('returns multiple plugins', () => {
    const content = '---\npubobs-plugins:\n  - id: dataview\n    version: "0.5.55"\n  - id: templater-obsidian\n    version: "1.16.0"\n---\n# Hello';
    const result = parseFrontmatterPlugins(content);
    expect(result).toHaveLength(2);
    expect(result[0].id).toBe('dataview');
    expect(result[1].id).toBe('templater-obsidian');
  });
});

describe('SyncManager.syncRepo', () => {
  function makeMockApp(vaultFiles: Record<string, boolean> = {}) {
    const TFileMock = (jest.requireMock('obsidian') as any).TFile;
    const livePaths = new Set(Object.keys(vaultFiles).filter(k => vaultFiles[k]));
    const makeFile = (path: string) => {
      const base = path.slice(path.lastIndexOf('/') + 1);
      return { path, extension: 'md', basename: base.replace(/\.md$/, '') };
    };
    return {
      vault: {
        getFiles: jest.fn().mockImplementation(() => [...livePaths].map(makeFile)),
        getAbstractFileByPath: jest.fn((path: string) => {
          if (livePaths.has(path)) return new TFileMock();
          return null;
        }),
        create: jest.fn().mockImplementation(async (path: string) => {
          livePaths.add(path);
        }),
        modify: jest.fn().mockResolvedValue(undefined),
        createFolder: jest.fn().mockResolvedValue(undefined),
        read: jest.fn().mockResolvedValue(''),
      },
      metadataCache: {
        getFileCache: jest.fn().mockReturnValue(null),
      },
    };
  }

  function makeMockClient(files: Array<{ path: string; content: string; sha: string }> = []) {
    return {
      listFiles: jest.fn().mockResolvedValue(files),
      sync: jest.fn().mockResolvedValue({ commit_sha: 'abc1234567890' }),
    };
  }

  function makeSettings(pullSHAs: Record<string, Record<string, string>> = {}) {
    return {
      repoMappings: { 'repo-1': { repoName: 'Test', vaultFolder: 'Published', subfolder: '' } },
      pullSHAs,
      syncHashes: {},
    };
  }

  test('pulls new file from remote during pull phase', async () => {
    const app = makeMockApp();
    const client = makeMockClient([{ path: 'notes/foo.md', content: '# Foo', sha: 'abc' }]);
    const settings = makeSettings();
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    expect(app.vault.create).toHaveBeenCalledWith('Published/notes/foo.md', '# Foo');
    expect(settings.pullSHAs['repo-1']['notes/foo.md']).toBe('abc');
  });

  test('skips pull when SHA matches stored SHA', async () => {
    const app = makeMockApp();
    const client = makeMockClient([{ path: 'notes/foo.md', content: '# Foo', sha: 'abc' }]);
    const settings = makeSettings({ 'repo-1': { 'notes/foo.md': 'abc' } });
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    expect(app.vault.create).not.toHaveBeenCalled();
    expect(app.vault.modify).not.toHaveBeenCalled();
  });

  test('filters out _pubobs/ files during pull', async () => {
    const app = makeMockApp();
    const client = makeMockClient([
      { path: '_pubobs/obsidian.css', content: 'body{}', sha: 'css-sha' },
      { path: 'notes/real.md', content: '# Real', sha: 'md-sha' },
    ]);
    const settings = makeSettings();
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    expect(app.vault.create).toHaveBeenCalledTimes(1);
    expect(app.vault.create).toHaveBeenCalledWith('Published/notes/real.md', '# Real');
  });

  test('throws when no repo mapping exists', async () => {
    const app = makeMockApp();
    const client = makeMockClient([]);
    const settings = { repoMappings: {}, pullSHAs: {}, syncHashes: {} };
    const save = jest.fn();
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await expect(manager.syncRepo('missing-repo')).rejects.toThrow('No folder mapping');
  });

  // Regression tests for a real data-corruption bug: a file previously
  // pushed by this vault (tracked in syncHashes) that was later deleted or
  // renamed locally, but whose deletion never reached the remote (e.g. a
  // prior push failed), must NOT be resurrected into the vault by the next
  // pull. Before the fix, the pull phase only guarded against clobbering
  // local edits when a local file *existed*; when it was absent entirely
  // (the deleted/renamed case), it unconditionally recreated it from the
  // stale remote copy — and once recreated, the push phase immediately
  // after would see it back in the vault and stop treating it as deleted,
  // permanently losing the deletion signal.
  test('does not recreate a locally-deleted file this vault previously owned (syncHashes entry, no local file)', async () => {
    const app = makeMockApp(); // no local files exist
    const client = makeMockClient([
      { path: 'notes/old-name.md', content: '# Old', sha: 'old-sha' },
    ]);
    const settings = makeSettings();
    // This vault previously pushed notes/old-name.md (e.g. before it was
    // renamed locally), but that push's deletion of the old path never
    // reached the remote, so it's still listed there — holding exactly what
    // this vault last pushed. (Had someone else changed it since, that is a
    // delete-vs-modify conflict and the server version is restored instead.)
    (settings as any).syncHashes = { 'repo-1': { 'notes/old-name.md': fnv1aForTest('# Old') } };
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    expect(app.vault.create).not.toHaveBeenCalled();
    expect(app.vault.modify).not.toHaveBeenCalled();
  });

  test('still pulls a genuinely new remote-only path with no prior syncHashes entry', async () => {
    const app = makeMockApp(); // no local files exist
    const client = makeMockClient([
      { path: 'notes/brand-new.md', content: '# New', sha: 'new-sha' },
    ]);
    const settings = makeSettings();
    // No syncHashes entry at all for this path — this vault never owned it,
    // so it's real new content added via git/another client and should
    // still be pulled down normally.
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    expect(app.vault.create).toHaveBeenCalledWith('Published/notes/brand-new.md', '# New');
    expect(settings.pullSHAs['repo-1']['notes/brand-new.md']).toBe('new-sha');
  });

  test('shows a Notice when the pull phase fails but still attempts push', async () => {
    const app = makeMockApp();
    app.vault.getFiles = jest.fn().mockReturnValue([]);
    const client = {
      listFiles: jest.fn().mockRejectedValue(new Error('Server returned a non-JSON response (HTTP 502)')),
      sync: jest.fn().mockResolvedValue({ commit_sha: 'abc1234567890' }),
    };
    const settings = makeSettings();
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    const notices = (jest.requireMock('obsidian') as { __notices: string[] }).__notices;
    expect(notices.some(n => n.includes('pull failed') && n.includes('502'))).toBe(true);
  });

  test('still skips pulling over unsynced local edits when the file exists locally', async () => {
    const app = makeMockApp({ 'Published/notes/edited.md': true });
    app.vault.read = jest.fn().mockResolvedValue('# Locally edited content');
    const client = makeMockClient([
      { path: 'notes/edited.md', content: '# Remote content', sha: 'remote-sha' },
    ]);
    const settings = makeSettings();
    // lastSyncedHash won't match fnv1a of the current local content, since
    // the local file has been edited since the last successful push.
    (settings as any).syncHashes = { 'repo-1': { 'notes/edited.md': 'stale-hash-from-last-push' } };
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    expect(app.vault.modify).not.toHaveBeenCalled();
    // The local file is never written; the server version goes to a
    // .pubobs-conflict sibling instead ("both changed" resolution).
    expect(app.vault.create).toHaveBeenCalledTimes(1);
    expect(app.vault.create).toHaveBeenCalledWith('Published/notes/edited.md.server-remote-.pubobs-conflict', '# Remote content');
  });

  // Delete-vs-modify: this vault pulled old-pull-sha and deleted the file
  // locally, but the server has moved on since. The server wins: the newer
  // version is restored into the vault and no deletion is sent.
  test('restores a locally-deleted file the server has changed since this vault pulled it', async () => {
    const app = makeMockApp(); // no local files exist
    const client = makeMockClient([
      { path: 'notes/pulled-then-deleted.md', content: '# Pulled', sha: 'new-remote-sha' },
    ]);
    // Let the restored note render, so the push phase really runs.
    app.metadataCache.getFileCache = jest.fn().mockReturnValue({ frontmatter: {} });
    (client as any).getNoteKey = jest.fn().mockResolvedValue('AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE');
    const settings = makeSettings({ 'repo-1': { 'notes/pulled-then-deleted.md': 'old-pull-sha' } });
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    expect(app.vault.create).toHaveBeenCalledWith('Published/notes/pulled-then-deleted.md', '# Pulled');
    // The restored note is re-pushed (its pull is new to the push phase), and
    // that push must not carry a deletion of it.
    expect(client.sync).toHaveBeenCalled();
    expect((client.sync as jest.Mock).mock.calls[0][1].deleted_paths).toEqual([]);
  });

  test('sends deleted_paths for a pulled-then-deleted file even without syncHashes entry', async () => {
    const app = makeMockApp(); // file deleted locally
    const client = makeMockClient([]);
    const settings = makeSettings({ 'repo-1': { 'notes/pulled-then-deleted.md': 'pull-sha' } });
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    expect(client.sync).toHaveBeenCalled();
    const deletedPaths = (client.sync as jest.Mock).mock.calls[0][1].deleted_paths.map((d: string | { path: string }) => (typeof d === 'string' ? d : d.path));
    expect(deletedPaths).toContain('notes/pulled-then-deleted.md');
  });

  // Regression: a file that still EXISTS in the vault but momentarily fails
  // to read (e.g. a transient IO error) must never be mistaken for a
  // deletion. Before the fix, currentRepoPaths was populated only after a
  // successful read, so a read failure dropped the path from it and the push
  // phase propagated a bogus deletion to git + DB + render store, destroying
  // a live (possibly shared) note until the next sync recreated it.
  test('does not treat a read failure on an existing file as a deletion', async () => {
    const app = makeMockApp({ 'Published/notes/readfail.md': true });
    app.vault.read = jest.fn().mockRejectedValue(new Error('EIO: simulated read failure'));
    const client = makeMockClient([]);
    const settings = makeSettings();
    // The vault previously pushed this note, so it's a deletion candidate.
    (settings as any).syncHashes = { 'repo-1': { 'notes/readfail.md': 'prev-hash' } };
    const save = jest.fn().mockResolvedValue(undefined);
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');

    // Unreadable this run, so nothing to push and — crucially — nothing to
    // delete, so sync must not be invoked. If the path were wrongly treated
    // as deleted, sync would fire with it in deleted_paths.
    expect(client.sync).not.toHaveBeenCalled();
  });

  test('skips unchanged notes when syncHashes match, unless force is set', async () => {
    const TFileMock = (jest.requireMock('obsidian') as any).TFile;
    const file = { path: 'Published/notes/foo.md', extension: 'md', basename: 'foo' };
    const content = '# Hello';
    const app = {
      vault: {
        getFiles: jest.fn().mockReturnValue([file]),
        getAbstractFileByPath: jest.fn().mockReturnValue(new TFileMock()),
        create: jest.fn().mockResolvedValue(undefined),
        modify: jest.fn().mockResolvedValue(undefined),
        createFolder: jest.fn().mockResolvedValue(undefined),
        read: jest.fn().mockResolvedValue(content),
      },
      metadataCache: {
        getFileCache: jest.fn().mockReturnValue({ frontmatter: {} }),
        getFirstLinkpathDest: jest.fn().mockReturnValue(null),
      },
    };
    const client = {
      listFiles: jest.fn().mockResolvedValue([]),
      getNoteKey: jest.fn().mockResolvedValue('AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE'),
      sync: jest.fn().mockResolvedValue({ commit_sha: 'abc1234567890', note_keys: {} }),
    };
    const settings = {
      repoMappings: { 'repo-1': { repoName: 'Test', vaultFolder: 'Published', subfolder: '' } },
      pullSHAs: {},
      syncHashes: {},
      noteKeys: {},
    };
    const save = jest.fn().mockImplementation(async () => {
      // persist settings like the real saveSettings callback
    });
    const manager = new SyncManager(app as any, client as any, settings as any, save);

    await manager.syncRepo('repo-1');
    expect(client.sync).toHaveBeenCalledTimes(1);
    (client.sync as jest.Mock).mockClear();

    await manager.syncRepo('repo-1');
    expect(client.sync).not.toHaveBeenCalled();

    await manager.syncRepo('repo-1', { force: true });
    expect(client.sync).toHaveBeenCalledTimes(1);
    const syncFiles = (client.sync as jest.Mock).mock.calls[0][1].files;
    expect(syncFiles).toHaveLength(1);
    expect(syncFiles[0].path).toBe('notes/foo.md');
  });

  describe('folder guard', () => {
    const notices = () => (jest.requireMock('obsidian') as { __notices: string[] }).__notices;
    beforeEach(() => { notices().length = 0; });

    test('syncRepo stops before any request when the guard blocks', async () => {
      const app = makeMockApp();
      const client = makeMockClient();
      const settings = makeSettings();
      const guard = { hold: () => () => {}, verify: jest.fn().mockResolvedValue({ ok: false, reason: 'marker mismatch' }) };
      const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined), guard as any);

      await manager.syncRepo('repo-1');

      expect(guard.verify).toHaveBeenCalledWith('repo-1');
      expect(client.listFiles).not.toHaveBeenCalled();
      expect(client.sync).not.toHaveBeenCalled();
      expect(notices().some(n => n.includes('Test') && n.includes('marker mismatch'))).toBe(true);
    });

    test('syncRepo treats a throwing guard as blocked and does not propagate', async () => {
      const app = makeMockApp();
      const client = makeMockClient();
      const settings = makeSettings();
      const guard = { hold: () => () => {}, verify: jest.fn().mockRejectedValue(new Error('disk exploded')) };
      const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined), guard as any);

      await expect(manager.syncRepo('repo-1')).resolves.toEqual(['disk exploded']);

      expect(client.listFiles).not.toHaveBeenCalled();
      expect(notices().some(n => n.includes('"Test" not synced') && n.includes('disk exploded'))).toBe(true);
    });

    test('syncRepo stops before any request when the guard leaves the folder empty', async () => {
      const app = makeMockApp();
      const client = makeMockClient();
      const settings = makeSettings();
      const guard = {
        hold: () => () => {},
        verify: jest.fn().mockImplementation(async () => {
          settings.repoMappings['repo-1'].vaultFolder = '';
          return { ok: true };
        }),
      };
      const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined), guard as any);

      await manager.syncRepo('repo-1');

      expect(client.listFiles).not.toHaveBeenCalled();
      expect(client.sync).not.toHaveBeenCalled();
      expect(notices().some(n => n.includes('set the vault folder'))).toBe(true);
    });

    test('syncRepo proceeds when the guard allows, using the re-read folder', async () => {
      const app = makeMockApp();
      const client = makeMockClient([{ path: 'notes/foo.md', content: '# Foo', sha: 'abc' }]);
      const settings = makeSettings();
      const guard = {
        hold: () => () => {},
        verify: jest.fn().mockImplementation(async () => {
          settings.repoMappings['repo-1'].vaultFolder = 'Moved';
          return { ok: true };
        }),
      };
      const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined), guard as any);

      await manager.syncRepo('repo-1');

      expect(client.listFiles).toHaveBeenCalled();
      expect(app.vault.create).toHaveBeenCalledWith('Moved/notes/foo.md', '# Foo');
    });

    test('SyncManager without a guard behaves as before', async () => {
      const app = makeMockApp();
      const client = makeMockClient([{ path: 'notes/foo.md', content: '# Foo', sha: 'abc' }]);
      const manager = new SyncManager(app as any, client as any, makeSettings() as any, jest.fn().mockResolvedValue(undefined));
      await manager.syncRepo('repo-1');
      expect(app.vault.create).toHaveBeenCalledWith('Published/notes/foo.md', '# Foo');
    });
  });
});

describe('SyncManager key handling', () => {
  // Valid base64url-encoded 32-byte AES-256 keys — encryptHTML's
  // crypto.subtle.importKey call rejects anything the wrong length, so
  // these can't be arbitrary test strings like real code elsewhere uses.
  const FETCHED_KEY = 'AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE';
  const CACHED_KEY = 'AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI';
  const SERVER_ROTATED_KEY = 'AwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwM';
  const STALE_LOCAL_KEY = 'BAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQ';

  function makeMockFile(path: string) {
    const base = path.slice(path.lastIndexOf('/') + 1);
    return { path, extension: 'md', basename: base.replace(/\.md$/, '') };
  }

  function makeMockApp(files: unknown[], content = '# Hello') {
    return {
      vault: {
        getFiles: jest.fn().mockReturnValue(files),
        getAbstractFileByPath: jest.fn().mockReturnValue(null),
        create: jest.fn().mockResolvedValue(undefined),
        modify: jest.fn().mockResolvedValue(undefined),
        createFolder: jest.fn().mockResolvedValue(undefined),
        read: jest.fn().mockResolvedValue(content),
      },
      metadataCache: {
        getFileCache: jest.fn().mockReturnValue({ frontmatter: {} }),
        getFirstLinkpathDest: jest.fn().mockReturnValue(null),
      },
    };
  }

  function makeMockClient(noteKeys: Record<string, string> = { 'notes/foo.md': FETCHED_KEY }) {
    return {
      listFiles: jest.fn().mockResolvedValue([]),
      getNoteKey: jest.fn().mockResolvedValue(FETCHED_KEY),
      sync: jest.fn().mockResolvedValue({ commit_sha: 'abc1234567890', note_keys: noteKeys }),
    };
  }

  function makeSettings() {
    return {
      repoMappings: { 'repo-1': { repoName: 'Test', vaultFolder: 'Published', subfolder: '' } },
      pullSHAs: {},
      syncHashes: {},
      noteKeys: {} as Record<string, Record<string, string>>,
    };
  }

  test('fetches a key from the backend for a brand-new note before encrypting', async () => {
    const app = makeMockApp([makeMockFile('Published/notes/foo.md')]);
    const client = makeMockClient();
    const settings = makeSettings();
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(client.getNoteKey).toHaveBeenCalledWith('repo-1', 'notes/foo.md');
    expect(settings.noteKeys['repo-1']['notes/foo.md']).toBe(FETCHED_KEY);
  });

  test('reuses a cached key without calling getNoteKey again', async () => {
    const app = makeMockApp([makeMockFile('Published/notes/foo.md')]);
    const client = makeMockClient({ 'notes/foo.md': CACHED_KEY });
    const settings = makeSettings();
    settings.noteKeys = { 'repo-1': { 'notes/foo.md': CACHED_KEY } };
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(client.getNoteKey).not.toHaveBeenCalled();
  });

  test('overwrites the local key cache with whatever the sync response returns, even if a local guess existed', async () => {
    const app = makeMockApp([makeMockFile('Published/notes/foo.md')]);
    const client = makeMockClient({ 'notes/foo.md': SERVER_ROTATED_KEY });
    const settings = makeSettings();
    settings.noteKeys = { 'repo-1': { 'notes/foo.md': STALE_LOCAL_KEY } };
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(settings.noteKeys['repo-1']['notes/foo.md']).toBe(SERVER_ROTATED_KEY);
  });

  test('never writes a key or pubobs-url back into the vault file', async () => {
    const app = makeMockApp([makeMockFile('Published/notes/foo.md')]);
    const client = makeMockClient();
    const settings = makeSettings();
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(app.vault.modify).not.toHaveBeenCalled();
  });
});

describe('SyncManager metadata readiness and per-file isolation', () => {
  const KEY = 'AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE';

  function makeMockFile(path: string) {
    const base = path.slice(path.lastIndexOf('/') + 1);
    const dot = base.lastIndexOf('.');
    // Every existing caller of this helper passes a .md path, so deriving the
    // real extension (rather than the previous hardcoded 'md') is a no-op for
    // them. It matters once data-file tests pass non-.md paths through the
    // same helper: sync.ts's note-phase filter checks f.extension === 'md',
    // and a csv/base file wrongly tagged 'md' would be swept into the note
    // pipeline (and its 4s metadata-readiness wait) instead of being left for
    // the data-file loop.
    const extension = dot >= 0 ? base.slice(dot + 1) : '';
    return { path, extension, basename: base.replace(/\.md$/, '') };
  }

  // Mimics Obsidian's MetadataCache: getFileCache returns null for a file
  // that hasn't been indexed yet, and an 'resolve' event fires once it has —
  // exactly the readiness signal SyncManager waits on for very recently
  // created/modified files.
  function makeMetadataCache(readyPaths: Set<string> = new Set()) {
    const listeners: Array<(file: { path: string }) => void> = [];
    return {
      getFileCache: jest.fn((file: { path: string }) => (readyPaths.has(file.path) ? { frontmatter: {} } : null)),
      getFirstLinkpathDest: jest.fn().mockReturnValue(null),
      on: jest.fn((_event: string, cb: (file: { path: string }) => void) => {
        listeners.push(cb);
        return {};
      }),
      offref: jest.fn(),
      __emitResolve(file: { path: string }) {
        readyPaths.add(file.path);
        for (const cb of listeners) cb(file);
      },
    };
  }

  function makeMockApp(files: unknown[], metadataCache: ReturnType<typeof makeMetadataCache>) {
    // Mirrors real Obsidian: vault.create() immediately updates what
    // getFiles()/getAbstractFileByPath() return within the same run. This
    // matters for the data-file pull — a file the pull phase writes must be
    // visible to the push phase's enumeration moments later in the same
    // syncRepo() call, or it's wrongly treated as a deletion (known via
    // pullSHAs, absent from currentRepoPaths).
    const live = new Map<string, unknown>((files as Array<{ path: string }>).map(f => [f.path, f]));
    return {
      vault: {
        getFiles: jest.fn(() => [...live.values()]),
        getAbstractFileByPath: jest.fn((path: string) => live.get(path) ?? null),
        create: jest.fn((path: string) => {
          const base = path.slice(path.lastIndexOf('/') + 1);
          const dot = base.lastIndexOf('.');
          const extension = dot >= 0 ? base.slice(dot + 1) : '';
          live.set(path, { path, extension, basename: base.replace(/\.md$/, '') });
          return Promise.resolve(undefined);
        }),
        modify: jest.fn().mockResolvedValue(undefined),
        createFolder: jest.fn().mockResolvedValue(undefined),
        read: jest.fn().mockResolvedValue('# Hello'),
      },
      metadataCache,
    };
  }

  function makeMockClient() {
    return {
      listFiles: jest.fn().mockResolvedValue([]),
      listDataFiles: jest.fn().mockResolvedValue({ files: [], skipped: [] }),
      getNoteKey: jest.fn().mockResolvedValue(KEY),
      sync: jest.fn().mockResolvedValue({ commit_sha: 'abc1234567890', note_keys: {} }),
    };
  }

  function makeSettings() {
    return {
      repoMappings: { 'repo-1': { repoName: 'Test', vaultFolder: 'Published', subfolder: '' } },
      pullSHAs: {},
      syncHashes: {},
      noteKeys: {} as Record<string, Record<string, string>>,
      dataFileExtensions: 'base, csv, json, yaml, yml',
      dataFileMaxMB: 5,
    };
  }

  function getNotices(): string[] {
    return (jest.requireMock('obsidian') as { __notices: string[] }).__notices;
  }

  beforeEach(() => {
    (renderNoteToHTML as jest.Mock).mockReset();
    (renderNoteToHTML as jest.Mock).mockResolvedValue({ html: '<p>mock</p>', assets: new Map() });
    getNotices().length = 0;
  });

  test('a brand-new file with no metadata cache yet is retried and synced once Obsidian finishes indexing it', async () => {
    const file = makeMockFile('Published/notes/new.md');
    const metadataCache = makeMetadataCache(); // starts empty — file not yet indexed
    const app = makeMockApp([file], metadataCache);
    const client = makeMockClient();
    const settings = makeSettings();
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    const syncPromise = manager.syncRepo('repo-1');

    // Flush microtasks until SyncManager has registered its 'resolve' listener
    // (i.e. it observed the missing cache and started waiting), then simulate
    // Obsidian finishing indexing the file.
    for (let i = 0; i < 50 && metadataCache.on.mock.calls.length === 0; i++) {
      await Promise.resolve();
    }
    expect(metadataCache.on.mock.calls.length).toBeGreaterThan(0);
    metadataCache.__emitResolve(file);

    await syncPromise;

    expect(client.sync).toHaveBeenCalled();
    const syncFiles = (client.sync as jest.Mock).mock.calls[0][1].files;
    expect(syncFiles).toHaveLength(1);
    expect(syncFiles[0].path).toBe('notes/new.md');
    expect(getNotices().some(n => n.includes('skipped'))).toBe(false);
  });

  test('one file failing to render is skipped with a Notice while the rest of the sync still completes', async () => {
    const goodFile = makeMockFile('Published/notes/good.md');
    const badFile = makeMockFile('Published/notes/bad.md');
    const metadataCache = makeMetadataCache(new Set([goodFile.path, badFile.path]));
    const app = makeMockApp([goodFile, badFile], metadataCache);
    const client = makeMockClient();
    const settings = makeSettings();

    (renderNoteToHTML as jest.Mock).mockImplementation((_app: unknown, _content: string, sourcePath: string) => {
      if (sourcePath === badFile.path) return Promise.reject(new Error('boom'));
      return Promise.resolve({ html: '<p>ok</p>', assets: new Map() });
    });

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await expect(manager.syncRepo('repo-1')).resolves.toEqual([]);

    expect(client.sync).toHaveBeenCalled();
    const syncFiles = (client.sync as jest.Mock).mock.calls[0][1].files;
    expect(syncFiles).toHaveLength(1);
    expect(syncFiles[0].path).toBe('notes/good.md');

    expect(getNotices().some(n => n.includes('bad') && n.includes('skipped') && n.includes('boom'))).toBe(true);
  });

  // The backend returns 403 for two unrelated things: "you haven't configured
  // a git credential yet" (fixed in Settings) and "the git host refused the
  // push" (fixed on the git host — a token that can't write to this repo, a
  // protected branch). Only the first is worth replacing with the Settings
  // hint; doing it for the second hides the remote's quoted explanation, which
  // is the only part that says what to fix.
  async function syncWith403(message: string): Promise<string[]> {
    const file = makeMockFile('Published/notes/a.md');
    const metadataCache = makeMetadataCache(new Set([file.path]));
    const app = makeMockApp([file], metadataCache);
    const client = makeMockClient();
    const err = new Error(message);
    (err as unknown as { status: number }).status = 403;
    (client.sync as jest.Mock).mockRejectedValue(err);

    const manager = new SyncManager(app as any, client as any, makeSettings() as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');
    return getNotices();
  }

  test('a push refused by the git remote shows the remote reason, not the Settings hint', async () => {
    const notices = await syncWith403(
      'the git remote refused the push to main — check that the git credential used for this repo has write access to it. Remote said: User permission denied for writing.',
    );
    expect(notices.some(n => n.includes('User permission denied for writing.'))).toBe(true);
    expect(notices.some(n => n.includes('in Settings before publishing'))).toBe(false);
  });

  test('strict mode with no credential configured still shows the Settings hint', async () => {
    const notices = await syncWith403('configure your git credential for this repo before publishing');
    expect(notices.some(n => n.includes('Settings before publishing'))).toBe(true);
  });

  test('data files under the vault folder are pushed alongside notes', async () => {
    const note = makeMockFile('Published/notes/a.md');
    const csv = makeMockFile('Published/data/table.csv');
    const base = makeMockFile('Published/views/tasks.base');
    const outside = makeMockFile('Elsewhere/other.csv');
    const ignored = makeMockFile('Published/notes.txt');
    const metadataCache = makeMetadataCache(new Set([note.path]));
    const app = makeMockApp([note, csv, base, outside, ignored], metadataCache);
    app.vault.read = jest.fn((f: { path: string }) =>
      Promise.resolve(f.path.endsWith('.md') ? '# Hello' : 'a,b\n1,2\n'));
    const client = makeMockClient();

    const manager = new SyncManager(app as any, client as any, makeSettings() as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    const dataFiles = (client.sync as jest.Mock).mock.calls[0][1].data_files;
    const paths = dataFiles.map((d: { path: string }) => d.path).sort();
    expect(paths).toEqual(['data/table.csv', 'views/tasks.base']);
    const tableEntry = dataFiles.find((d: { path: string }) => d.path === 'data/table.csv');
    expect(tableEntry.content).toBe('a,b\n1,2\n');
  });

  // The deletion trap: a data file that exists in both the vault and the repo
  // must never be reported as deleted just because the note enumeration
  // doesn't see it.
  test('an unchanged data file is never reported as deleted', async () => {
    const csv = makeMockFile('Published/data/table.csv');
    const metadataCache = makeMetadataCache(new Set([csv.path]));
    const app = makeMockApp([csv], metadataCache);
    app.vault.read = jest.fn().mockResolvedValue('a,b\n1,2\n');
    const client = makeMockClient();
    const settings = makeSettings();
    // Simulate a previous sync having recorded this data file.
    settings.syncHashes = { 'repo-1': { 'data/table.csv': 'stale-hash' } } as any;

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    const deletedPaths = (client.sync as jest.Mock).mock.calls[0][1].deleted_paths.map((d: string | { path: string }) => (typeof d === 'string' ? d : d.path));
    expect(deletedPaths).toEqual([]);
  });

  test('a data file removed from the vault is reported as deleted', async () => {
    const metadataCache = makeMetadataCache();
    const app = makeMockApp([], metadataCache);
    const client = makeMockClient();
    const settings = makeSettings();
    settings.syncHashes = { 'repo-1': { 'data/gone.csv': 'h' } } as any;

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    const deletedPaths = (client.sync as jest.Mock).mock.calls[0][1].deleted_paths.map((d: string | { path: string }) => (typeof d === 'string' ? d : d.path));
    expect(deletedPaths).toEqual(['data/gone.csv']);
  });

  // Narrowing or clearing dataFileExtensions means "stop syncing these",
  // never "delete them from the repo" — a settings filter must not be a
  // destructive operation on the user's git repo. Without the fix, these
  // known-but-now-unenumerated paths would fall out of currentRepoPaths and
  // be reported (and removed) as deletions.
  test('clearing the data file extensions setting does not delete previously-synced data files', async () => {
    const note = makeMockFile('Published/notes/a.md');
    const metadataCache = makeMetadataCache(new Set([note.path]));
    const app = makeMockApp([note], metadataCache);
    const client = makeMockClient();
    const settings = makeSettings();
    settings.dataFileExtensions = '';
    settings.syncHashes = { 'repo-1': { 'data/table.csv': 'h', 'notes/a.md': 'h2' } } as any;

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(client.sync).toHaveBeenCalled();
    const deletedPaths = (client.sync as jest.Mock).mock.calls[0][1].deleted_paths.map((d: string | { path: string }) => (typeof d === 'string' ? d : d.path));
    expect(deletedPaths).not.toContain('data/table.csv');
  });

  test('narrowing the data file extensions setting does not delete files whose extension was dropped', async () => {
    const note = makeMockFile('Published/notes/a.md');
    const metadataCache = makeMetadataCache(new Set([note.path]));
    const app = makeMockApp([note], metadataCache);
    const client = makeMockClient();
    const settings = makeSettings();
    settings.dataFileExtensions = 'base';
    settings.syncHashes = { 'repo-1': { 'data/table.csv': 'h', 'notes/a.md': 'h2' } } as any;

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(client.sync).toHaveBeenCalled();
    const deletedPaths = (client.sync as jest.Mock).mock.calls[0][1].deleted_paths.map((d: string | { path: string }) => (typeof d === 'string' ? d : d.path));
    expect(deletedPaths).not.toContain('data/table.csv');
  });

  test('an oversized data file is skipped with a Notice naming it', async () => {
    const csv = makeMockFile('Published/data/huge.csv');
    const metadataCache = makeMetadataCache(new Set([csv.path]));
    const app = makeMockApp([csv], metadataCache);
    app.vault.read = jest.fn().mockResolvedValue('x'.repeat(2 * 1024 * 1024));
    const client = makeMockClient();
    const settings = makeSettings();
    settings.dataFileMaxMB = 1;

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(getNotices().some(n => n.includes('huge.csv') && n.includes('too large'))).toBe(true);
    // The oversized file was the only candidate, so there is nothing left to
    // send and the sync request is never made.
    expect(client.sync).not.toHaveBeenCalled();
  });

  test('no data file types configured means notes-only behavior', async () => {
    const note = makeMockFile('Published/notes/a.md');
    const csv = makeMockFile('Published/data/table.csv');
    const metadataCache = makeMetadataCache(new Set([note.path]));
    const app = makeMockApp([note, csv], metadataCache);
    const client = makeMockClient();
    const settings = makeSettings();
    settings.dataFileExtensions = '';

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect((client.sync as jest.Mock).mock.calls[0][1].data_files).toEqual([]);
  });

  test('a data file in the repo is written into the mapped vault folder', async () => {
    const metadataCache = makeMetadataCache();
    const app = makeMockApp([], metadataCache);
    const client = makeMockClient();
    (client.listDataFiles as jest.Mock).mockResolvedValue({
      files: [{ path: 'data/table.csv', content: 'a,b\n1,2\n', sha: 'sha1', size: 8 }],
      skipped: [],
    });
    const settings = makeSettings();

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(app.vault.create).toHaveBeenCalledWith('Published/data/table.csv', 'a,b\n1,2\n');
    // The pulled file is then re-pushed in the same sync (its syncHashes entry
    // is unset), and the accepted push records the git blob SHA of the bytes
    // it uploaded — what a real server would list for them, unlike 'sha1'.
    const pushed = (client.sync as jest.Mock).mock.calls[0][1].data_files[0];
    expect(pushed.path).toBe('data/table.csv');
    expect(settings.pullSHAs['repo-1']['data/table.csv']).toBe(await gitBlobSha(pushed.content));
  });


  // Regression for a reviewed gap: makeMockFile returns a plain object, and
  // the mocked TFile is `class {}`, so an `existing` sourced from makeMockFile
  // is never `instanceof TFile`. That silently sent this scenario down the
  // *create* branch instead of the intended *modify-with-protection* branch —
  // the assertion below passed only because modify is never called at all
  // either way. Using a real TFileMock instance for `existing` makes the
  // `instanceof TFile` check true, so the hash-comparison branch this test is
  // actually named for gets exercised.
  test('a data file with unpushed local edits is not overwritten by the pull', async () => {
    const TFileMock = (jest.requireMock('obsidian') as any).TFile;
    const csv = makeMockFile('Published/data/table.csv');
    const existingInstance = new TFileMock();
    const metadataCache = makeMetadataCache(new Set([csv.path]));
    const app = makeMockApp([csv], metadataCache);
    app.vault.getAbstractFileByPath = jest.fn((p: string) => (p === csv.path ? existingInstance : null));
    app.vault.read = jest.fn().mockResolvedValue('locally,edited\n');
    const client = makeMockClient();
    (client.listDataFiles as jest.Mock).mockResolvedValue({
      files: [{ path: 'data/table.csv', content: 'from,repo\n', sha: 'sha2', size: 10 }],
      skipped: [],
    });
    const settings = makeSettings();
    // Last synced content hashed to something else — i.e. local edits exist.
    settings.syncHashes = { 'repo-1': { 'data/table.csv': 'different-hash' } } as any;

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(app.vault.modify).not.toHaveBeenCalled();
  });

  // Positive counterpart: when the local file's hash DOES match what was last
  // synced (no local edits), the pull must actually apply the server content.
  test('a data file with no unpushed local edits is overwritten by the pull', async () => {
    const TFileMock = (jest.requireMock('obsidian') as any).TFile;
    const csv = makeMockFile('Published/data/table.csv');
    const existingInstance = new TFileMock();
    const metadataCache = makeMetadataCache(new Set([csv.path]));
    const app = makeMockApp([csv], metadataCache);
    app.vault.getAbstractFileByPath = jest.fn((p: string) => (p === csv.path ? existingInstance : null));
    const localContent = 'a,b\n1,2\n';
    app.vault.read = jest.fn().mockResolvedValue(localContent);
    const client = makeMockClient();
    (client.listDataFiles as jest.Mock).mockResolvedValue({
      files: [{ path: 'data/table.csv', content: 'from,repo\n', sha: 'sha2', size: 10 }],
      skipped: [],
    });
    const settings = makeSettings();
    // Matches fnv1a(localContent) exactly — i.e. no edits since the last sync.
    settings.syncHashes = { 'repo-1': { 'data/table.csv': fnv1aForTest(localContent) } } as any;

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(app.vault.modify).toHaveBeenCalledWith(existingInstance, 'from,repo\n');
    expect(settings.pullSHAs['repo-1']['data/table.csv']).toBe('sha2');
  });

  test('files the server skipped are reported to the user', async () => {
    const metadataCache = makeMetadataCache();
    const app = makeMockApp([], metadataCache);
    const client = makeMockClient();
    (client.listDataFiles as jest.Mock).mockResolvedValue({
      files: [],
      skipped: [{ path: 'data/huge.csv', size: 60000000, reason: 'too_large' }],
    });

    const manager = new SyncManager(app as any, client as any, makeSettings() as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(getNotices().some(n => n.includes('data/huge.csv'))).toBe(true);
  });

  // Regression for a reviewed gap: the note pull has a branch for "no local
  // file exists, but this vault previously pushed or pulled this path" that
  // treats it as a pending deletion instead of resurrecting it. The
  // originally-shipped data-file pull omitted that branch entirely, so a data
  // file deleted from the vault got silently re-created on the very next
  // sync — and because the push phase then re-enumerates that re-created
  // file into currentRepoPaths, the deletion could never reach the repo.
  test('a data file deleted locally is not resurrected by the pull, and its deletion propagates', async () => {
    const metadataCache = makeMetadataCache();
    const app = makeMockApp([], metadataCache); // no local files — deleted from vault
    const client = makeMockClient();
    (client.listDataFiles as jest.Mock).mockResolvedValue({
      files: [{ path: 'data/table.csv', content: 'from,repo\n', sha: 'sha3', size: 10 }],
      skipped: [],
    });
    const settings = makeSettings(); // dataFileExtensions includes 'csv' by default
    // The repo still holds exactly what this vault last pushed, so the local
    // deletion is a real pending deletion (not delete-vs-modify).
    settings.syncHashes = { 'repo-1': { 'data/table.csv': fnv1aForTest('from,repo\n') } } as any;

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(app.vault.create).not.toHaveBeenCalled();
    expect(client.sync).toHaveBeenCalled();
    const deletedPaths = (client.sync as jest.Mock).mock.calls[0][1].deleted_paths.map((d: string | { path: string }) => (typeof d === 'string' ? d : d.path));
    expect(deletedPaths).toContain('data/table.csv');
  });

  // An older backend has no /data-files route. That must degrade to
  // notes-only syncing, not break the sync.
  //
  // Two shapes of 404 are exercised because they take different paths through
  // BackendClient.request(): a JSON error body (a PubObs backend that has the
  // route but 404s the repo) and a plain-text body. The plain-text one is what
  // an OLD backend actually produces — no route means the request falls
  // through to the static file server and comes back as "404 page not found",
  // which is not JSON. That lands in request()'s non-JSON branch, and until
  // that branch attached `.status` the guard in sync.ts could never fire.
  // Testing only the JSON shape (as this test originally did) gave false
  // confidence in a code path that never ran in the situation it was written
  // for. This deploys in two independent halves — backend via the VPS updater,
  // plugin via a BRAT release — so plugin-newer-than-backend is a real window.
  async function syncWithFailingDataFiles(err: Error): Promise<{ notices: string[]; client: any }> {
    const note = makeMockFile('Published/notes/a.md');
    const metadataCache = makeMetadataCache(new Set([note.path]));
    const app = makeMockApp([note], metadataCache);
    const client = makeMockClient();
    (client.listDataFiles as jest.Mock).mockRejectedValue(err);

    const manager = new SyncManager(app as any, client as any, makeSettings() as any, jest.fn().mockResolvedValue(undefined));
    await expect(manager.syncRepo('repo-1')).resolves.toBeDefined();
    return { notices: getNotices(), client };
  }

  test('a backend without the data-files endpoint still syncs notes (JSON 404)', async () => {
    const err = new Error('HTTP 404');
    (err as unknown as { status: number }).status = 404;
    const { notices, client } = await syncWithFailingDataFiles(err);

    expect(client.sync).toHaveBeenCalled();
    expect((client.sync as jest.Mock).mock.calls[0][1].files).toHaveLength(1);
    expect(notices.some(n => n.includes('data files not synced'))).toBe(false);
  });

  // Produces the error object the REAL BackendClient.request() throws for a
  // plain-text response, by driving the real client against a mocked
  // requestUrl. Deliberately not hand-rolled: hand-writing `.status` onto the
  // error is exactly what made the original version of this test pass against
  // a client that never set it, and so certified a guard that could not fire.
  async function realNonJsonError(status: number, text: string): Promise<Error> {
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const obs = jest.requireMock('obsidian') as any;
    obs.__requestUrlMock.mockReset();
    obs.__requestUrlMock.mockResolvedValue({
      status,
      get json(): unknown { throw new SyntaxError('Unexpected token'); },
      headers: {},
      text,
      arrayBuffer: new ArrayBuffer(0),
    });
    const clientSettings = {
      backendUrl: 'http://localhost:8080',
      accessToken: 'tok',
      refreshToken: 'ref',
      tokenExpiresAt: Math.floor(Date.now() / 1000) + 3600,
    };
    const real = new BackendClient(clientSettings as any, jest.fn().mockResolvedValue(undefined));
    const err = await real.listDataFiles('repo-1', ['csv'], 1024).then(
      () => { throw new Error('expected listDataFiles to reject on a non-JSON response'); },
      (e: unknown) => e as Error,
    );
    expect(err).toBeInstanceOf(Error);
    return err;
  }

  test('a backend without the data-files endpoint still syncs notes (plain-text 404 from the static file server)', async () => {
    // What an old backend really returns: no route, so the request falls
    // through to the static file server and comes back as plain text.
    const err = await realNonJsonError(404, '404 page not found');
    const { notices, client } = await syncWithFailingDataFiles(err);

    // Notes still sync…
    expect(client.sync).toHaveBeenCalled();
    expect((client.sync as jest.Mock).mock.calls[0][1].files).toHaveLength(1);
    // …and the user is not told their server is down when it is merely older
    // than the plugin.
    expect(notices.some(n => n.includes('data files not synced'))).toBe(false);
    expect(notices.some(n => n.includes('non-JSON response'))).toBe(false);
    expect(notices.some(n => n.includes('backend being down'))).toBe(false);
  });

  // A non-JSON failure that is NOT a 404 is a genuine problem (proxy rejection,
  // gateway timeout, backend actually down) and must still be reported —
  // attaching `.status` must not turn the guard into a blanket silencer.
  test('a non-JSON non-404 data-file failure is still reported', async () => {
    const err = await realNonJsonError(502, '<html>502 Bad Gateway</html>');
    const { notices } = await syncWithFailingDataFiles(err);

    expect(notices.some(n => n.includes('data files not synced'))).toBe(true);
  });

  // The server enforces its own 25 MB ceiling regardless of dataFileMaxMB (the
  // setting's description even says so, which invites setting it higher), and
  // reports what it dropped in skipped_paths. Recording the hash of a file that
  // never reached git makes every later sync see it as unchanged: it is never
  // sent again and never mentioned again, so the user believes it is in the
  // repo when it permanently is not.
  test('a hash is not recorded for a data file the server skipped', async () => {
    const csv = makeMockFile('Published/data/huge.csv');
    const metadataCache = makeMetadataCache(new Set([csv.path]));
    const app = makeMockApp([csv], metadataCache);
    app.vault.read = jest.fn().mockResolvedValue('a,b\n1,2\n');
    const client = makeMockClient();
    (client.sync as jest.Mock).mockResolvedValue({
      commit_sha: 'abc1234567890',
      note_keys: {},
      skipped_paths: [{ path: 'data/huge.csv', size: 30000000, reason: 'too_large' }],
    });
    const settings = makeSettings();
    settings.dataFileMaxMB = 50; // above the server's ceiling — the invited mistake

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect((settings.syncHashes as any)['repo-1']['data/huge.csv']).toBeUndefined();
    expect(Object.keys((settings.syncHashes as any)['repo-1'])).not.toContain('data/huge.csv');
  });

  // Same rule when the path DID sync before: roll back to the hash of what the
  // repo actually holds, not the content that was just rejected — otherwise a
  // revert to the last-pushed content would look like a change.
  test('a previously-synced hash is retained, not overwritten, when the server skips the path', async () => {
    const csv = makeMockFile('Published/data/table.csv');
    const metadataCache = makeMetadataCache(new Set([csv.path]));
    const app = makeMockApp([csv], metadataCache);
    app.vault.read = jest.fn().mockResolvedValue('new,content\n');
    const client = makeMockClient();
    (client.sync as jest.Mock).mockResolvedValue({
      commit_sha: 'abc1234567890',
      note_keys: {},
      skipped_paths: [{ path: 'data/table.csv', size: 30000000, reason: 'too_large' }],
    });
    const settings = makeSettings();
    settings.syncHashes = { 'repo-1': { 'data/table.csv': 'previously-pushed' } } as any;

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect((settings.syncHashes as any)['repo-1']['data/table.csv']).toBe('previously-pushed');
  });

  // The point of the rollback: the very next sync must actually retry the file
  // rather than counting it as unchanged. Two syncs, same content, same
  // settings object — the second must still send it.
  test('a server-skipped data file is re-sent on the next sync', async () => {
    const csv = makeMockFile('Published/data/huge.csv');
    const metadataCache = makeMetadataCache(new Set([csv.path]));
    const app = makeMockApp([csv], metadataCache);
    app.vault.read = jest.fn().mockResolvedValue('a,b\n1,2\n');
    const client = makeMockClient();
    (client.sync as jest.Mock).mockResolvedValue({
      commit_sha: 'abc1234567890',
      note_keys: {},
      skipped_paths: [{ path: 'data/huge.csv', size: 30000000, reason: 'too_large' }],
    });
    const settings = makeSettings();

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');
    await manager.syncRepo('repo-1');

    expect((client.sync as jest.Mock).mock.calls).toHaveLength(2);
    const secondDataFiles = (client.sync as jest.Mock).mock.calls[1][1].data_files;
    expect(secondDataFiles.map((d: { path: string }) => d.path)).toContain('data/huge.csv');
  });

  // The rollback must not disturb paths the server accepted.
  test('hashes for accepted paths are still recorded when another path is skipped', async () => {
    const ok = makeMockFile('Published/data/ok.csv');
    const huge = makeMockFile('Published/data/huge.csv');
    const metadataCache = makeMetadataCache(new Set([ok.path, huge.path]));
    const app = makeMockApp([ok, huge], metadataCache);
    app.vault.read = jest.fn().mockResolvedValue('a,b\n1,2\n');
    const client = makeMockClient();
    (client.sync as jest.Mock).mockResolvedValue({
      commit_sha: 'abc1234567890',
      note_keys: {},
      skipped_paths: [{ path: 'data/huge.csv', size: 30000000, reason: 'too_large' }],
    });
    const settings = makeSettings();

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(Object.keys((settings.syncHashes as any)['repo-1'])).toContain('data/ok.csv');
    expect(Object.keys((settings.syncHashes as any)['repo-1'])).not.toContain('data/huge.csv');
  });

  // The backend 400s an empty ext list, so this guard is load-bearing, not
  // cosmetic — assert it directly rather than resting on code reading alone.
  test('listDataFiles is not called when no data file extensions are configured', async () => {
    const metadataCache = makeMetadataCache();
    const app = makeMockApp([], metadataCache);
    const client = makeMockClient();
    const settings = makeSettings();
    settings.dataFileExtensions = '';

    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    expect(client.listDataFiles).not.toHaveBeenCalled();
  });
});

describe('SyncManager versioned sync (base_ver, conflicts)', () => {
  const KEY = 'AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE';

  // A vault whose files are a path → content map, with Obsidian's
  // create/modify reflected in later reads and enumeration.
  function makeVault(initial: Record<string, string>) {
    const TFileMock = (jest.requireMock('obsidian') as any).TFile;
    const contents = new Map(Object.entries(initial));
    const fileFor = (path: string) => {
      const f = new TFileMock();
      const base = path.slice(path.lastIndexOf('/') + 1);
      const dot = base.lastIndexOf('.');
      Object.assign(f, { path, extension: dot >= 0 ? base.slice(dot + 1) : '', basename: base.replace(/\.[^.]*$/, '') });
      return f;
    };
    return {
      contents,
      app: {
        vault: {
          getFiles: jest.fn(() => [...contents.keys()].map(fileFor)),
          getAbstractFileByPath: jest.fn((p: string) => (contents.has(p) ? fileFor(p) : null)),
          create: jest.fn(async (p: string, c: string) => { contents.set(p, c); }),
          modify: jest.fn(async (f: { path: string }, c: string) => { contents.set(f.path, c); }),
          createFolder: jest.fn().mockResolvedValue(undefined),
          read: jest.fn(async (f: { path: string }) => contents.get(f.path) ?? ''),
        },
        metadataCache: {
          getFileCache: jest.fn().mockReturnValue({ frontmatter: {} }),
          getFirstLinkpathDest: jest.fn().mockReturnValue(null),
        },
      },
    };
  }

  function makeClient(remote: Array<{ path: string; content: string; sha: string }> = []) {
    return {
      listFiles: jest.fn().mockResolvedValue(remote),
      listDataFiles: jest.fn().mockResolvedValue({ files: [], skipped: [] }),
      getNoteKey: jest.fn().mockResolvedValue(KEY),
      sync: jest.fn().mockResolvedValue({ commit_sha: '7', seq: 7, note_keys: {} }),
    };
  }

  function makeSettings(pullSHAs: Record<string, string> = {}, syncHashes: Record<string, string> = {}) {
    return {
      repoMappings: { 'repo-1': { repoName: 'Blog', vaultFolder: 'Published', subfolder: '', contentBackend: 'native' } },
      pullSHAs: { 'repo-1': { ...pullSHAs } } as Record<string, Record<string, string>>,
      syncHashes: { 'repo-1': { ...syncHashes } } as Record<string, Record<string, string>>,
      noteKeys: { 'repo-1': {} } as Record<string, Record<string, string>>,
      dataFileExtensions: 'csv',
      dataFileMaxMB: 5,
    };
  }

  function notices(): string[] {
    return (jest.requireMock('obsidian') as { __notices: string[] }).__notices;
  }

  function payloadOf(client: { sync: jest.Mock }, call = 0) {
    return client.sync.mock.calls[call][1];
  }

  beforeEach(() => {
    (renderNoteToHTML as jest.Mock).mockReset();
    (renderNoteToHTML as jest.Mock).mockResolvedValue({ html: '<p>mock</p>', assets: new Map() });
    notices().length = 0;
  });

  function guardFor(settings: ReturnType<typeof makeSettings>) {
    const markers: Record<string, string> = {};
    const fs = {
      list: async () => ({ files: [], folders: [] }),
      exists: async () => true,
      read: async (p: string) => markers[p],
      write: async (p: string, d: string) => { markers[p] = d; },
      remove: async (p: string) => { delete markers[p]; },
    };
    return new FolderGuard(fs, settings as any, async () => {}, async () => {}, () => {});
  }

  // Restores `old` into the note; `newest` is what the history window lists first.
  async function restore(contents: Map<string, string>, settings: any, old: string, newest: string) {
    await restoreVersion({
      settings, repoId: 'repo-1', repoPath: 'notes/a.md',
      saveSettings: async () => {},
      read: async () => contents.get('Published/notes/a.md')!,
      write: async text => { contents.set('Published/notes/a.md', text); },
      confirm: async () => false,
      newest: async () => newest,
    }, old);
  }

  test.each([
    ['the server has not moved', '# v2', '# v2', '# v2', '# v1'],
    ['a colleague published a newer version', '# v2', '# v3', '# v2', '# v2'],
    ['the last push failed after a pull', '# v2', '# v2', '# v1', '# v1'],
  ])('a restored version is pushed, not pulled over: %s', async (_name, local, newest, lastPushed, old) => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': local });
    const newestSha = await gitBlobSha(newest);
    const client = makeClient([{ path: 'notes/a.md', content: newest, sha: newestSha }]);
    const settings = makeSettings({ 'notes/a.md': await gitBlobSha(local) }, { 'notes/a.md': fnv1aForTest(lastPushed) });
    await restore(contents, settings, old, newest);
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect([...contents.keys()]).toEqual(['Published/notes/a.md']);
    expect(contents.get('Published/notes/a.md')).toBe(old);
    expect(payloadOf(client).files[0]).toMatchObject({ path: 'notes/a.md', base_ver: newestSha });
    expect(payloadOf(client).files[0].md_content).toContain(old);
  });

  test('the folder cannot be unlinked or relinked while its sync is running', async () => {
    const { app } = makeVault({ 'Published/notes/a.md': '# New' });
    const client = makeClient();
    const settings = makeSettings();
    const guard = guardFor(settings);
    const during: unknown[] = [];
    client.sync.mockImplementation(async () => {
      during.push(await guard.claim('repo-1', 'Empty'));
      during.push(await guard.release('repo-1').then(() => 'released', (e: Error) => e.message));
      return { commit_sha: 'abc1234', note_keys: {} };
    });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined), guard);

    await manager.syncRepo('repo-1');

    const busy = 'A sync of this project is running; try again when it finishes.';
    expect(during).toEqual([{ ok: false, reason: busy }, busy]);
    expect(settings.repoMappings['repo-1'].vaultFolder).toBe('Published');
    expect(guard.isBusy('repo-1')).toBe(false);
    expect((await guard.claim('repo-1', 'Empty')).ok).toBe(true);
  });

  test('unlink then link an empty folder deletes nothing on the server', async () => {
    const { app } = makeVault({});
    const client = makeClient();
    const settings = makeSettings({ 'notes/a.md': 'sha-a' }, { 'notes/a.md': 'h' });
    const guard = guardFor(settings);
    await guard.release('repo-1');
    await guard.claim('repo-1', 'Empty');
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(client.sync).not.toHaveBeenCalled();
  });

  test('relinking the same files deletes nothing and makes no conflict copy', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Same' });
    const sha = await gitBlobSha('# Same');
    const client = makeClient([{ path: 'notes/a.md', content: '# Same', sha }]);
    const settings = makeSettings({ 'notes/a.md': sha }, { 'notes/a.md': fnv1aForTest('# Same') });
    const guard = guardFor(settings);
    await guard.release('repo-1');
    await guard.claim('repo-1', 'Published');
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect([...contents.keys()]).toEqual(['Published/notes/a.md']);
    for (const call of client.sync.mock.calls) expect(call[1].deleted_paths).toEqual([]);
  });

  test('sends versioned:true with base_ver per file, data file and deletion', async () => {
    const { app } = makeVault({ 'Published/notes/new.md': '# New', 'Published/notes/changed.md': '# Changed', 'Published/d.csv': 'a,b' });
    const client = makeClient([{ path: 'notes/changed.md', content: '# Server', sha: 'sha-changed' }]);
    client.listDataFiles.mockResolvedValue({ files: [{ path: 'd.csv', content: 'server', sha: 'sha-csv', size: 6 }], skipped: [] });
    const settings = makeSettings(
      { 'notes/changed.md': 'sha-changed', 'd.csv': 'sha-csv', 'notes/gone.md': 'sha-gone' },
      { 'notes/changed.md': 'stale', 'd.csv': 'stale', 'notes/gone.md': 'h' },
    );
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    const p = payloadOf(client);
    expect(p.versioned).toBe(true);
    const vers = Object.fromEntries(p.files.map((f: { path: string; base_ver: string }) => [f.path, f.base_ver]));
    expect(vers).toEqual({ 'notes/new.md': '', 'notes/changed.md': 'sha-changed' });
    expect(p.data_files).toEqual([{ path: 'd.csv', content: 'a,b', base_ver: 'sha-csv' }]);
    expect(p.deleted_paths).toEqual([{ path: 'notes/gone.md', base_ver: 'sha-gone' }]);
    for (const a of p.assets) expect('base_ver' in a).toBe(false);
  });

  test('a successful push records the git blob SHA of the uploaded bytes as the next base_ver', async () => {
    const { app } = makeVault({ 'Published/notes/new.md': '# New', 'Published/d.csv': 'a,b' });
    const client = makeClient();
    const settings = makeSettings({ 'notes/gone.md': 'sha-gone' }, { 'notes/gone.md': 'h' });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    const sent = payloadOf(client).files[0].md_content;
    expect(settings.pullSHAs['repo-1']['notes/new.md']).toBe(await gitBlobSha(sent));
    expect(settings.pullSHAs['repo-1']['d.csv']).toBe(await gitBlobSha('a,b'));
    expect(settings.pullSHAs['repo-1']['notes/gone.md']).toBeUndefined();
    expect(notices().some(n => n.includes('version 7'))).toBe(true);

    // The next sync sees nothing to pull or push for these paths.
    client.listFiles.mockResolvedValue([{ path: 'notes/new.md', content: sent, sha: await gitBlobSha(sent) }]);
    client.sync.mockClear();
    await manager.syncRepo('repo-1');
    expect(app.vault.modify).not.toHaveBeenCalled();
    expect(client.sync).not.toHaveBeenCalled();
  });

  test('a server-skipped data file does not get a new base_ver', async () => {
    const { app } = makeVault({ 'Published/d.csv': 'a,b' });
    const client = makeClient();
    client.sync.mockResolvedValue({ commit_sha: '7', seq: 7, note_keys: {}, skipped_paths: [{ path: 'd.csv', size: 1, reason: 'too_large' }] });
    client.listDataFiles.mockResolvedValue({ files: [{ path: 'd.csv', content: 'old', sha: 'sha-old', size: 3 }], skipped: [] });
    const settings = makeSettings({ 'd.csv': 'sha-old' }, { 'd.csv': 'stale' });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(settings.pullSHAs['repo-1']['d.csv']).toBe('sha-old');
  });

  async function failedSync(err: Error) {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Mine', 'Published/d.csv': 'x' });
    const client = makeClient([{ path: 'notes/a.md', content: '# Server', sha: 'sha-a' }]);
    client.sync.mockRejectedValue(err);
    const settings = makeSettings(
      { 'notes/a.md': 'sha-a', 'notes/gone.md': 'sha-gone' },
      { 'notes/a.md': 'stale', 'notes/gone.md': 'h' },
    );
    settings.noteKeys['repo-1'] = { 'notes/a.md': KEY, 'notes/gone.md': KEY };
    const before = JSON.parse(JSON.stringify({ p: settings.pullSHAs, s: settings.syncHashes, k: settings.noteKeys }));
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    return { client, settings, before, contents };
  }

  test('409: nothing is recorded as synced, one Notice lists the paths, no retry, local files untouched', async () => {
    const err = Object.assign(new Error('conflict'), { status: 409, body: { error: 'conflict', paths: ['notes/a.md', 'notes/gone.md'] } });
    const { client, settings, before, contents } = await failedSync(err);

    expect(client.sync).toHaveBeenCalledTimes(1);
    expect({ p: settings.pullSHAs, s: settings.syncHashes, k: settings.noteKeys }).toEqual(before);
    const conflictNotices = notices().filter(n => n.includes('newer changes'));
    expect(conflictNotices).toHaveLength(1);
    expect(conflictNotices[0]).toContain('notes/a.md');
    expect(conflictNotices[0]).toContain('notes/gone.md');
    expect(notices().some(n => n.includes('sync failed'))).toBe(false);
    expect(contents.get('Published/notes/a.md')).toBe('# Mine');
  });

  test('503 while migrating: migration Notice, no state change', async () => {
    const err = Object.assign(new Error('repo is migrating'), { status: 503, body: { error: 'repo is migrating' } });
    const { client, settings, before } = await failedSync(err);

    expect(client.sync).toHaveBeenCalledTimes(1);
    expect({ p: settings.pullSHAs, s: settings.syncHashes, k: settings.noteKeys }).toEqual(before);
    expect(notices()).toContain('Pentaflake: this repository is being migrated; try again in a few minutes.');
  });

  test('a native repo never gets the git credential hint', async () => {
    const err = Object.assign(new Error('configure your git credential for this repo'), { status: 403 });
    await failedSync(err);
    expect(notices().some(n => n.includes('Settings before publishing'))).toBe(false);
    expect(notices().some(n => n.includes('sync failed'))).toBe(true);
  });

  // Upgrade path: plugins before 0.4.0 never recorded the ver of their own
  // pushes, so a note edited again since its last push still remembers the
  // ver it last *pulled*. When the server holds exactly what this vault last
  // pushed, that server ver is the right base — no conflict.
  test('adopts the server ver when the server holds exactly what this vault last pushed', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Pushed' });
    const client = makeClient();
    const settings = makeSettings();
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1'); // records syncHashes for '# Pushed'

    settings.pullSHAs['repo-1']['notes/a.md'] = 'stale-pull-sha';
    contents.set('Published/notes/a.md', '# Edited again');
    client.listFiles.mockResolvedValue([{ path: 'notes/a.md', content: '# Pushed', sha: 'server-sha' }]);
    client.sync.mockClear();
    await manager.syncRepo('repo-1');

    expect(app.vault.modify).not.toHaveBeenCalled();
    expect(contents.get('Published/notes/a.md')).toBe('# Edited again');
    expect(payloadOf(client).files[0].base_ver).toBe('server-sha');
  });

  test('same for a locally deleted file: the deletion carries the server ver', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Pushed' });
    const client = makeClient();
    const settings = makeSettings();
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));
    await manager.syncRepo('repo-1');

    settings.pullSHAs['repo-1']['notes/a.md'] = 'stale-pull-sha';
    contents.delete('Published/notes/a.md');
    client.listFiles.mockResolvedValue([{ path: 'notes/a.md', content: '# Pushed', sha: 'server-sha' }]);
    client.sync.mockClear();
    await manager.syncRepo('repo-1');

    expect(app.vault.create).not.toHaveBeenCalled();
    expect(payloadOf(client).deleted_paths).toEqual([{ path: 'notes/a.md', base_ver: 'server-sha' }]);
  });

  // A local file whose bytes are exactly the ver this vault last pulled has
  // no local edits, whatever syncHashes says (e.g. a pull whose follow-up
  // push hit a 409), so a newer server version is pulled over it.
  test('pulls over a local file that still equals the last pulled version', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# v2' });
    const client = makeClient([{ path: 'notes/a.md', content: '# v3', sha: 'v3' }]);
    const settings = makeSettings({ 'notes/a.md': await gitBlobSha('# v2') }, { 'notes/a.md': 'hash-of-v1' });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(contents.get('Published/notes/a.md')).toBe('# v3');
    // Re-pushed in the same sync, so the recorded ver is that of the bytes uploaded.
    expect(payloadOf(client).files[0].base_ver).toBe('v3');
    expect(settings.pullSHAs['repo-1']['notes/a.md']).toBe(await gitBlobSha('# v3'));
  });

  // ── Conflict resolution in the pull phase ───────────────────────────────
  // Both changed: local has unpushed edits AND the server moved past the
  // remembered ver. The server version is saved next to the note as a
  // .pubobs-conflict file (never synced), the local file is untouched, and
  // the server ver becomes the base, so the local version is published by
  // this same sync instead of being refused on every sync.
  test('both changed: server version saved as a conflict copy, base adopted, local version pushed', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Mine' });
    const client = makeClient([{ path: 'notes/a.md', content: '# Theirs', sha: 'theirs00abcdef' }]);
    const settings = makeSettings({ 'notes/a.md': 'base' }, { 'notes/a.md': fnv1aForTest('# Base') });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(contents.get('Published/notes/a.md')).toBe('# Mine');
    expect(contents.get('Published/notes/a.md.server-theirs0.pubobs-conflict')).toBe('# Theirs');
    const p = payloadOf(client);
    expect(p.files.map((f: { path: string }) => f.path)).toEqual(['notes/a.md']);
    expect(p.files[0].base_ver).toBe('theirs00abcdef');
    expect(p.data_files).toEqual([]);
    expect(p.deleted_paths).toEqual([]);
    const conflictNotices = notices().filter(n => n.includes('pubobs-conflict'));
    expect(conflictNotices).toHaveLength(1);
    expect(conflictNotices[0]).toContain('notes/a.md');
  });

  test('both changed applies to data files too', async () => {
    const { app, contents } = makeVault({ 'Published/d.csv': 'mine' });
    const client = makeClient();
    client.listDataFiles.mockResolvedValue({ files: [{ path: 'd.csv', content: 'theirs', sha: 'feedbeef99', size: 6 }], skipped: [] });
    const settings = makeSettings({ 'd.csv': 'base' }, { 'd.csv': fnv1aForTest('base content') });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(contents.get('Published/d.csv')).toBe('mine');
    expect(contents.get('Published/d.csv.server-feedbee.pubobs-conflict')).toBe('theirs');
    expect(payloadOf(client).data_files).toEqual([{ path: 'd.csv', content: 'mine', base_ver: 'feedbeef99' }]);
  });

  test('a conflict copy is never synced, whatever the data file setting says', async () => {
    const { app } = makeVault({
      'Published/notes/a.md': '# Mine',
      'Published/notes/a.md.server-abcdef0.pubobs-conflict': '# Theirs',
    });
    const client = makeClient();
    const settings = makeSettings();
    settings.dataFileExtensions = 'csv, pubobs-conflict, .pubobs-conflict';
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    const p = payloadOf(client);
    const all = [...p.files, ...p.data_files, ...p.assets, ...p.deleted_paths].map((x: { path: string }) => x.path);
    expect(all.some(x => x.includes('pubobs-conflict'))).toBe(false);
  });

  test('the same conflict seen twice writes one copy and never overwrites an existing one', async () => {
    const { app, contents } = makeVault({
      'Published/notes/a.md': '# Mine',
      'Published/notes/a.md.server-theirs0.pubobs-conflict': '# copy the user already edited',
    });
    const client = makeClient([{ path: 'notes/a.md', content: '# Theirs', sha: 'theirs00abcdef' }]);
    client.sync.mockRejectedValue(Object.assign(new Error('boom'), { status: 500 }));
    const settings = makeSettings({ 'notes/a.md': 'base' }, { 'notes/a.md': fnv1aForTest('# Base') });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');
    await manager.syncRepo('repo-1');

    expect(contents.get('Published/notes/a.md.server-theirs0.pubobs-conflict')).toBe('# copy the user already edited');
    expect(app.vault.create).not.toHaveBeenCalled();
    expect(app.vault.modify).not.toHaveBeenCalled();
    expect(notices().filter(n => n.includes('pubobs-conflict'))).toHaveLength(1);
    // Both attempts pushed against the adopted server ver.
    expect(client.sync.mock.calls.map(c => c[1].files[0].base_ver)).toEqual(['theirs00abcdef', 'theirs00abcdef']);
  });

  test('the conflict Notice lists at most five notes', async () => {
    const vault: Record<string, string> = {};
    const remote: Array<{ path: string; content: string; sha: string }> = [];
    const pull: Record<string, string> = {};
    const hashes: Record<string, string> = {};
    for (let i = 1; i <= 7; i++) {
      vault[`Published/n${i}.md`] = `# mine ${i}`;
      remote.push({ path: `n${i}.md`, content: `# theirs ${i}`, sha: `sha${i}xxxxxxx` });
      pull[`n${i}.md`] = 'base';
      hashes[`n${i}.md`] = fnv1aForTest('# base');
    }
    const { app } = makeVault(vault);
    const client = makeClient(remote);
    const manager = new SyncManager(app as any, client as any, makeSettings(pull, hashes) as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    const conflictNotices = notices().filter(n => n.includes('pubobs-conflict'));
    expect(conflictNotices).toHaveLength(1);
    expect(conflictNotices[0]).toContain('n5.md');
    expect(conflictNotices[0]).not.toContain('n6.md');
    expect(conflictNotices[0]).toContain('and 2 more');
  });

  // A 409 can still happen when the server changes between this sync's pull
  // and its push. Nothing is recorded; the NEXT sync's pull sees the newer
  // server ver, resolves it as "both changed", and its push succeeds.
  test('a race 409 is resolved by the next sync, which pushes against the adopted base', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Mine' });
    const client = makeClient([{ path: 'notes/a.md', content: '# Base', sha: 'base' }]);
    client.sync.mockRejectedValueOnce(Object.assign(new Error('conflict'), {
      status: 409, body: { error: 'conflict', paths: ['notes/a.md'] },
    }));
    const settings = makeSettings({ 'notes/a.md': 'base' }, { 'notes/a.md': fnv1aForTest('# Base') });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');
    expect(payloadOf(client, 0).files[0].base_ver).toBe('base');
    expect(settings.pullSHAs['repo-1']['notes/a.md']).toBe('base');

    // Meanwhile another writer's version landed.
    client.listFiles.mockResolvedValue([{ path: 'notes/a.md', content: '# Theirs', sha: 'theirs00abcdef' }]);
    await manager.syncRepo('repo-1');

    expect(client.sync).toHaveBeenCalledTimes(2);
    expect(payloadOf(client, 1).files[0].base_ver).toBe('theirs00abcdef');
    expect(contents.get('Published/notes/a.md.server-theirs0.pubobs-conflict')).toBe('# Theirs');
    expect(settings.pullSHAs['repo-1']['notes/a.md']).toBe(await gitBlobSha('# Mine'));
  });

  // Delete vs modify: deleted here, changed on the server since. The server
  // wins — its version comes back and no deletion is sent.
  // A server stand-in that enforces base_ver like the native backend: any
  // file or deletion whose base_ver differs from the listed ver is a 409.
  function enforceBaseVers(client: ReturnType<typeof makeClient>, remote: Array<{ path: string; sha: string }>) {
    client.sync.mockImplementation(async (_repo: string, p: any) => {
      const vers = new Map(remote.map(r => [r.path, r.sha]));
      const bad = [...p.files, ...p.data_files, ...p.deleted_paths]
        .filter((x: { path: string; base_ver: string }) => (vers.get(x.path) ?? '') !== x.base_ver)
        .map((x: { path: string }) => x.path);
      if (bad.length > 0) {
        throw Object.assign(new Error('conflict'), { status: 409, body: { error: 'conflict', paths: bad } });
      }
      return { commit_sha: '8', seq: 8, note_keys: {} };
    });
  }

  // One remote note failing to write must not throw away what the rest of
  // the pull decided (adopted bases), or the push goes out with stale bases
  // and is refused on every sync.
  test('a note that fails to write during the pull does not lose adopted bases', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Mine' });
    const remote = [
      { path: 'notes/bad.md', content: '# Bad', sha: 'badbadbad' },
      { path: 'notes/a.md', content: '# Theirs', sha: 'theirs00abcdef' },
    ];
    const client = makeClient(remote);
    enforceBaseVers(client, remote);
    const realCreate = app.vault.create.getMockImplementation()!;
    app.vault.create.mockImplementation(async (p: string, c: string) => {
      if (p === 'Published/notes/bad.md') throw new Error('illegal file name');
      return realCreate(p, c);
    });
    const settings = makeSettings({ 'notes/a.md': 'base' }, { 'notes/a.md': fnv1aForTest('# Base') });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(payloadOf(client, 0).files[0].base_ver).toBe('theirs00abcdef');
    await expect(client.sync.mock.results[0].value).resolves.toBeDefined();
    expect(notices().some(n => n.includes('notes/bad.md') && n.includes('illegal file name'))).toBe(true);
    expect(notices().filter(n => n.includes('pubobs-conflict'))).toHaveLength(1);
    expect(contents.get('Published/notes/a.md')).toBe('# Mine');

    // The server now holds the pushed version; the next sync is clean.
    remote[1] = { path: 'notes/a.md', content: '# Mine', sha: await gitBlobSha('# Mine') };
    client.listFiles.mockResolvedValue(remote);
    notices().length = 0;
    await manager.syncRepo('repo-1');
    expect(notices().some(n => n.includes('newer changes'))).toBe(false);
  });

  // A note pulled but never pushed has no syncHashes entry; its pulled ver
  // still tells whether it was edited since.
  test('local edits to a pulled-but-never-pushed note are kept when the server changes it', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Edited' });
    const client = makeClient([{ path: 'notes/a.md', content: '# Theirs', sha: 'theirs00abcdef' }]);
    const settings = makeSettings({ 'notes/a.md': await gitBlobSha('# Pulled') });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(contents.get('Published/notes/a.md')).toBe('# Edited');
    expect(contents.get('Published/notes/a.md.server-theirs0.pubobs-conflict')).toBe('# Theirs');
    expect(payloadOf(client).files[0].base_ver).toBe('theirs00abcdef');
  });

  test('a pulled-but-never-pushed note without local edits is still pulled over', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Pulled' });
    const client = makeClient([{ path: 'notes/a.md', content: '# Theirs', sha: 'theirs00abcdef' }]);
    const settings = makeSettings({ 'notes/a.md': await gitBlobSha('# Pulled') });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(contents.get('Published/notes/a.md')).toBe('# Theirs');
    expect([...contents.keys()].some(k => k.includes('pubobs-conflict'))).toBe(false);
  });

  // Both sides made the same edit: nothing to preserve, so no copy, no Notice.
  test('identical local and server content is adopted silently', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Same', 'Published/d.csv': 'same' });
    const client = makeClient([{ path: 'notes/a.md', content: '# Same', sha: await gitBlobSha('# Same') }]);
    client.listDataFiles.mockResolvedValue({ files: [{ path: 'd.csv', content: 'same', sha: await gitBlobSha('same'), size: 4 }], skipped: [] });
    const settings = makeSettings(
      { 'notes/a.md': 'base', 'd.csv': 'base-csv' },
      { 'notes/a.md': fnv1aForTest('# Base'), 'd.csv': fnv1aForTest('base csv') },
    );
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect([...contents.keys()].some(k => k.includes('pubobs-conflict'))).toBe(false);
    expect(notices().some(n => n.includes('pubobs-conflict'))).toBe(false);
    expect(payloadOf(client).files[0].base_ver).toBe(await gitBlobSha('# Same'));
    expect(payloadOf(client).data_files[0].base_ver).toBe(await gitBlobSha('same'));
  });

  test('the both-changed Notice says when the local version is published and how to see the copies', async () => {
    const { app } = makeVault({ 'Published/notes/a.md': '# Mine' });
    const client = makeClient([{ path: 'notes/a.md', content: '# Theirs', sha: 'theirs00abcdef' }]);
    const settings = makeSettings({ 'notes/a.md': 'base' }, { 'notes/a.md': fnv1aForTest('# Base') });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    const n = notices().find(x => x.includes('pubobs-conflict'))!;
    expect(n).toContain('next successful sync');
    expect(n).toContain('Detect all file extensions');
  });

  test('delete-vs-modify restores the server version and sends no deletion', async () => {
    const { app, contents } = makeVault({ 'Published/keep.md': '# keep' });
    const client = makeClient([{ path: 'notes/a.md', content: '# Theirs', sha: 'theirs00abcdef' }]);
    client.listDataFiles.mockResolvedValue({ files: [{ path: 'd.csv', content: 'theirs', sha: 'feedbeef99', size: 6 }], skipped: [] });
    const settings = makeSettings(
      { 'notes/a.md': 'base', 'd.csv': 'base-csv' },
      { 'notes/a.md': fnv1aForTest('# Base'), 'd.csv': fnv1aForTest('base csv') },
    );
    settings.noteKeys['repo-1'] = { 'notes/a.md': KEY };
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(contents.get('Published/notes/a.md')).toBe('# Theirs');
    expect(contents.get('Published/d.csv')).toBe('theirs');
    expect(payloadOf(client).deleted_paths).toEqual([]);
    const restored = notices().filter(n => n.includes('restored'));
    expect(restored).toHaveLength(1);
    expect(restored[0]).toContain('notes/a.md');
    expect(restored[0]).toContain('d.csv');
  });

  // ── Server-side deletion vs local edit ──────────────────────────────────
  // Another device deleted the file and synced; this vault still remembers
  // the ver it last saw. Local modify beats server delete: the remembered ver
  // is dropped so the edit goes out as a new file, instead of being refused
  // (base_ver v1 vs an absent path) on every sync, forever.
  test('a note deleted on the server but edited here is re-published as new, and the next sync is clean', async () => {
    const { app, contents } = makeVault({ 'Published/notes/x.md': '# Edited', 'Published/notes/y.md': '# Y' });
    const remote: Array<{ path: string; content: string; sha: string }> = [];
    const client = makeClient(remote);
    enforceBaseVers(client, remote);
    const settings = makeSettings(
      { 'notes/x.md': 'v1', 'notes/y.md': 'old-y' },
      { 'notes/x.md': fnv1aForTest('# Original'), 'notes/y.md': fnv1aForTest('# old Y') },
    );
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    // y.md was deleted on the server too; both edits must go out.
    await manager.syncRepo('repo-1');

    const p = payloadOf(client);
    const vers = Object.fromEntries(p.files.map((f: { path: string; base_ver: string }) => [f.path, f.base_ver]));
    expect(vers).toEqual({ 'notes/x.md': '', 'notes/y.md': '' });
    await expect(client.sync.mock.results[0].value).resolves.toBeDefined();
    expect(notices().some(n => n.includes('newer changes'))).toBe(false);
    expect(contents.get('Published/notes/x.md')).toBe('# Edited');

    // The server now holds what was pushed; the next sync has nothing to do.
    remote.push(
      { path: 'notes/x.md', content: '# Edited', sha: await gitBlobSha('# Edited') },
      { path: 'notes/y.md', content: '# Y', sha: await gitBlobSha('# Y') },
    );
    contents.set('Published/notes/x.md', '# Edited twice');
    client.sync.mockClear();
    await manager.syncRepo('repo-1');
    expect(payloadOf(client).files[0].base_ver).toBe(await gitBlobSha('# Edited'));
    await expect(client.sync.mock.results[0].value).resolves.toBeDefined();
  });

  test('a data file deleted on the server but edited here is re-published as new', async () => {
    const { app } = makeVault({ 'Published/d.csv': 'mine' });
    const client = makeClient();
    enforceBaseVers(client, []);
    const settings = makeSettings({ 'd.csv': 'v1' }, { 'd.csv': fnv1aForTest('original') });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(payloadOf(client).data_files).toEqual([{ path: 'd.csv', content: 'mine', base_ver: '' }]);
    await expect(client.sync.mock.results[0].value).resolves.toBeDefined();
  });

  // Only a successful listing says a data file is gone: an old backend (404),
  // a failed request, a path the server skipped (too large / not text) or an
  // extension this vault doesn't sync says nothing about it.
  test.each([
    ['the data-file listing failed', (c: ReturnType<typeof makeClient>) => c.listDataFiles.mockRejectedValue(Object.assign(new Error('nf'), { status: 404 })), 'csv'],
    ['the server skipped the path', (c: ReturnType<typeof makeClient>) => c.listDataFiles.mockResolvedValue({ files: [], skipped: [{ path: 'd.csv', size: 99, reason: 'too_large' }] }), 'csv'],
    ['the extension is not synced', (_c: ReturnType<typeof makeClient>) => undefined, 'json'],
  ])('a data file ver is kept when %s', async (_name, setup, exts) => {
    const { app } = makeVault({ 'Published/d.csv': 'mine' });
    const client = makeClient();
    setup(client);
    const settings = makeSettings({ 'd.csv': 'v1' }, { 'd.csv': fnv1aForTest('original') });
    settings.dataFileExtensions = exts;
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    if (exts === 'csv') expect(payloadOf(client).data_files).toEqual([{ path: 'd.csv', content: 'mine', base_ver: 'v1' }]);
    else expect(settings.pullSHAs['repo-1']['d.csv']).toBe('v1');
  });

  test('a _pubobs/ ver is not dropped by the server-deletion check', async () => {
    const { app } = makeVault({});
    const client = makeClient();
    const settings = makeSettings({ '_pubobs/x.md': 'v1' });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(payloadOf(client).deleted_paths).toEqual([{ path: '_pubobs/x.md', base_ver: 'v1' }]);
  });

  // An unedited local copy of a file the server deleted is left alone, as
  // before: nothing is re-published; only the stale ver is forgotten.
  test('an unedited note deleted on the server is not re-published', async () => {
    const { app, contents } = makeVault({
      'Published/notes/pushed.md': '# P',
      'Published/notes/pulled.md': '# Q',
      'Published/d.csv': 'same',
    });
    const client = makeClient();
    const settings = makeSettings(
      { 'notes/pushed.md': 'v1', 'notes/pulled.md': await gitBlobSha('# Q'), 'd.csv': await gitBlobSha('same') },
      { 'notes/pushed.md': fnv1aForTest('# P') },
    );
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(client.sync).not.toHaveBeenCalled();
    expect(contents.get('Published/notes/pushed.md')).toBe('# P');
    expect(contents.get('Published/notes/pulled.md')).toBe('# Q');
    expect(settings.pullSHAs['repo-1']).toEqual({});
  });

  // ── Never-synced local file at a path the server already has ───────────
  // Two devices created the same note (e.g. a daily note); A synced first.
  // B has never synced it: its text must not be overwritten by A's.
  test('a never-synced local note at a server path is kept and the server version saved as a conflict copy', async () => {
    const { app, contents } = makeVault({ 'Published/daily.md': '# from B' });
    const remote = [{ path: 'daily.md', content: '# from A', sha: 'aaaaaaa1234' }];
    const client = makeClient(remote);
    enforceBaseVers(client, remote);
    const manager = new SyncManager(app as any, client as any, makeSettings() as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(app.vault.modify).not.toHaveBeenCalled();
    expect(contents.get('Published/daily.md')).toBe('# from B');
    expect(contents.get('Published/daily.md.server-aaaaaaa.pubobs-conflict')).toBe('# from A');
    expect(payloadOf(client).files[0].base_ver).toBe('aaaaaaa1234');
    await expect(client.sync.mock.results[0].value).resolves.toBeDefined();
  });

  test('a never-synced local note identical to the server is adopted silently', async () => {
    const { app, contents } = makeVault({ 'Published/daily.md': '# same' });
    const client = makeClient([{ path: 'daily.md', content: '# same', sha: await gitBlobSha('# same') }]);
    const manager = new SyncManager(app as any, client as any, makeSettings() as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect([...contents.keys()].some(k => k.includes('pubobs-conflict'))).toBe(false);
    expect(notices().some(n => n.includes('pubobs-conflict'))).toBe(false);
    expect(payloadOf(client).files[0].base_ver).toBe(await gitBlobSha('# same'));
  });

  // Plugin data cleared or a fresh install on a vault that already holds the
  // repo's content: identical files must produce no copies and no notices.
  test('first sync of an existing vault: identical files are silent, differing ones get copies and one capped notice', async () => {
    const vault: Record<string, string> = {};
    const remote: Array<{ path: string; content: string; sha: string }> = [];
    for (let i = 1; i <= 10; i++) {
      vault[`Published/same${i}.md`] = `# same ${i}`;
      remote.push({ path: `same${i}.md`, content: `# same ${i}`, sha: await gitBlobSha(`# same ${i}`) });
    }
    vault['Published/s.csv'] = 'same';
    const { app, contents } = makeVault(vault);
    const client = makeClient(remote);
    client.listDataFiles.mockResolvedValue({ files: [{ path: 's.csv', content: 'same', sha: await gitBlobSha('same'), size: 4 }], skipped: [] });
    enforceBaseVers(client, [...remote, { path: 's.csv', sha: await gitBlobSha('same') }]);
    const manager = new SyncManager(app as any, client as any, makeSettings() as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect([...contents.keys()].some(k => k.includes('pubobs-conflict'))).toBe(false);
    expect(notices().some(n => n.includes('pubobs-conflict') || n.includes('newer changes'))).toBe(false);
    expect(app.vault.modify).not.toHaveBeenCalled();
    await expect(client.sync.mock.results[0].value).resolves.toBeDefined();

    // Same, but seven files differ.
    const vault2: Record<string, string> = { ...vault };
    for (let i = 1; i <= 7; i++) vault2[`Published/same${i}.md`] = `# local ${i}`;
    const v2 = makeVault(vault2);
    const client2 = makeClient(remote);
    notices().length = 0;
    const manager2 = new SyncManager(v2.app as any, client2 as any, makeSettings() as any, jest.fn().mockResolvedValue(undefined));

    await manager2.syncRepo('repo-1');

    expect([...v2.contents.keys()].filter(k => k.endsWith('.pubobs-conflict'))).toHaveLength(7);
    const conflictNotices = notices().filter(n => n.includes('pubobs-conflict'));
    expect(conflictNotices).toHaveLength(1);
    expect(conflictNotices[0]).toContain('and 2 more');
    expect(v2.app.vault.modify).not.toHaveBeenCalled();
  });

  // ── A note whose render fails is not recorded as synced ────────────────
  test('a note that fails to render keeps its previous sync hash and is retried next sync', async () => {
    const { app, contents } = makeVault({ 'Published/notes/a.md': '# Mine v2', 'Published/notes/b.md': '# B' });
    const client = makeClient();
    const settings = makeSettings({ 'notes/a.md': 'v1' }, { 'notes/a.md': fnv1aForTest('# v1') });
    (renderNoteToHTML as jest.Mock).mockImplementation(async (_app: unknown, content: string) => {
      if (content.startsWith('# Mine')) throw new Error('render boom');
      return { html: '<p>ok</p>', assets: new Map() };
    });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(payloadOf(client).files.map((f: { path: string }) => f.path)).toEqual(['notes/b.md']);
    expect(settings.syncHashes['repo-1']['notes/a.md']).toBe(fnv1aForTest('# v1'));

    // Retried on the next sync (the render now works)…
    (renderNoteToHTML as jest.Mock).mockResolvedValue({ html: '<p>ok</p>', assets: new Map() });
    // …and a collaborator's change in the meantime is a conflict, not a silent overwrite.
    client.listFiles.mockResolvedValue([{ path: 'notes/a.md', content: '# Theirs', sha: 'theirs00abcdef' }]);
    client.sync.mockClear();
    await manager.syncRepo('repo-1');

    expect(contents.get('Published/notes/a.md')).toBe('# Mine v2');
    expect(contents.get('Published/notes/a.md.server-theirs0.pubobs-conflict')).toBe('# Theirs');
    expect(payloadOf(client).files.map((f: { path: string }) => f.path)).toEqual(['notes/a.md']);
  });

  test('a brand-new note that fails to render gets no sync hash', async () => {
    const { app } = makeVault({ 'Published/notes/a.md': '# Mine', 'Published/notes/b.md': '# B' });
    const client = makeClient();
    const settings = makeSettings();
    (renderNoteToHTML as jest.Mock).mockImplementation(async (_app: unknown, content: string) => {
      if (content === '# Mine') throw new Error('render boom');
      return { html: '<p>ok</p>', assets: new Map() };
    });
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect('notes/a.md' in settings.syncHashes['repo-1']).toBe(false);
  });

  // ── deleted_paths shape per backend ────────────────────────────────────
  test('a git repo sends deletions as plain strings', async () => {
    const { app } = makeVault({ 'Published/keep.md': '# keep' });
    const client = makeClient();
    const settings = makeSettings({ 'gone.md': 'sha-gone' }, { 'gone.md': 'h' });
    (settings.repoMappings['repo-1'] as any).contentBackend = 'git';
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(payloadOf(client).deleted_paths).toEqual(['gone.md']);
  });

  // A mapping saved before the backend was known (or before a migration to
  // native) is refreshed before a deletion is sent: strings against a native
  // repo would carry no base_ver and be refused.
  test('an unknown backend is looked up before sending deletions', async () => {
    const { app } = makeVault({ 'Published/keep.md': '# keep' });
    const client = makeClient() as ReturnType<typeof makeClient> & { listRepos: jest.Mock };
    client.listRepos = jest.fn().mockResolvedValue([{ id: 'repo-1', name: 'Blog', content_backend: 'native' }]);
    const settings = makeSettings({ 'gone.md': 'sha-gone' }, { 'gone.md': 'h' });
    delete (settings.repoMappings['repo-1'] as any).contentBackend;
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(payloadOf(client).deleted_paths).toEqual([{ path: 'gone.md', base_ver: 'sha-gone' }]);
    expect((settings.repoMappings['repo-1'] as any).contentBackend).toBe('native');
  });

  test('an old server (no content_backend) gets deletions as plain strings', async () => {
    const { app } = makeVault({ 'Published/keep.md': '# keep' });
    const client = makeClient() as ReturnType<typeof makeClient> & { listRepos: jest.Mock };
    client.listRepos = jest.fn().mockResolvedValue([{ id: 'repo-1', name: 'Blog' }]);
    const settings = makeSettings({ 'gone.md': 'sha-gone' }, { 'gone.md': 'h' });
    delete (settings.repoMappings['repo-1'] as any).contentBackend;
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    expect(payloadOf(client).deleted_paths).toEqual(['gone.md']);
    expect((settings.repoMappings['repo-1'] as any).contentBackend).toBeUndefined();
  });

  // ── An embedded asset that is also a synced data file ──────────────────
  test('a path synced as a data file is not also sent as an asset', async () => {
    const { app } = makeVault({ 'Published/n.md': '![[pic.svg]]', 'Published/pic.svg': '<svg/>' });
    (renderNoteToHTML as jest.Mock).mockResolvedValue({
      html: '<p>ok</p>',
      assets: new Map([['Published/pic.svg', new TextEncoder().encode('<svg/>').buffer], ['Published/img.png', new ArrayBuffer(1)]]),
    });
    const client = makeClient();
    const settings = makeSettings();
    settings.dataFileExtensions = 'csv, svg';
    const manager = new SyncManager(app as any, client as any, settings as any, jest.fn().mockResolvedValue(undefined));

    await manager.syncRepo('repo-1');

    const p = payloadOf(client);
    expect(p.data_files.map((d: { path: string }) => d.path)).toEqual(['pic.svg']);
    expect(p.assets.map((a: { path: string }) => a.path)).toEqual(['img.png', '_pubobs/obsidian.css']);
  });
});

describe('stored form of a note', () => {
  test('differs from the local file only by the block that is stripped again', () => {
    const local = '```dataviewjs\ndv.list([])\n```\n';
    const stored = storedForm(local, { dataview: { version: '1.2.3' } });
    expect(stored).toContain('pubobs-plugins');
    expect(stripPluginBlock(stored)).toBe(local);
  });
});

describe('syncing one file', () => {
  function world() {
    const { TFile } = jest.requireMock('obsidian');
    const disk: Record<string, string> = { 'P/a.md': 'a edited', 'P/b.md': 'b edited', 'P/d.csv': 'x,y' };
    const file = (path: string) => Object.assign(new TFile(), {
      path, basename: path.split('/').pop()!.split('.')[0], extension: path.split('.').pop(),
    });
    const app: any = {
      vault: {
        getFiles: () => Object.keys(disk).map(file),
        getAbstractFileByPath: (p: string) => (p in disk ? file(p) : null),
        read: async (f: any) => disk[f.path],
        modify: jest.fn(async (f: any, t: string) => { disk[f.path] = t; }),
        create: jest.fn(async (p: string, t: string) => { disk[p] = t; }),
        createFolder: jest.fn(async () => {}),
        readBinary: async () => new ArrayBuffer(0),
      },
      metadataCache: { getFileCache: () => ({ frontmatter: {} }) },
      plugins: { manifests: {} },
    };
    const client: any = {
      listFiles: jest.fn(async () => [{ path: 'new.md', content: 'from server', sha: 's-new' }]),
      listDataFiles: jest.fn(async () => ({ files: [{ path: 'other.csv', content: 'z', sha: 's-other' }], skipped: [] })),
      getNoteKey: async () => 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA',
      sync: jest.fn(async () => ({ seq: 1 })),
      listRepos: async () => [],
    };
    const settings: any = {
      repoMappings: { r: { repoName: 'P', vaultFolder: 'P', subfolder: '', contentBackend: 'native' } },
      // b.md has an unpushed edit; gone.md was deleted here.
      syncHashes: { r: { 'b.md': 'old-b', 'gone.md': 'old-gone' } },
      pullSHAs: { r: { 'gone.md': 's-gone' } },
      noteKeys: {},
      dataFileExtensions: 'csv',
      dataFileMaxMB: 5,
    };
    const manager = new SyncManager(app, client, settings, async () => {});
    return { app, client, settings, manager, disk };
  }

  it('sends that note only, and deletes and pulls nothing else', async () => {
    const w = world();
    await w.manager.syncRepo('r', { only: 'a.md' });

    const payload = w.client.sync.mock.calls[0][1];
    expect(payload.files.map((f: any) => f.path)).toEqual(['a.md']);
    expect(payload.data_files).toEqual([]);
    expect(payload.deleted_paths).toEqual([]);
    expect(w.disk['P/new.md']).toBeUndefined();
    expect(w.disk['P/other.csv']).toBeUndefined();
    expect(w.settings.syncHashes.r).toEqual({
      'a.md': fnv1aForTest('a edited'), 'b.md': 'old-b', 'gone.md': 'old-gone',
    });
  });

  it('sends a data file on its own', async () => {
    const w = world();
    await w.manager.syncRepo('r', { only: 'd.csv' });
    const payload = w.client.sync.mock.calls[0][1];
    expect(payload.files).toEqual([]);
    expect(payload.data_files.map((d: any) => d.path)).toEqual(['d.csv']);
  });

  it('pulls the newer server copy of that note', async () => {
    const w = world();
    w.disk['P/a.md'] = 'a';
    w.settings.syncHashes.r['a.md'] = fnv1aForTest('a');
    w.settings.pullSHAs.r['a.md'] = 's-a1';
    w.client.listFiles.mockResolvedValue([{ path: 'a.md', content: 'a from server', sha: 's-a2' }]);
    await w.manager.syncRepo('r', { only: 'a.md' });
    expect(w.disk['P/a.md']).toBe('a from server');
  });

  it('runs syncs of one project one after another', async () => {
    const w = world();
    let release!: () => void;
    w.client.sync.mockImplementationOnce(() => new Promise(res => { release = () => res({ seq: 1 }); }));
    const first = w.manager.syncRepo('r', { only: 'a.md' });
    const second = w.manager.syncRepo('r', { only: 'd.csv' });
    for (let i = 0; i < 20; i++) await new Promise(r => setImmediate(r));
    expect(w.client.sync).toHaveBeenCalledTimes(1);
    release();
    await Promise.all([first, second]);
    expect(Object.keys(w.settings.syncHashes.r).sort()).toEqual(['a.md', 'b.md', 'd.csv', 'gone.md']);
  });
});
