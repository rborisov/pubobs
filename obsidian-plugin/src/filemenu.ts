// Which Pentaflake entries a file's menu gets. No Obsidian imports.
import { isDataFilePath, parseDataFileExtensions } from './datafiles';
import type { PubObsSettings } from './types';

export type FileAction = 'sync-file' | 'sync-project' | 'share' | 'history';

export interface FileMenu {
  repoId: string;
  repoPath: string;
  actions: FileAction[];
}

/** null for a file outside every project folder. */
export function fileMenu(
  file: { path: string; extension: string }, settings: PubObsSettings,
): FileMenu | null {
  for (const [repoId, m] of Object.entries(settings.repoMappings)) {
    if (!m.vaultFolder || !file.path.startsWith(m.vaultFolder + '/')) continue;
    if (m.unavailable) return null;
    const relative = file.path.slice(m.vaultFolder.length + 1);
    const repoPath = m.subfolder ? `${m.subfolder.replace(/\/$/, '')}/${relative}` : relative;
    const note = file.extension === 'md';
    const synced = note || isDataFilePath(file.path, parseDataFileExtensions(settings.dataFileExtensions ?? ''));
    const actions: FileAction[] = [];
    if (synced) actions.push('sync-file');
    actions.push('sync-project');
    if (note && settings.syncHashes[repoId]?.[repoPath]) actions.push('share');
    if (synced && m.contentBackend !== 'git') actions.push('history');
    return { repoId, repoPath, actions };
  }
  return null;
}
