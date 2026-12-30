import { requestUrl, RequestUrlParam } from 'obsidian';
import type { PubObsSettings, RepoInfo, TokenResponse, FileEntry, DataFileListResponse, SkippedDataFile, FileVersion, Me } from './types';

// Sync payloads (vault CSS + rendered notes/assets) can run tens of MB
// uncompressed; gzip shrinks JSON/base64 text by roughly 60-80%.
async function gzipCompress(text: string): Promise<ArrayBuffer> {
  const stream = new Blob([text]).stream().pipeThrough(new CompressionStream('gzip'));
  return new Response(stream).arrayBuffer();
}

export interface SyncFile {
  path: string;
  md_content: string;
  encrypted_html: string;
  frontmatter: Record<string, unknown>;
  // The ver (git blob SHA) this vault last pulled or pushed for path; "" = new.
  base_ver: string;
}

export interface SyncAsset {
  path: string;       // repo-relative path (e.g. attachments/diagram.png)
  content: string;    // base64-encoded binary
}

export interface SyncDataFile {
  path: string;    // repo-relative path
  content: string; // raw text — not base64, not encrypted
  base_ver: string; // as SyncFile.base_ver
}

export interface SyncDeletedPath {
  path: string;
  base_ver: string; // as SyncFile.base_ver
}

// Assets carry no base_ver: the server applies them last-writer-wins.
// deleted_paths is the object form for native repos and plain strings
// otherwise (backends that predate native storage only accept strings).
export interface SyncPayload {
  versioned: true;
  files: SyncFile[];
  assets: SyncAsset[];
  data_files: SyncDataFile[];
  deleted_paths: SyncDeletedPath[] | string[];
}

// skipped_paths is optional in the type even though the current backend
// always includes it: a plugin can be updated ahead of its backend, and a
// backend predating data-file sync returns a response with no such key at
// all. Making it required wouldn't make it present at runtime — it would
// just delete the type-level reminder, at the one call site that needs it,
// that the field can be absent. seq is present only for native repos, where
// commit_sha is the same number as a string.
export interface SyncResult {
  commit_sha: string;
  seq?: number;
  note_keys?: Record<string, string>;
  skipped_paths?: SkippedDataFile[];
}

/** URL-encode each path segment so Cyrillic/spaces survive routing intact. */
export function encodeNotePath(notePath: string): string {
  return notePath.split('/').map(encodeURIComponent).join('/');
}

export class BackendClient {
  constructor(private settings: PubObsSettings, private saveSettings: () => Promise<void>) {}

  private get baseUrl(): string {
    return this.settings.backendUrl.replace(/\/$/, '');
  }

  private isTokenExpired(): boolean {
    if (!this.settings.accessToken) return true;
    const nowSec = Math.floor(Date.now() / 1000);
    return this.settings.tokenExpiresAt - nowSec < 60;
  }

  async ensureFreshToken(): Promise<void> {
    if (!this.isTokenExpired()) return;
    if (!this.settings.refreshToken) throw new Error('Not authenticated');

    const resp = await requestUrl({
      url: `${this.baseUrl}/auth/refresh`,
      method: 'POST',
      contentType: 'application/json',
      body: JSON.stringify({ refresh_token: this.settings.refreshToken }),
      throw: false,
    });
    if (resp.status !== 200) throw new Error('Token refresh failed');

    this.applyTokens(resp.json as TokenResponse);
    await this.saveSettings();
  }

  applyTokens(data: TokenResponse): void {
    this.settings.accessToken = data.access_token;
    this.settings.refreshToken = data.refresh_token;
    this.settings.tokenExpiresAt = Math.floor(Date.now() / 1000) + data.expires_in;
  }

