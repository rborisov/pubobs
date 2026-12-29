export interface PubObsSettings {
  backendUrl: string;
  accessToken: string;
  refreshToken: string;
  tokenExpiresAt: number; // Unix seconds; 0 = not set
  repoMappings: Record<string, RepoMapping>; // repoId → mapping
  pullSHAs: Record<string, Record<string, string>>; // repoId → filePath → sha
  syncHashes: Record<string, Record<string, string>>; // repoId → repoPath → content hash
  // repoId → repoPath → base64url-encoded AES-GCM key. Purely a local
  // performance cache of the backend-authoritative key (see
  // GetOrCreateNoteKey/SetNoteShared server-side) — never the source of
  // truth. Always overwritten with whatever the server most recently
  // returned (sync response or a dedicated key fetch), never the reverse,
  // so a server-side rotation (e.g. via unshare) is always picked up.
  noteKeys: Record<string, Record<string, string>>;
  // Comma-separated extension allowlist for data files — non-note repo files
  // synced verbatim in both directions. See src/datafiles.ts.
  dataFileExtensions: string;
  // Per-file size cap in MB. The backend clamps this to its own hard ceiling
  // (gitcache.MaxDataFileBytes, 25 MB); this setting can only lower it.
  dataFileMaxMB: number;
  // Whether the history tab moves to whichever note is opened, or stays on the
  // one it was opened for.
  historyFollowsNote: boolean;
}

export interface RepoMapping {
  repoName: string;    // display name, fetched from /api/repos
  vaultFolder: string; // absolute vault path (e.g. "Notes/Published")
  subfolder: string;   // path prefix within repo (e.g. "" or "posts/")
  // Identity of the synced folder, mirrored in its .pubobs marker. Absent on
  // mappings that predate markers; generated on first verification.
  folderId?: string;
  // The signed-in account does not see this project. The folder and what was
  // synced are kept, for when an account that does signs in again.
  unavailable?: boolean;
  // Storage backend, refreshed from /api/repos. Absent = not known: a server
  // that predates the field, or not refreshed yet. Treated as git for the
  // credential UI, and as "not native" for the deletion format.
  contentBackend?: ContentBackend;
}

export type ContentBackend = 'git' | 'native';

export interface RepoInfo {
  id: string;
  name: string;
  remote_url: string;
  default_branch: string;
  content_backend?: ContentBackend; // absent on servers that predate native storage = 'git'
  role?: string;            // the caller's role on the project
  owner_user_id?: string | null;
  allow_guest?: boolean;    // readable without signing in
  head_seq?: number | null; // newest version stored by the server; absent for git projects and older servers
}

export interface Me {
  id: string;
  email?: string;
  is_instance_admin: boolean;
  is_admin?: boolean;
  features?: string[];      // absent on older servers
}

export interface TokenResponse {
  access_token: string;
  refresh_token: string;
  expires_in: number; // seconds
}

export interface FileVersion {
  seq: number;
  kind: 'added' | 'modified' | 'deleted';
  author_name: string;
  message: string;
  created_at: string;
}

export interface FileEntry {
  path: string;    // repo-relative path (e.g. "notes/foo.md")
  content: string; // raw markdown content
  sha: string;     // git blob SHA for deduplication
}

export interface DataFileEntry {
  path: string;    // repo-relative path (e.g. "data/table.csv")
  content: string; // raw text content, byte-exact
  sha: string;     // git blob SHA for deduplication
  size: number;    // bytes
}

export interface SkippedDataFile {
  path: string;
  size: number;
  reason: 'too_large' | 'not_utf8';
}

export interface DataFileListResponse {
  files: DataFileEntry[];
  skipped: SkippedDataFile[];
}

export const DEFAULT_SETTINGS: PubObsSettings = {
  backendUrl: '',
  accessToken: '',
  refreshToken: '',
  tokenExpiresAt: 0,
  repoMappings: {},
  pullSHAs: {},
  syncHashes: {},
  noteKeys: {},
  dataFileExtensions: 'base, csv, json, yaml, yml',
  dataFileMaxMB: 5,
  historyFollowsNote: false,
};
