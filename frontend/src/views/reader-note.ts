import {
  pubGetNote, pubListComments, pubAddComment, mintShareLink, revokeShareLink,
  type PubNoteDetail, type PubComment, type ShareMode,
} from '../api';
import { isAuthenticated } from '../auth';
import { ensureReaderStyles } from '../reader-styles';
import { loadingRow } from '../spinner';

export function readerNoteView(repoId: string, rawNotePath: string): HTMLElement {
  ensureReaderStyles();

  // The route is registered as '/read/:repoId/*', so rawNotePath is
  // everything after "repoId/" in the hash, e.g. "docs/note.md?key=xyz".
  // Split on the FIRST '?' (standard URL semantics) before decoding anything,
  // so a note path containing '&' or other characters the old "&key"-suffix
  // scheme relied on splitting by can no longer corrupt parsing — only a
  // literal '?' ends the path, and everything after it is parsed as a real
  // query string via URLSearchParams rather than manual index math.
  const qIdx = rawNotePath.indexOf('?');
  const rawPath = qIdx !== -1 ? rawNotePath.slice(0, qIdx) : rawNotePath;
  const rawQuery = qIdx !== -1 ? rawNotePath.slice(qIdx + 1) : '';
  const notePath = decodeURIComponent(rawPath);
  const urlKey = new URLSearchParams(rawQuery).get('key') ?? undefined;

  const wrap = document.createElement('div');
  wrap.className = 'r-note-wrap';
  wrap.style.cssText = 'padding:40px 24px;font-family:system-ui,sans-serif';

  // Fire the repo's Obsidian theme CSS in parallel — it styles the rendered
  // note body, which itself only appears once the (slower) note fetch lands,
  // so blocking the whole page on this stylesheet bought nothing. Injected
  // non-blocking here so the reader frame paints immediately.
  injectRepoTheme(repoId);

  // Paint the reader frame instantly with a skeleton, then fill it in once the
  // note fetch resolves. Previously this whole view awaited pubGetNote (which
  // does a server-side render-blob read + decrypt) before ANY pixel showed, so
  // a note loaded as one all-or-nothing "bulb". The back link's final target
  // depends on repo access (known only after the fetch); default it to the
  // repo list and correct it in loadNote once has_repo_access is known.
  const back = document.createElement('a');
  back.href = `#/read/${repoId}`;
  back.className = 'r-muted';
  back.style.cssText = 'font-size:0.875rem;text-decoration:none;display:block;margin-bottom:32px';
  back.textContent = '← Back';
  wrap.appendChild(back);

  const article = document.createElement('article');
  article.appendChild(buildNoteSkeleton());
  wrap.appendChild(article);

  void loadNote(repoId, notePath, urlKey, wrap, back, article);

  return wrap;
}

// injectRepoTheme fetches and applies a repo's Obsidian theme CSS without
// blocking the caller, with targeted patches for rules that break normal
// browser layout (overflow:hidden on body, fixed heights, etc.). The router
// removes this element whenever you leave the reader, so it never bleeds into
// the admin panel — but within the reader it's cached per repo (rather than
// once ever) so switching repos picks up that repo's own theme. A stale theme
// from a prior repo is kept on screen until the new one arrives, avoiding an
// unstyled flash mid-navigation.
// On a guest-closed repo the unsigned URL 404s (a plain fetch carries no bearer
// token, and neither would a <link>), so the eager call is a fast path for
// guest-open repos only; loadNote retries with the signed theme_css_url from the
// note response once that lands. The retry is skipped when the eager attempt
// already applied this repo's theme.
function injectRepoTheme(repoId: string, signedURL?: string): void {
  const existing = document.getElementById('obsidian-theme-css');
  if (existing?.getAttribute('data-repo-id') === repoId) return;

  void fetch(signedURL ?? `/pub/${repoId}/assets/_pubobs/obsidian.css`)
    .then(r => r.ok ? r.text() : '')
    .catch(() => '')
    .then(cssText => {
      // Re-check after the fetch: the reader may have navigated to a different
      // repo while this request was in flight, in which case a newer call has
      // already applied that repo's theme — don't clobber it with this one.
      const cur = document.getElementById('obsidian-theme-css');
      if (cur?.getAttribute('data-repo-id') === repoId) return;
      cur?.remove();
      if (!cssText) return;
      const style = document.createElement('style');
      style.id = 'obsidian-theme-css';
      style.setAttribute('data-repo-id', repoId);
      style.textContent = patchObsidianCSS(cssText);
      document.head.appendChild(style);
    });
}

