const mockRequestUrl = jest.fn();
jest.mock('obsidian', () => ({ requestUrl: (...a: any[]) => mockRequestUrl(...a) }));

import { canCreate, canEdit, canRename, createLinkedProject, shareCopiedText } from '../src/projects';
import { BackendClient } from '../src/client';
import { DEFAULT_SETTINGS } from '../src/types';
import type { Me, RepoInfo } from '../src/types';

const me = (over: Partial<Me> = {}): Me => ({ id: 'u1', is_instance_admin: false, ...over });
const repo = (over: Partial<RepoInfo> = {}): RepoInfo =>
  ({ id: 'r1', name: 'Wiki', remote_url: '', default_branch: 'main', content_backend: 'native', ...over });
const git = repo({ content_backend: 'git', remote_url: 'https://x.test/r.git' });

describe('project permissions', () => {
  it('canCreate: instance admin or user admin', () => {
    expect(canCreate(me({ is_instance_admin: true }))).toBe(true);
    expect(canCreate(me({ is_admin: true }))).toBe(true);
    expect(canCreate(me())).toBe(false);
  });
  it('canEdit mirrors the server rule', () => {
    expect(canEdit(me({ is_instance_admin: true }), repo())).toBe(true);
    expect(canEdit(me(), repo({ owner_user_id: 'u1' }))).toBe(true);
    expect(canEdit(me({ is_admin: true }), repo({ role: 'admin' }))).toBe(true);
    expect(canEdit(me(), repo({ role: 'admin' }))).toBe(false);
    expect(canEdit(me({ is_admin: true }), repo({ role: 'editor' }))).toBe(false);
  });
  it('canRename needs the server fix for git projects', () => {
    const admin = me({ is_instance_admin: true });
    expect(canRename(admin, repo())).toBe(true);
    expect(canRename(admin, git)).toBe(false);
    expect(canRename({ ...admin, features: ['keeps_blank_git_credentials'] }, git)).toBe(true);
    expect(canRename(me(), repo())).toBe(false);
  });
});

describe('project requests', () => {
  const client = new BackendClient(
    { ...DEFAULT_SETTINGS, backendUrl: 'http://localhost:8080', accessToken: 't', tokenExpiresAt: Date.now() },
    async () => {},
  );
  const sent = async (call: () => Promise<unknown>) => {
    mockRequestUrl.mockReset();
    mockRequestUrl.mockResolvedValue({ status: 200, get json() { return {}; }, text: '' });
    await call();
    const p = mockRequestUrl.mock.calls[0][0];
    return [p.method, p.url.replace('http://localhost:8080', ''), JSON.parse(p.body)];
  };

  it('creates with a name only', async () => {
    expect(await sent(() => client.createRepo('New'))).toEqual(['POST', '/api/admin/repos', { name: 'New' }]);
  });
  it('renames without touching git settings', async () => {
    expect(await sent(() => client.updateRepo(git, 'Renamed'))).toEqual(['PUT', '/api/admin/repos/r1', {
      name: 'Renamed', remote_url: 'https://x.test/r.git', default_branch: 'main', username: '', password: '',
    }]);
  });
  it('sends no remote for a project stored in Pentaflake', async () => {
    const [, , body] = await sent(() => client.updateRepo(repo({ remote_url: 'https://x.test/old.git' }), 'Renamed'));
    expect(body.remote_url).toBe('');
  });
  it('sets guest access', async () => {
    expect(await sent(() => client.setGuestAccess('r1', true)))
      .toEqual(['PUT', '/api/admin/repos/r1/guest-access', { allow_guest: true }]);
  });
  it('accepts the empty 204 answer', async () => {
    mockRequestUrl.mockReset();
    mockRequestUrl.mockResolvedValue({ status: 204, get json(): unknown { throw new SyntaxError('empty'); }, text: '' });
    await expect(client.setGuestAccess('r1', false)).resolves.toBeUndefined();
  });
});

describe('createLinkedProject', () => {
  const deps = () => {
    const calls: string[] = [];
    return {
      calls,
      check: jest.fn(async (_f: string) => ({ ok: true }) as { ok: true } | { ok: false; reason: string }),
      create: jest.fn(async (name: string) => { calls.push(`create ${name}`); return { id: 'r9' }; }),
      refresh: jest.fn(async () => { calls.push('refresh'); }),
      claim: jest.fn(async (id: string, folder: string) => { calls.push(`claim ${id} ${folder}`); return { ok: true } as { ok: true } | { ok: false; reason: string }; }),
    };
  };

  it('creates, then links the folder', async () => {
    const d = deps();
    expect(await createLinkedProject(d, 'Fleet', 'Notes/Fleet')).toEqual({ created: true });
    expect(d.calls).toEqual(['create Fleet', 'refresh', 'claim r9 Notes/Fleet']);
  });
  it('creates nothing when the folder cannot be linked', async () => {
    const d = deps();
    d.check.mockResolvedValue({ ok: false, reason: 'folder does not exist' });
    expect(await createLinkedProject(d, 'Fleet', 'Fle')).toEqual({ created: false, reason: 'folder does not exist' });
    expect(d.calls).toEqual([]);
  });
  it('says the project exists when linking fails afterwards', async () => {
    const d = deps();
    d.claim.mockResolvedValue({ ok: false, reason: 'no space' });
    expect(await createLinkedProject(d, 'Fleet', 'F')).toEqual({ created: true, unlinked: 'no space' });
    d.refresh.mockRejectedValue(new Error('offline'));
    expect(await createLinkedProject(d, 'Fleet', 'F')).toEqual({ created: true, unlinked: 'offline' });
  });
});

describe('the notice after copying a share link', () => {
  it('says who can open it', () => {
    expect(shareCopiedText(true)).toContain('anyone with it can open the note');
    expect(shareCopiedText(false)).toContain('only project members can open it');
    expect(shareCopiedText(false)).toContain('Guest access is off');
  });
  it('claims nothing when that is not known', () => {
    expect(shareCopiedText(undefined)).toBe('Pentaflake: share link copied to clipboard');
  });
});