  private async request<T>(params: RequestUrlParam & { url: string }): Promise<T> {
    await this.ensureFreshToken();
    const resp = await requestUrl({
      ...params,
      headers: {
        ...(params.headers ?? {}),
        Authorization: `Bearer ${this.settings.accessToken}`,
      },
      throw: false,
    });
    // No content, so nothing to parse.
    if (resp.status === 204) return undefined as T;
    let body: unknown;
    try {
      body = resp.json;
    } catch {
      // Non-JSON body — Pentaflake itself always responds with JSON (including
      // its own intentional error statuses, e.g. a 502 it returns when it
      // fails to read a repo's local git state — that case would show up as
      // a normal, specific error message below, not here). Reaching this
      // branch means something in front of Pentaflake (or Pentaflake not running at
      // all) returned a non-JSON error page instead — e.g. a reverse-proxy
      // rejection (payload too large, gateway timeout) or the backend being
      // unreachable. The status code alone doesn't tell us which, so avoid
      // guessing a single specific cause here.
      const err = new Error(
        `Server returned a non-JSON response (HTTP ${resp.status}). ` +
        'This usually means the request did not reach a running Pentaflake backend ' +
        '(e.g. a proxy/gateway rejection or timeout, or the backend being down) ' +
        'rather than an error Pentaflake itself reported.'
      );
      // Carry the status exactly as the JSON error branch below does. Callers
      // branch on `.status`, and its absence here is not a detail: a backend
      // that predates an endpoint falls through to the static file server and
      // answers with a plain-text "404 page not found", landing in *this*
      // branch — so a caller's `status === 404` degrade-quietly guard could
      // never fire and the user got an alarming "your backend is down" notice
      // instead.
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      (err as any).status = resp.status;
      throw err;
    }

    if (resp.status >= 400) {
      const msg = (body as { error?: string })?.error ?? `HTTP ${resp.status}`;
      const err = new Error(msg);
      (err as any).status = resp.status;
      // The full JSON error body, for callers that need more than the
      // message (e.g. the conflicting paths of a sync 409).
      (err as any).body = body;
      throw err;
    }
    return body as T;
  }

  async createRepo(name: string): Promise<{ id: string; name: string }> {
    return this.request({
      url: `${this.baseUrl}/api/admin/repos`,
      method: 'POST',
      contentType: 'application/json',
      body: JSON.stringify({ name }),
    });
  }

  // Changes the name only: git settings go back unchanged, and blank
  // credentials keep the stored ones (see canRename).
  async updateRepo(repo: RepoInfo, name: string): Promise<void> {
    await this.request({
      url: `${this.baseUrl}/api/admin/repos/${repo.id}`,
      method: 'PUT',
      contentType: 'application/json',
      body: JSON.stringify({
        name,
        // A project moved from git to Pentaflake storage still lists its old
        // remote, which the server refuses to take back.
        remote_url: repo.content_backend === 'native' ? '' : repo.remote_url,
        default_branch: repo.default_branch,
        username: '',
        password: '',
      }),
    });
  }

  async setGuestAccess(repoId: string, allow: boolean): Promise<void> {
    await this.request({
      url: `${this.baseUrl}/api/admin/repos/${repoId}/guest-access`,
      method: 'PUT',
      contentType: 'application/json',
      body: JSON.stringify({ allow_guest: allow }),
    });
  }

  async getMe(): Promise<Me> {
    return this.request({ url: `${this.baseUrl}/api/me` });
  }

  async listRepos(): Promise<RepoInfo[]> {
    return this.request({ url: `${this.baseUrl}/api/repos` });
  }

  async upsertFolderMapping(repoId: string, vaultFolder: string, subfolder: string): Promise<void> {
    await this.request({
      url: `${this.baseUrl}/api/me/folder-mappings/${repoId}`,
      method: 'PUT',
      contentType: 'application/json',
      body: JSON.stringify({ vault_folder: vaultFolder, subfolder }),
    });
  }

  async exchangeToken(code: string, codeVerifier: string): Promise<TokenResponse> {
    const resp = await requestUrl({
      url: `${this.baseUrl}/auth/token`,
      method: 'POST',
      contentType: 'application/json',
      body: JSON.stringify({ code, code_verifier: codeVerifier }),
      throw: false,
    });
    if (resp.status !== 200) throw new Error('Token exchange failed');
    return resp.json as TokenResponse;
  }

  // A 409 (stale base_ver) rejects with .status 409 and .body
  // {error: "conflict", paths: [...]}; nothing was written server-side.
  async sync(repoId: string, payload: SyncPayload): Promise<SyncResult> {
    const body = await gzipCompress(JSON.stringify(payload));
    return this.request({
      url: `${this.baseUrl}/api/repos/${repoId}/sync`,
      method: 'POST',
      contentType: 'application/json',
      headers: { 'Content-Encoding': 'gzip' },
      body,
    });
  }