// buildNoteSkeleton renders shimmer placeholders sized like a title + a few
// body lines, shown in the article slot until the real note content arrives.
function buildNoteSkeleton(): HTMLElement {
  const sk = document.createElement('div');
  sk.setAttribute('aria-hidden', 'true');
  const bar = (css: string) => `<div class="r-skeleton" style="${css}"></div>`;
  sk.innerHTML =
    bar('height:2.2rem;width:65%;margin-bottom:28px') +
    ['100%', '96%', '90%', '98%', '85%', '45%']
      .map(w => bar(`height:0.85rem;width:${w};margin-bottom:14px`))
      .join('');
  return sk;
}

// loadNote fetches the note and fills the pre-painted shell (back link +
// article) in place, replacing the skeleton. Kept separate from readerNoteView
// so that view can return its frame synchronously for an instant first paint.
async function loadNote(
  repoId: string,
  notePath: string,
  urlKey: string | undefined,
  wrap: HTMLElement,
  back: HTMLAnchorElement,
  article: HTMLElement,
): Promise<void> {
  let note: PubNoteDetail;
  try {
    // Pass the share key through to the metadata fetch — on a guest-closed
    // repo, pubNoteAccess only grants access when ?key= matches, so omitting
    // it here yields a 404 for share-link-only visitors.
    note = await pubGetNote(repoId, notePath, urlKey);
  } catch (e: unknown) {
    article.innerHTML = `<p class="r-error" style="margin-top:16px">${e instanceof Error ? e.message : String(e)}</p>`;
    return;
  }

  // The URL's ?key= param is the ONLY source of a decryption key — there is
  // no frontmatter fallback. The backend fully owns key issuance now (see
  // GetOrCreateNoteKey/SetNoteShared); a frontend fallback to a
  // frontmatter-embedded key was the other half of the original leak this
  // phase closes; restoring it would let a stale, no-longer-valid key
  // embedded in old note content work again regardless of share state.
  const effectiveKey = urlKey;

  // "Back" returns to the repo's note list when the visitor can actually
  // browse the repo (a guest-open repo or a real member — both get
  // has_repo_access). A share-link-only visitor on a guest-CLOSED repo has no
  // access to that list — it would render "repo not found" — so send them to
  // the login screen instead. Keyed access on a guest-OPEN repo still counts
  // as repo access, so those links correctly go back to the list. Defaulted to
  // the repo list in readerNoteView; corrected here now that access is known.
  if (!note.has_repo_access) back.href = '#/login';

  // Retry the theme with a signed URL — the eager unsigned attempt in
  // readerNoteView only succeeds on guest-open repos.
  if (note.theme_css_url) injectRepoTheme(repoId, note.theme_css_url);

  // Swap the skeleton out for the real note content.
  article.innerHTML = '';

  const h1 = document.createElement('h1');
  h1.className = 'r-note-title';
  h1.style.cssText = 'margin:0 0 8px;font-size:2rem;font-weight:700;line-height:1.2';
  h1.textContent = note.title;
  article.appendChild(h1);

  const meta = document.createElement('div');
  meta.style.cssText = 'display:flex;align-items:center;gap:12px;margin-bottom:32px;flex-wrap:wrap';

  const date = document.createElement('span');
  date.className = 'r-faint';
  date.style.fontSize = '0.8rem';
  date.textContent = note.synced_at
    ? new Date(note.synced_at).toLocaleDateString(undefined, { year: 'numeric', month: 'long', day: 'numeric' })
    : '';
  meta.appendChild(date);

  for (const tag of note.tags ?? []) {
    const badge = document.createElement('span');
    badge.className = 'r-tag';
    badge.textContent = tag;
    meta.appendChild(badge);
  }

  // Sharing controls are editor/admin-only — an empty/guest role (anonymous
  // guest-open visitor OR a share-link-only visitor) never even sees a
  // button, so as not to visually imply sharing is possible for them.
  if (note.role === 'editor' || note.role === 'admin') {
    meta.appendChild(buildShareControl(repoId, notePath, note));
  }

  article.appendChild(meta);

  const content = document.createElement('div');
  content.className = 'markdown-rendered markdown-preview-view';

  // Prefer server-provided html_content whenever it's present: the backend
  // only returns it to callers with real repo access (repo member OR a
  // guest-open repo), and it was decrypted with the note's CURRENT key — so it
  // works even when the URL's ?key= is stale/mismatched. Only a true
  // share-link-only visitor (guest-closed repo) gets no html_content; they
  // decrypt the /render blob client-side with the ?key=. Ordering this the
  // other way round broke guest-open share links, whose stale key failed the
  // client decrypt even though usable server HTML was available.
  const shareLinkOnly = !note.role || note.role === '';
  let htmlContent: string;
  if (note.html_content) {
    htmlContent = note.html_content;
  } else if (effectiveKey && shareLinkOnly) {
    try {
      const renderURL = `/pub/${repoId}/render/${notePath.split('/').map(encodeURIComponent).join('/')}?key=${encodeURIComponent(effectiveKey)}`;
      htmlContent = await decryptRenderBlob(renderURL, effectiveKey);
    } catch (e) {
      console.error('[Pentaflake] decryption failed:', e);
      const msg = e instanceof Error && e.message.includes('404')
        ? 'Note content is not yet available. Ask the note owner to re-sync from Obsidian.'
        : 'Could not decrypt note content.';
      htmlContent = `<p style="color:var(--muted);font-style:italic">${msg}</p>`;
    }
  } else if (note.render_pending || (note.role && note.role !== '')) {
    htmlContent = '<p style="color:var(--muted);font-style:italic">Note content is not yet available. Re-sync this note from Obsidian to refresh it.</p>';
  } else {
    htmlContent = '<p style="color:var(--muted);font-style:italic">Open this note via a shared link to view its content.</p>';
  }
  content.innerHTML = htmlContent;

  // A share-link-only visitor decrypts the note HTML in the browser, so its
  // <img> tags still carry the bare asset URLs the plugin wrote. Those 404 on a
  // guest-closed repo — an <img src> can't send an Authorization header — so
  // swap in the signed URLs the backend minted for exactly this note's assets.
  // Callers who got html_content need nothing here: theirs are already signed.
  applyAssetSignatures(content, note.asset_sigs);

  for (const cb of Array.from(content.querySelectorAll<HTMLInputElement>('input.task-list-item-checkbox'))) {
    cb.style.setProperty('appearance', 'auto', 'important');
    cb.style.setProperty('-webkit-appearance', 'checkbox', 'important');
    cb.style.setProperty('margin-inline-start', '0', 'important');
    cb.style.setProperty('width', 'auto', 'important');
    cb.style.setProperty('height', 'auto', 'important');
    cb.style.setProperty('opacity', '1', 'important');
    cb.style.setProperty('visibility', 'visible', 'important');
  }
  // Wide tables and code blocks would otherwise overflow the viewport and get
  // cut off on small screens. Wrap each in a horizontally-scrollable container
  // so only that element scrolls, keeping the page itself within the screen.
  for (const el of Array.from(content.querySelectorAll<HTMLElement>('table, pre'))) {
    if (el.parentElement?.classList.contains('r-scroll-x')) continue;
    const scroller = document.createElement('div');
    scroller.className = 'r-scroll-x';
    scroller.style.cssText = 'overflow-x:auto;max-width:100%';
    el.parentNode?.insertBefore(scroller, el);
    scroller.appendChild(el);
  }
  article.appendChild(content);

  if (note.backlinks?.length > 0) {
    const section = document.createElement('section');
    section.className = 'r-border-bottom';
    section.style.cssText = 'margin-top:48px;padding-top:24px;border-top:1px solid var(--r-border)';

    const blTitle = document.createElement('h2');
    blTitle.className = 'r-section-heading';
    blTitle.textContent = 'Linked from';
    section.appendChild(blTitle);

    const blList = document.createElement('ul');
    blList.className = 'r-backlink-list';
    for (const bl of note.backlinks) {
      const li = document.createElement('li');
      const a = document.createElement('a');
      a.href = `#/read/${repoId}/${bl.path}`;
      a.textContent = bl.title;
      li.appendChild(a);
      blList.appendChild(li);
    }
    section.appendChild(blList);
    wrap.appendChild(section);
  }

  // Comments — load async, render after page is already shown
  const commentsSection = buildCommentsSection(repoId, notePath, note, effectiveKey);
  wrap.appendChild(commentsSection);
  const commentsList = commentsSection.querySelector(`#comments-list-${note.id}`) as HTMLElement;
  loadComments(repoId, notePath, commentsList, effectiveKey);
}

