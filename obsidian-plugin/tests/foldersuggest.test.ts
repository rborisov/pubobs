// Mirrors Obsidian's AbstractInputSuggest: the base selectSuggestion is what
// runs the onSelect callbacks, and setValue fires no input event.
jest.mock('obsidian', () => ({
  AbstractInputSuggest: class {
    private cb?: (v: unknown, e: unknown) => void;
    constructor(public app: unknown, private inputEl: { value: string }) {}
    onSelect(cb: (v: unknown, e: unknown) => void) { this.cb = cb; return this; }
    selectSuggestion(v: unknown, e: unknown) { this.cb?.(v, e); }
    setValue(v: string) { this.inputEl.value = v; }
    close() {}
  },
  TFolder: class {},
}));

import { FolderSuggest } from '../src/foldersuggest';

it('picking a folder fills the field and tells whoever listens', () => {
  const input = { value: 'Fle' };
  const picked: string[] = [];
  const suggest = new FolderSuggest({} as any, input as any);
  suggest.onSelect(f => { picked.push(f.path); });

  suggest.selectSuggestion({ path: 'Fleet-Adv' } as any, {} as any);

  expect(input.value).toBe('Fleet-Adv');
  expect(picked).toEqual(['Fleet-Adv']);
});