  async listFiles(repoId: string): Promise<FileEntry[]> {
    return this.request({ url: `${this.baseUrl}/api/repos/${repoId}/files` });
  }

  async listDataFiles(repoId: string, exts: string[], maxBytes: number): Promise<DataFileListResponse> {
    const q = `ext=${encodeURIComponent(exts.join(','))}&max_bytes=${maxBytes}`;
    return this.request({ url: `${this.baseUrl}/api/repos/${repoId}/data-files?${q}` });
  }

  // Versions in which path changed, newest first; before pages back.
  async fileHistory(repoId: string, path: string, before?: number): Promise<FileVersion[]> {
    const q = `path=${encodeURIComponent(path)}${before ? `&before=${before}` : ''}`;
    return this.request({ url: `${this.baseUrl}/api/repos/${repoId}/history?${q}` });
  }

  // The file as it was in snapshot seq. The response is the raw file, so it
  // does not go through request(), which parses JSON.
  async readVersion(repoId: string, seq: number, path: string): Promise<string> {
    await this.ensureFreshToken();
    const resp = await requestUrl({
      url: `${this.baseUrl}/api/repos/${repoId}/snapshots/${seq}/files/${encodeNotePath(path)}`,
      headers: { Authorization: `Bearer ${this.settings.accessToken}` },
      throw: false,
    });
    if (resp.status === 200) return resp.text;
    let body: unknown;
    try { body = resp.json; } catch { body = undefined; }
    const msg = (body as { error?: string } | undefined)?.error ?? `HTTP ${resp.status}`;
    throw Object.assign(new Error(msg), { status: resp.status, body });
  }

  // getNoteKey mints (or fetches the already-minted) backend-authoritative
  // key for a note WITHOUT touching its shared_publicly state — used to
  // learn a brand-new note's key before it can be encrypted for the main
  // sync request, a chicken-and-egg problem /share can't solve (its
  // "restricted" mode never returns a key; its "public" mode would
  // incorrectly make the note public just to learn one).
  async getNoteKey(repoId: string, notePath: string): Promise<string> {
    const resp = await this.request<{ key: string }>({
      url: `${this.baseUrl}/api/repos/${repoId}/notes/${encodeNotePath(notePath)}/key`,
      method: 'POST',
    });
    return resp.key;
  }

  async shareNote(
    repoId: string, notePath: string, mode: 'restricted' | 'public',
  ): Promise<{ shared: boolean; path: string; key?: string }> {
    return this.request({
      url: `${this.baseUrl}/api/repos/${repoId}/notes/${encodeNotePath(notePath)}/share`,
      method: 'POST',
      contentType: 'application/json',
      body: JSON.stringify({ mode }),
    });
  }

  async setGitCredential(
    repoId: string, opts: { username: string; token: string },
  ): Promise<void> {
    // Commit name/email are derived from the account server-side, so they
    // are not sent from the plugin.
    await this.request({
      url: `${this.baseUrl}/api/repos/${repoId}/git-credential`,
      method: 'PUT',
      contentType: 'application/json',
      body: JSON.stringify({ username: opts.username, token: opts.token }),
    });
  }

  // getGitCredentialStatus reports whether the caller has a credential
  // configured for this repo and its last verification status. The token
  // itself is never returned by the backend.
  async getGitCredentialStatus(
    repoId: string,
  ): Promise<{ configured: boolean; verify_status: string }> {
    return this.request<{ configured: boolean; verify_status: string }>({
      url: `${this.baseUrl}/api/repos/${repoId}/git-credential`,
      method: 'GET',
    });
  }

  async deleteGitCredential(repoId: string): Promise<void> {
    await this.request({
      url: `${this.baseUrl}/api/repos/${repoId}/git-credential`,
      method: 'DELETE',
    });
  }

  async verifyGitCredential(repoId: string): Promise<{ status: string }> {
    return this.request({
      url: `${this.baseUrl}/api/repos/${repoId}/git-credential/verify`,
      method: 'POST',
      contentType: 'application/json',
      body: JSON.stringify({}),
    });
  }
}