// applyAssetSignatures rewrites asset srcs in freshly-inserted note HTML to the
// signed equivalents from the note response. Keyed by the exact src attribute
// value, which is how the backend built the map (see signedAssetURLs) — so an
// src the map doesn't mention is left alone rather than guessed at.
function applyAssetSignatures(root: HTMLElement, sigs?: Record<string, string>): void {
  if (!sigs) return;
  for (const img of Array.from(root.querySelectorAll<HTMLImageElement>('img[src]'))) {
    const signed = sigs[img.getAttribute('src') ?? ''];
    if (signed) img.setAttribute('src', signed);
  }
}

// buildShareControl renders a small popover offering the two canonical share
// links plus (when currently shared) a revoke action. Only ever called for
// editor/admin viewers — see the role check at the call site.
function buildShareControl(repoId: string, notePath: string, note: PubNoteDetail): HTMLElement {
  let shared = note.shared_publicly;

  const wrap = document.createElement('div');
  wrap.className = 'r-share-wrap';
  wrap.style.marginLeft = 'auto';

  const toggleBtn = document.createElement('button');
  toggleBtn.className = 'r-btn-ghost';
  toggleBtn.style.cssText = 'font-size:0.75rem;padding:2px 8px';
  toggleBtn.textContent = shared ? 'Shared ▾' : 'Share ▾';
  wrap.appendChild(toggleBtn);

  let menu: HTMLElement | null = null;

  function closeMenu(): void {
    menu?.remove();
    menu = null;
    document.removeEventListener('click', onDocClick, true);
  }

  function onDocClick(e: MouseEvent): void {
    if (menu && !wrap.contains(e.target as Node)) closeMenu();
  }

  async function copyURL(url: string, item: HTMLElement, label: string): Promise<void> {
    await navigator.clipboard.writeText(url);
    item.textContent = 'Copied!';
    setTimeout(() => { item.textContent = label; }, 1200);
  }

  async function doMint(mode: ShareMode, item: HTMLElement, label: string): Promise<void> {
    item.textContent = 'Copying…';
    try {
      const resp = await mintShareLink(repoId, notePath, mode);
      const base = `${location.origin}/#/read/${repoId}/${notePath}`;
      const url = mode === 'public' && resp.key ? `${base}?key=${resp.key}` : base;
      if (resp.shared) {
        shared = true;
        toggleBtn.textContent = 'Shared ▾';
      }
      await copyURL(url, item, label);
      closeMenu();
    } catch (e: unknown) {
      item.textContent = e instanceof Error ? e.message : String(e);
      setTimeout(() => { item.textContent = label; }, 2000);
    }
  }

  function openMenu(): void {
    if (menu) { closeMenu(); return; }
    menu = document.createElement('div');
    menu.className = 'r-share-menu';

    const restrictedLabel = 'Copy link (people with access)';
    const restrictedItem = document.createElement('button');
    restrictedItem.className = 'r-share-menu-item';
    restrictedItem.textContent = restrictedLabel;
    restrictedItem.addEventListener('click', () => void doMint('restricted', restrictedItem, restrictedLabel));
    menu.appendChild(restrictedItem);

    const publicLabel = 'Copy link (anyone with the link)';
    const publicItem = document.createElement('button');
    publicItem.className = 'r-share-menu-item';
    publicItem.textContent = publicLabel;
    publicItem.addEventListener('click', () => void doMint('public', publicItem, publicLabel));
    menu.appendChild(publicItem);

    if (shared) {
      const revokeLabel = 'Stop sharing';
      const revokeItem = document.createElement('button');
      revokeItem.className = 'r-share-menu-item r-share-revoke';
      revokeItem.textContent = revokeLabel;
      revokeItem.addEventListener('click', async () => {
        revokeItem.textContent = 'Revoking…';
        try {
          await revokeShareLink(repoId, notePath);
          shared = false;
          toggleBtn.textContent = 'Share ▾';
          closeMenu();
        } catch (e: unknown) {
          revokeItem.textContent = e instanceof Error ? e.message : String(e);
          setTimeout(() => { revokeItem.textContent = revokeLabel; }, 2000);
        }
      });
      menu.appendChild(revokeItem);
    }

    wrap.appendChild(menu);
    // Deferred so the click that opened the menu doesn't immediately close it.
    setTimeout(() => document.addEventListener('click', onDocClick, true), 0);
  }

  toggleBtn.addEventListener('click', openMenu);

  return wrap;
}

