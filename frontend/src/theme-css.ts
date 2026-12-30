// Adjusts a vault's uploaded Obsidian stylesheet for use on a web page.

export function patchObsidianCSS(css: string): string {
  return css
    // overflow:hidden and overflow:clip both prevent scrolling
    .replace(/\boverflow\s*:\s*hidden\b/g, 'overflow: auto')
    .replace(/\boverflow\s*:\s*clip\b/g, 'overflow: auto')
    .replace(/\boverflow-y\s*:\s*hidden\b/g, 'overflow-y: auto')
    .replace(/\boverflow-y\s*:\s*clip\b/g, 'overflow-y: auto')
    .replace(/\boverflow-x\s*:\s*hidden\b/g, 'overflow-x: auto')
    .replace(/\boverflow-x\s*:\s*clip\b/g, 'overflow-x: auto')
    // CSS size containment locks element dimensions independent of content — kills scrolling
    .replace(/\bcontain\s*:\s*strict\b/g, 'contain: style')
    .replace(/\bcontain\s*:\s*content\b/g, 'contain: style')
    .replace(/\bcontain\s*:[^;}]*\bsize\b[^;}]*/g, 'contain: style')
    // Full-viewport heights lock the page height to the window
    .replace(/\bheight\s*:\s*100vh\b/g, 'height: auto')
    .replace(/\bmin-height\s*:\s*100vh\b/g, 'min-height: 0')
    .replace(/\buser-select\s*:\s*none\b/g, 'user-select: text')
    // Obsidian's default --font-text ends in the system font. Put Literata
    // there; a font the user or theme chose still comes first or replaces it.
    .replace(/(--font-text\s*:\s*var\(--font-text-override\)[^;}]*?)var\(--font-(?:default|interface)\)(?=\s*[;}])/g,
      "$1'Literata', Georgia, serif");
}
