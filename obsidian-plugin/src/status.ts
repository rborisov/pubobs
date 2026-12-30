// What the sign on a project's folder says. No Obsidian imports.

export type Status = 'synced' | 'local' | 'remote' | 'both' | 'unknown';
export type Access = 'admin' | 'edit' | 'read' | 'unknown';
/** Whether the server's side of the comparison could be made. */
export type ServerCheck = 'ok' | 'offline' | 'unsupported';

export interface Sign {
  icon: string;
  color: string;
  border: string;
  label: string;
}

export function accessOf(role: string | undefined): Access {
  if (role === 'admin') return 'admin';
  if (role === 'editor') return 'edit';
  if (role === 'reader' || role === 'commentator') return 'read';
  return 'unknown';
}

export function statusOf(local: boolean, remote: boolean, server: ServerCheck): Status {
  if (local) return remote ? 'both' : 'local';
  if (remote) return 'remote';
  return server === 'offline' ? 'unknown' : 'synced';
}

const LOOK: Record<Status, [icon: string, color: string, words: string]> = {
  synced: ['check', 'var(--color-green)', 'Up to date'],
  local: ['arrow-up', 'var(--color-orange)', 'You have changes to send'],
  remote: ['arrow-down', 'var(--color-blue)', 'The server has a newer version'],
  both: ['arrow-up-down', 'var(--color-red)', 'Changed here and on the server'],
  unknown: ['help-circle', 'var(--text-faint)', 'Cannot check'],
};

const ACCESS: Record<Access, [border: string, words: string]> = {
  admin: ['1px solid currentColor', 'you are admin'],
  edit: ['1px solid transparent', 'you can edit'],
  read: ['1px dashed currentColor', 'read only'],
  unknown: ['1px solid transparent', ''],
};

export function signFor(status: Status, access: Access, server: ServerCheck, checked: string): Sign {
  const [icon, color, words] = LOOK[status];
  const [border, who] = ACCESS[access];
  const about = server === 'offline' ? 'server not checked (offline or signed out)'
    : server === 'unsupported' ? 'server changes cannot be checked'
      : checked;
  return { icon, color, border, label: ['Pentaflake: ' + words, who, about, 'click to sync'].filter(Boolean).join(' · ') };
}

/** True when the server's files differ from what this vault last had. */
export function remoteNewer(
  remote: Map<string, string>, // path → ver on the server
  skipped: Set<string>,        // paths the server did not list in full
  vers: Record<string, string>,
  local: Map<string, string>,  // path → ver of the local content
  tracked: (path: string) => boolean,
): boolean {
  for (const [path, ver] of remote) {
    if (tracked(path) && vers[path] !== ver && local.get(path) !== ver) return true;
  }
  // Deleted on the server but still here.
  return Object.keys(vers).some(p => tracked(p) && !remote.has(p) && !skipped.has(p) && local.has(p));
}

/** Paths changed or deleted here and not yet sent. */
export function unsentPaths(
  local: Map<string, { hash: string | undefined; ver: string | undefined }>, // path → content here
  synced: Record<string, string>, // path → hash last sent
  vers: Record<string, string>,
  tracked: (path: string) => boolean,
): string[] {
  const changed = [...local].filter(([p, h]) => synced[p] !== h.hash && vers[p] !== h.ver).map(([p]) => p);
  const deleted = Object.keys({ ...synced, ...vers }).filter(p => tracked(p) && !local.has(p));
  return [...changed, ...deleted];
}