function buildCommentsSection(repoId: string, notePath: string, note: PubNoteDetail, key?: string): HTMLElement {
  const section = document.createElement('section');
  section.style.cssText = 'margin-top:48px;padding-top:24px;border-top:1px solid var(--r-border)';

  const h = document.createElement('h2');
  h.className = 'r-section-heading';
  h.style.marginBottom = '16px';
  h.textContent = 'Comments';
  section.appendChild(h);

  const list = document.createElement('div');
  list.id = `comments-list-${note.id}`;
  list.className = 'r-faint';
  list.style.fontSize = '0.875rem';
  list.appendChild(loadingRow('Loading comments…', 14));
  section.appendChild(list);

  const formWrap = document.createElement('div');
  formWrap.style.marginTop = '20px';

  const anonymous = !isAuthenticated();
  let nameInput: HTMLInputElement | null = null;
  if (anonymous) {
    nameInput = document.createElement('input');
    nameInput.type = 'text';
    nameInput.value = 'anonym';
    nameInput.placeholder = 'Your name';
    nameInput.className = 'r-form-input';
    nameInput.style.cssText = 'min-height:auto;margin-bottom:8px';
    formWrap.appendChild(nameInput);
  }

  const ta = document.createElement('textarea');
  ta.placeholder = 'Write a comment…';
  ta.className = 'r-form-input';
  formWrap.appendChild(ta);

  const row = document.createElement('div');
  row.style.cssText = 'display:flex;gap:8px;align-items:center;margin-top:8px';

  const btn = document.createElement('button');
  btn.textContent = 'Post comment';
  btn.className = 'r-btn-primary';
  row.appendChild(btn);

  const err = document.createElement('span');
  err.className = 'r-error';
  err.style.fontSize = '0.8rem';
  row.appendChild(err);
  formWrap.appendChild(row);

  btn.addEventListener('click', async () => {
    const body = ta.value.trim();
    if (!body) return;
    btn.disabled = true;
    err.textContent = '';
    try {
      const authorName = anonymous ? (nameInput!.value.trim() || 'anonym') : undefined;
      await pubAddComment(repoId, notePath, body, note.git_commit_sha ?? '', { authorName, key });
      ta.value = '';
      await loadComments(repoId, notePath, list, key);
    } catch (e: unknown) {
      err.textContent = e instanceof Error ? e.message : String(e);
    } finally {
      btn.disabled = false;
    }
  });

  section.appendChild(formWrap);
  return section;
}

