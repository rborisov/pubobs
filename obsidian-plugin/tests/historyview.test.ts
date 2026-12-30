// The history tab, run against a minimal stand-in for Obsidian's view, element
// and workspace APIs.
const notices: string[] = [];
const confirms: any[] = [];

jest.mock('obsidian', () => {
  class El {
    children: El[] = [];
    text = '';
    style: any = {};
    scrollTop = 0;
    disabled = false;
    onclick?: () => void;
    createEl(tag: string, o?: { text?: string }): El {
      const e = new El();
      e.text = o?.text ?? '';
      this.children.push(e);
      return e;
    }
    createDiv(): El { return this.createEl('div'); }
    empty() { this.children = []; this.text = ''; }
    setText(t: string) { this.children = []; this.text = t; }
    addClass() {}
    all(): El[] { return [this, ...this.children.flatMap(c => c.all())]; }
  }
  class ItemView {
    app: any;
    contentEl = new El();
    subs: any[] = [];
    constructor(public leaf: any) { this.app = leaf.app; }
    registerEvent(ref: any) { this.subs.push(ref); }
    addAction() {}
    async setState() {}
  }
  class Setting {
    constructor(private el: El) {}
    addButton(cb: (b: any) => void) {
      const e = this.el.createEl('button');
      const b = {
        setButtonText(t: string) { e.text = t; return b; },
        setCta() { return b; },
        setWarning() { return b; },
        onClick(f: () => void) { e.onclick = f; return b; },
      };
      cb(b);
      return this;
    }
  }
  class Modal {
    contentEl = new El();
    constructor(public app: any) {}
    open() { confirms.push(this); (this as any).onOpen(); }
    close() { (this as any).onClose(); }
  }
  class Notice { constructor(m: string) { notices.push(m); } }
  class TFile { path = ''; name = ''; extension = 'md'; }
  return { ItemView, Setting, Modal, Notice, TFile };
});

import { TFile } from 'obsidian';
import { HISTORY_VIEW, HistoryView, openHistory } from '../src/historyview';
import { fnv1a } from '../src/versioning';

const flush = async () => { for (let i = 0; i < 20; i++) await new Promise(r => setImmediate(r)); };

function file(path: string): any {
  return Object.assign(new TFile(), { path, name: path.split('/').pop(), extension: 'md' });
}

