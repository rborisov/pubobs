import { test } from 'node:test';
import assert from 'node:assert/strict';
import esbuild from 'esbuild';

const built = await esbuild.build({ entryPoints: ['src/theme-css.ts'], bundle: true, format: 'esm', write: false });
const { patchObsidianCSS } = await import('data:text/javascript,' + encodeURIComponent(built.outputFiles[0].text));

const stock = 'body { --font-text: var(--font-text-override), var(--font-text-theme), var(--font-default); }';
const literata = "body { --font-text: var(--font-text-override), var(--font-text-theme), 'Literata', Georgia, serif; }";

test("Obsidian's default reading font becomes Literata", () => {
  assert.equal(patchObsidianCSS(stock), literata);
});

test("a theme's own --font-text is left alone", () => {
  const own = "body { --font-text: 'Courier New'; }";
  assert.equal(patchObsidianCSS(stock + own), literata + own);
});

test('the print font is left alone', () => {
  const print = 'body { --font-text: var(--font-print) !important; }';
  assert.equal(patchObsidianCSS(print), print);
});