async function loadComments(repoId: string, notePath: string, list: HTMLElement, key?: string): Promise<void> {
  let comments: PubComment[];
  try {
    comments = await pubListComments(repoId, notePath, key);
  } catch {
    list.textContent = 'Could not load comments.';
    list.className = 'r-error';
    return;
  }

  list.textContent = '';
  list.className = '';

  if (comments.length === 0) {
    list.className = 'r-faint';
    list.style.fontSize = '0.875rem';
    list.textContent = 'No comments yet.';
    return;
  }

  list.style.cssText = 'display:flex;flex-direction:column;gap:12px';
  for (const c of comments) {
    const card = document.createElement('div');
    card.className = 'r-comment-card';
    if (c.is_outdated) card.style.opacity = '0.6';

    const meta = document.createElement('div');
    meta.style.cssText = 'display:flex;gap:8px;align-items:baseline;margin-bottom:6px;flex-wrap:wrap';
    meta.innerHTML = `
      <span class="r-comment-author">${esc(c.author_name || c.author_email)}</span>
      <span class="r-comment-date">${new Date(c.created_at).toLocaleDateString(undefined, { year:'numeric', month:'short', day:'numeric' })}</span>
      ${c.is_outdated ? '<span style="font-size:0.75rem;color:var(--r-text-faint);font-style:italic">added before last edit</span>' : ''}
    `;

    const body = document.createElement('div');
    body.className = 'r-comment-body';
    body.innerHTML = renderCommentBody(c.body);

    card.appendChild(meta);
    card.appendChild(body);
    list.appendChild(card);
  }
}