async function world() {
  notices.length = 0;
  confirms.length = 0;
  const files: Record<string, any> = {};
  const disk: Record<string, string> = {};
  for (const [p, text] of [['N/a.md', 'two\n'], ['N/b.md', 'bee\n']]) {
    files[p] = file(p);
    disk[p] = text;
  }
  const handlers: Record<string, ((...a: any[]) => void)[]> = {};
  const on = (name: string, fn: any) => { (handlers[name] ??= []).push(fn); return name; };
  const emit = async (name: string, ...a: any[]) => { (handlers[name] ?? []).forEach(f => f(...a)); await flush(); };

  const leaves: any[] = [];
  const app: any = {
    plugins: { manifests: {} },
    vault: {
      on,
      getAbstractFileByPath: (p: string) => files[p] ?? null,
      read: async (f: any) => disk[f.path],
      modify: jest.fn(async (f: any, t: string) => { disk[f.path] = t; }),
    },
    workspace: {
      on,
      getLeavesOfType: (type: string) => leaves.filter(l => l.state?.type === type),
      getLeaf: jest.fn(() => {
        const leaf: any = {
          app,
          state: null,
          // Like Obsidian's: a call made while one is running is ignored.
          working: false,
          setViewState: async (s: any) => {
            if (leaf.working) return;
            leaf.working = true;
            try {
              leaf.state = s;
              if (leaf.view) await leaf.view.setState(s.state, {});
            } finally {
              leaf.working = false;
            }
          },
          getViewState: () => leaf.state,
        };
        leaves.push(leaf);
        return leaf;
      }),
      revealLeaf: jest.fn(),
    },
  };

  const history: Record<string, any[]> = {
    'a.md': [{ seq: 2, kind: 'saved', author_name: 'R', created_at: '2026-01-02' }, { seq: 1, kind: 'saved', author_name: 'R', created_at: '2026-01-01' }],
    'b.md': [{ seq: 3, kind: 'saved', author_name: 'R', created_at: '2026-01-03' }],
  };
  const contents: Record<number, string> = { 1: 'one\n', 2: 'two\n', 3: 'bee\n' };
  const settings: any = {
    historyFollowsNote: false,
    dataFileExtensions: '',
    repoMappings: { r1: { repoName: 'N', vaultFolder: 'N', subfolder: '', contentBackend: 'native' } },
    syncHashes: { r1: { 'a.md': fnv1a('two\n'), 'b.md': fnv1a('bee\n') } },
    pullSHAs: {},
  };
  const host: any = {
    app,
    settings,
    client: {
      fileHistory: jest.fn(async (_r: string, p: string) => [...(history[p] ?? [])]),
      readVersion: jest.fn(async (_r: string, seq: number) => contents[seq]),
    },
    saveSettings: async () => {},
    folderGuard: { isBusy: () => false },
  };

  const openView = async (path: string) => {
    await openHistory(app, path, settings.historyFollowsNote);
    const leaf = leaves[leaves.length - 1];
    if (!leaf.view) {
      leaf.view = new HistoryView(leaf, host);
      await leaf.view.onOpen();
      await leaf.view.setState(leaf.state.state, {});
    }
    await flush();
    return leaf.view as any;
  };
  const all = (view: any) => view.contentEl.all() as any[];
  const shown = (view: any) => all(view).map(e => e.text).join('\n');
  const click = async (view: any, label: string) => {
    const el = all(view).find(e => e.onclick && e.text.includes(label));
    if (!el) throw new Error(`no button "${label}" in:\n${shown(view)}`);
    el.onclick();
    await flush();
  };
  const olderVersion = (view: any) => click(view, new Date('2026-01-01').toLocaleString());
  return { app, host, settings, leaves, files, disk, history, emit, openView, shown, click, olderVersion };
}

describe('where history opens', () => {
  it('opens a split beside the note, and reuses it for the same file', async () => {
    const w = await world();
    await openHistory(w.app, 'N/a.md', false);
    await openHistory(w.app, 'N/a.md', false);
    expect(w.app.workspace.getLeaf.mock.calls).toEqual([['split', 'vertical']]);
    expect(w.leaves[0].state).toMatchObject({ type: HISTORY_VIEW, state: { path: 'N/a.md' } });
    expect(w.app.workspace.revealLeaf).toHaveBeenLastCalledWith(w.leaves[0]);
  });
  it('gives each file its own tab when tabs stay on their note', async () => {
    const w = await world();
    await openHistory(w.app, 'N/a.md', false);
    await openHistory(w.app, 'N/b.md', false);
    expect(w.leaves.map(l => l.state.state.path)).toEqual(['N/a.md', 'N/b.md']);
  });
  it('moves the one tab to the file when it follows the current note', async () => {
    const w = await world();
    await openHistory(w.app, 'N/a.md', true);
    await openHistory(w.app, 'N/b.md', true);
    expect(w.leaves.map(l => l.state.state.path)).toEqual(['N/b.md']);
  });
});

