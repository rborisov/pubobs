import { createFolderCommitter } from '../src/folders';

function setup(over: Partial<Parameters<typeof createFolderCommitter>[0]> = {}) {
  const state = { v: 'Old' };
  const field: string[] = [];
  const notes: string[] = [];
  const claim = jest.fn(async (n: string) => { state.v = n; return { ok: true as const }; });
  const release = jest.fn(async () => { state.v = ''; });
  const commit = createFolderCommitter({
    getCommitted: () => state.v, claim, release,
    setField: v => field.push(v), notify: m => notes.push(m), ...over,
  });
  return { state, field, notes, claim, release, commit };
}

describe('createFolderCommitter', () => {
  it('rejected claim notifies and resets the field', async () => {
    const t = setup({ claim: async () => ({ ok: false, reason: 'nope' }) });
    await t.commit('New');
    expect(t.notes).toEqual(['nope']);
    expect(t.field).toEqual(['Old']);
  });
  it('thrown claim notifies with prefix and resets', async () => {
    const t = setup({ claim: async () => { throw new Error('io'); } });
    await t.commit('New');
    expect(t.notes).toEqual(['Pentaflake: io']);
    expect(t.field).toEqual(['Old']);
  });
  it('thrown release notifies and resets', async () => {
    const t = setup({ release: async () => { throw new Error('io'); } });
    await t.commit('');
    expect(t.notes).toEqual(['Pentaflake: io']);
    expect(t.field).toEqual(['Old']);
  });
  it('concurrent second call runs only one claim', async () => {
    let done!: () => void;
    const gate = new Promise<void>(r => { done = r; });
    const t = setup();
    t.claim.mockImplementation(async (n: string) => { await gate; t.state.v = n; return { ok: true as const }; });
    const a = t.commit('New');
    const b = t.commit('New');
    done();
    await Promise.all([a, b]);
    expect(t.claim).toHaveBeenCalledTimes(1);
  });
  it('success sets the field to the committed value; noop does nothing', async () => {
    const t = setup();
    await t.commit('New');
    expect(t.field).toEqual(['New']);
    await t.commit('New');
    expect(t.claim).toHaveBeenCalledTimes(1);
  });
  it('release clears the field', async () => {
    const t = setup();
    await t.commit('');
    expect(t.release).toHaveBeenCalledTimes(1);
    expect(t.field).toEqual(['']);
  });
});
