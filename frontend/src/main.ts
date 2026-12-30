import { markSvg } from './logo';
import { handleCallbackIfPresent, isAuthenticated, signOut } from './auth';
import { getMe, tokenStore, type Me } from './api';
import { register, start, navigate } from './router';
import { loginView } from './views/login';
import { reposView } from './views/repos';
import { repoDetailView } from './views/repo-detail';
import { usersView } from './views/users';
import { allowlistView } from './views/allowlist';
import { storageSettingsView } from './views/storage-settings';
import { dashboardView } from './views/dashboard';
import { readerListView } from './views/reader-list';
import { readerNoteView } from './views/reader-note';
import { groupsView } from './views/groups';

let currentUser: Me | null = null;

register('/login', () => loginView());
register('/repos', () => reposView(currentUser!));
register('/repos/:id', ({ id }) => repoDetailView(id));
register('/users', () => usersView(currentUser!));
register('/allowlist', () => allowlistView());
register('/storage', () => storageSettingsView());
register('/dashboard', () => dashboardView(currentUser!));
register('/groups', () => groupsView(currentUser!));
register('/read/:repoId', ({ repoId }) => readerListView(repoId, currentUser));
register('/read/:repoId/*', params => readerNoteView(params['repoId'], params['*'] ?? ''));
register('/', () => {
  navigate(isAuthenticated() ? '/dashboard' : '/login');
  return document.createElement('div');
});

async function boot(): Promise<void> {
  const app = document.getElementById('app')!;

  try {
    await handleCallbackIfPresent();
  } catch (e: unknown) {
    renderError(app, e instanceof Error ? e.message : String(e));
    return;
  }

  const isReaderRoute = location.hash.startsWith('#/read');

  if (!isAuthenticated() && !isReaderRoute) {
    navigate('/login');
    const content = document.createElement('div');
    content.id = 'content';
    app.appendChild(content);
    start(content);
    return;
  }

  // Reader routes (#/read/...) are reachable by anonymous guests, so they used
  // to skip this whole block — but that also meant an AUTHENTICATED user (e.g.
  // an admin who bookmarked, refreshed, or opened a reader link in a new tab)
  // never got their identity resolved or their nav rendered on a direct load,
  // leaving them stranded on the reader page with no way back to the admin
  // panel. Resolve identity (and render the nav) whenever a token is present,
  // reader route or not; only truly anonymous visitors skip it.
  if (isAuthenticated()) {
    try {
      currentUser = await getMe();
      renderNav(app, currentUser);

      if (!isReaderRoute && (!location.hash || location.hash === '#' || location.hash === '#/')) {
        navigate('/dashboard');
      }
    } catch {
      tokenStore.clear();
      if (!isReaderRoute) {
        navigate('/login');
        const content = document.createElement('div');
        content.id = 'content';
        app.appendChild(content);
        start(content);
        return;
      }
      // On a reader route, a stale/invalid token shouldn't block the page —
      // fall through and render it exactly as an anonymous guest would see it.
    }
  }

  const content = document.createElement('div');
  content.id = 'content';
  app.appendChild(content);
  start(content);
}

function renderNav(app: HTMLElement, me: Me): void {
  const nav = document.createElement('nav');
  // Styling lives in index.html's global <style> as .app-nav so a mobile
  // breakpoint can wrap the bar and hide the long email — inline styles here
  // couldn't be overridden by a media query without !important.
  nav.className = 'app-nav';

  const logoHtml = `
    <a href="#/dashboard" class="app-nav-brand">
      ${markSvg(32, 'solid')}
      <span class="app-nav-wordmark">
        pentaflake${me.is_instance_admin ? ' <span class="app-nav-role">admin</span>' : ''}
      </span>
    </a>`;

  if (me.is_instance_admin) {
    nav.innerHTML = `
      ${logoHtml}
      <div class="app-nav-divider"></div>
      <a href="#/repos" class="app-nav-link">Repos</a>
      <a href="#/users" class="app-nav-link">Users</a>
      <a href="#/allowlist" class="app-nav-link">Allowlist</a>
      <a href="#/storage" class="app-nav-link">Storage</a>
      <span class="app-nav-spacer" style="flex:1"></span>
      <button id="signout-btn" class="app-nav-signout">
        Sign out
      </button>
    `;
  } else if (me.is_admin) {
    nav.innerHTML = `
      ${logoHtml}
      <div class="app-nav-divider"></div>
      <a href="#/repos" class="app-nav-link">Repos</a>
      <a href="#/groups" class="app-nav-link">Groups</a>
      <a href="#/users" class="app-nav-link">Users</a>
      <span class="app-nav-spacer" style="flex:1"></span>
      <span class="app-nav-email">${esc(me.email)}</span>
      <button id="signout-btn" class="app-nav-signout">
        Sign out
      </button>
    `;
  } else {
    nav.innerHTML = `
      ${logoHtml}
      <div class="app-nav-divider"></div>
      <a href="#/dashboard" class="app-nav-link">My repos</a>
      <span class="app-nav-spacer" style="flex:1"></span>
      <span class="app-nav-email">${esc(me.email)}</span>
      <button id="signout-btn" class="app-nav-signout">
        Sign out
      </button>
    `;
  }

  nav.querySelector('#signout-btn')!.addEventListener('click', signOut);
  app.appendChild(nav);
}

function renderError(app: HTMLElement, msg: string): void {
  app.innerHTML = `
    <div style="max-width:480px;margin:120px auto;padding:0 24px;font-family:system-ui,sans-serif">
      <p style="color:var(--danger)">${msg}</p>
      <a href="/" style="color:var(--accent);font-size:0.875rem">Back to login</a>
    </div>
  `;
}

function esc(s: string): string {
  return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}

void boot();