describe('the history tab', () => {
  it('lists versions and compares the picked one with the note', async () => {
    const w = await world();
    const view = await w.openView('N/a.md');
    expect(view.getDisplayText()).toBe('History: a.md');
    await w.olderVersion(view);
    expect(w.shown(view)).toContain('- one');
    expect(w.shown(view)).toContain('+ two');
  });

  it('redraws the comparison when the note changes', async () => {
    jest.useFakeTimers({ doNotFake: ['setImmediate'] });
    try {
      const w = await world();
      const view = await w.openView('N/a.md');
      await w.olderVersion(view);
      w.disk['N/a.md'] = 'three\n';
      await w.emit('modify', w.files['N/a.md']);
      jest.advanceTimersByTime(1000);
      await flush();
      expect(w.shown(view)).toContain('+ three');
      expect(w.host.client.readVersion).toHaveBeenCalledTimes(1);
    } finally {
      jest.useRealTimers();
    }
  });

  it('stays on its note by default', async () => {
    const w = await world();
    const view = await w.openView('N/a.md');
    await w.emit('file-open', w.files['N/b.md']);
    expect(view.getDisplayText()).toBe('History: a.md');
  });

  it('follows the current note when set to', async () => {
    const w = await world();
    w.settings.historyFollowsNote = true;
    const view = await w.openView('N/a.md');
    await w.emit('file-open', null);
    await w.emit('file-open', w.files['N/b.md']);
    expect(view.getDisplayText()).toBe('History: b.md');
    expect(w.shown(view)).toContain(new Date('2026-01-03').toLocaleString());
  });

  it('keeps following while an earlier history is still loading', async () => {
    const w = await world();
    w.settings.historyFollowsNote = true;
    const view = await w.openView('N/a.md');
    w.host.client.fileHistory.mockImplementationOnce(() => new Promise(() => {}));
    await w.emit('file-open', w.files['N/b.md']);
    await w.emit('file-open', w.files['N/a.md']);
    expect(view.getDisplayText()).toBe('History: a.md');
  });

  it('says why a followed file has no history', async () => {
    const w = await world();
    w.settings.historyFollowsNote = true;
    const view = await w.openView('N/a.md');
    w.files['Other.md'] = file('Other.md');
    await w.emit('file-open', w.files['Other.md']);
    expect(w.shown(view)).toContain('not in a Pentaflake folder');
  });

  it('keeps up with a rename and reports a deletion', async () => {
    const w = await world();
    const view = await w.openView('N/a.md');
    const moved = w.files['N/a.md'];
    delete w.files['N/a.md'];
    moved.path = 'N/b.md'; moved.name = 'b.md';
    w.files['N/b.md'] = moved;
    await w.emit('rename', moved, 'N/a.md');
    expect(view.getDisplayText()).toBe('History: b.md');
    delete w.files['N/b.md'];
    await w.emit('delete', moved);
    expect(w.shown(view)).toContain('no longer in the vault');
  });

  it('restores the picked version and stays open', async () => {
    const w = await world();
    const view = await w.openView('N/a.md');
    await w.olderVersion(view);
    await w.click(view, 'Restore');
    expect(w.disk['N/a.md']).toBe('one\n');
    expect(notices.join()).toContain('restored');
  });

  it('does not restore over a version it has not shown', async () => {
    const w = await world();
    const view = await w.openView('N/a.md');
    await w.olderVersion(view);
    w.history['a.md'].unshift({ seq: 9, kind: 'saved', author_name: 'Sam', created_at: '2026-01-09' });
    await w.click(view, 'Restore');
    expect(w.app.vault.modify).not.toHaveBeenCalled();
    expect(notices.join()).toContain('newer version');
    expect(w.shown(view)).toContain('Sam');
  });

  it('saves the open editor before deciding what a restore would lose', async () => {
    const w = await world();
    const view = await w.openView('N/a.md');
    await w.olderVersion(view);
    const save = jest.fn(async () => { w.disk['N/a.md'] = 'typed just now\n'; });
    w.leaves.push({ state: { type: 'markdown' }, view: { file: w.files['N/a.md'], save } });
    await w.click(view, 'Restore');
    expect(save).toHaveBeenCalled();
    expect(confirms).toHaveLength(1);
    expect(w.disk['N/a.md']).toBe('typed just now\n');
  });
});
