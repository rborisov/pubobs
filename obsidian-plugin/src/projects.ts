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