function esc(s: string): string {
  return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}

function patchObsidianCSS(css: string): string {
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
    .replace(/\buser-select\s*:\s*none\b/g, 'user-select: text');
}

function renderCommentBody(text: string): string {
  const safe = esc(text);
  const html = safe
    .replace(/\*\*(.+?)\*\*/g, '<strong>$1</strong>')
    .replace(/\*(.+?)\*/g, '<em>$1</em>')
    .replace(/_(.+?)_/g, '<em>$1</em>')
    .replace(/`([^`]+)`/g, '<code style="background:var(--hover);padding:1px 4px;border-radius:3px;font-size:0.85em">$1</code>');
  return html
    .split(/\n\n+/)
    .map(p => `<p style="margin:0 0 6px">${p.replace(/\n/g, '<br>')}</p>`)
    .join('');
}

function base64urlDecode(s: string): Uint8Array {
  const b64 = s.replace(/-/g, '+').replace(/_/g, '/');
  const padded = b64 + '='.repeat((4 - b64.length % 4) % 4);
  const binary = atob(padded);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return bytes;
}

async function decryptRenderBlob(url: string, keyB64: string): Promise<string> {
  const resp = await fetch(url);
  if (!resp.ok) throw new Error(`render fetch failed: ${resp.status}`);
  const encrypted = await resp.arrayBuffer();
  const iv = encrypted.slice(0, 12);
  const ciphertext = encrypted.slice(12);
  const keyBytes = base64urlDecode(keyB64);
  const cryptoKey = await crypto.subtle.importKey('raw', keyBytes.buffer as ArrayBuffer, 'AES-GCM', false, ['decrypt']);
  const plaintext = await crypto.subtle.decrypt({ name: 'AES-GCM', iv: new Uint8Array(iv) }, cryptoKey, ciphertext);
  return new TextDecoder().decode(plaintext);
}
