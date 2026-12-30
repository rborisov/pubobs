// Who may do what with a project. Mirrors the server's checks so the settings
// only offer what will be accepted. No Obsidian imports.
import type { Me, RepoInfo } from './types';

export function canCreate(me: Me): boolean {
  return me.is_instance_admin || !!me.is_admin;
}

export function canEdit(me: Me, repo: RepoInfo): boolean {
  return me.is_instance_admin
    || repo.owner_user_id === me.id
    || (!!me.is_admin && repo.role === 'admin');
}

export function canRename(me: Me, repo: RepoInfo): boolean {
  if (!canEdit(me, repo)) return false;
  // An older server would erase a git project's saved password on rename.
  return repo.content_backend === 'native' || !!me.features?.includes('keeps_blank_git_credentials');
}

type Linked = { ok: true } | { ok: false; reason: string };

export interface CreateDeps {
  check(folder: string): Promise<Linked>;
  create(name: string): Promise<{ id: string }>;
  refresh(): Promise<void>;
  claim(id: string, folder: string): Promise<Linked>;
}

export type Created =
  | { created: false; reason: string }
  | { created: true; unlinked?: string };

/**
 * Creates a project and links it to folder. A folder that cannot be linked is
 * found out first, so no unlinked project is left behind. Throws only while
 * nothing has been created.
 */
export async function createLinkedProject(deps: CreateDeps, name: string, folder: string): Promise<Created> {
  const usable = await deps.check(folder);
  if (!usable.ok) return { created: false, reason: usable.reason };
  const { id } = await deps.create(name);
  try {
    await deps.refresh();
    const linked = await deps.claim(id, folder);
    return linked.ok ? { created: true } : { created: true, unlinked: linked.reason };
  } catch (e) {
    return { created: true, unlinked: e instanceof Error ? e.message : String(e) };
  }
}

/** allowGuest is undefined when the server could not be asked. */
export function shareCopiedText(allowGuest: boolean | undefined): string {
  const copied = 'Pentaflake: share link copied to clipboard';
  if (allowGuest === undefined) return copied;
  return allowGuest
    ? `${copied} — anyone with it can open the note`
    : `${copied} — only project members can open it. Guest access is off for this project.`;
}
