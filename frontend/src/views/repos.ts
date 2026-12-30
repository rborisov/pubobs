import { storageBadge, isNative, openMigrateDialog } from './native';
import { downloadRepoBackup, listRepos, createRepo, deleteRepo, importRepo, setRepoGuestAccess, type Repo, type Me } from '../api';

export async function reposView(me: Me): Promise<HTMLElement> {
  const wrap = document.createElement('div');
  wrap.style.cssText = 'max-width:900px;margin:0 auto;padding:32px 24px;font-family:system-ui,sans-serif';

  let repos: Repo[];
  try {
    repos = await listRepos();
  } catch (e: unknown) {
    wrap.appendChild(errEl(e));
    return wrap;
  }

  // Header row
  const header = document.createElement('div');
  header.style.cssText = 'display:flex;align-items:center;margin-bottom:24px';
  const title = document.createElement('h2');
  title.style.cssText = 'margin:0;font-size:1.25rem;flex:1';
  title.textContent = 'Repos';
  header.appendChild(title);
  wrap.appendChild(header);

  // Table
  const tableWrap = document.createElement('div');
  wrap.appendChild(tableWrap);
  renderTable(tableWrap, repos, me);

  // Create form area
  const formWrap = document.createElement('div');
  wrap.appendChild(formWrap);

  if (me.is_instance_admin || me.is_admin) {
    const newBtn = mkBtn('+ New repo', 'primary');
    header.appendChild(newBtn);
    newBtn.addEventListener('click', () => {
      if (formWrap.firstChild) {
        formWrap.innerHTML = '';
        return;
      }
      formWrap.appendChild(
        repoForm(null, async data => {
          await createRepo(data);
          repos = await listRepos();
          renderTable(tableWrap, repos, me);
          formWrap.innerHTML = '';
        }, () => { formWrap.innerHTML = ''; })
      );
    });
  }

  return wrap;
}

function renderTable(container: HTMLElement, repos: Repo[], me: Me): void {
  container.innerHTML = '';

  if (repos.length === 0) {
    const p = document.createElement('p');
    p.style.color = 'var(--muted)';
    p.textContent = 'No repos yet. Click "+ New repo" to create one.';
    container.appendChild(p);
    return;
  }

  const table = document.createElement('table');
  table.innerHTML = `<thead><tr>
    <th>Name</th><th>Storage</th><th>Remote</th><th>Branch</th><th>Owner</th>
    <th title="Whether this server currently has a local working copy of the repo (created automatically the first time it's synced, browsed, or imported).">Status</th>
    <th>Guest</th><th></th>
  </tr></thead>`;

  const tbody = document.createElement('tbody');

  for (const repo of repos) {
    const row = document.createElement('tr');
    row.dataset['id'] = repo.id;

    const canManage = me.is_instance_admin || repo.role === 'admin';

    const nameCell = document.createElement('td');
    const link = document.createElement('a');
    link.href = `#/read/${repo.id}`;
    link.title = 'Browse this repo\u2019s pages';
    link.style.fontWeight = '500';
    link.textContent = repo.name;
    nameCell.appendChild(link);

    const native = isNative(repo);
    const storageCell = document.createElement('td');
    storageCell.appendChild(storageBadge(repo));

    const remoteCell = document.createElement('td');
    remoteCell.style.cssText = 'color:var(--muted);font-size:0.8rem;max-width:220px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap';
    remoteCell.title = native ? '' : repo.remote_url;
    remoteCell.textContent = native ? '—' : repo.remote_url;

    const branchCell = document.createElement('td');
    branchCell.textContent = native ? '—' : repo.default_branch;

    const ownerCell = document.createElement('td');
    ownerCell.style.cssText = 'color:var(--muted);font-size:0.8rem;max-width:180px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap';
    ownerCell.textContent = repo.owner_email ?? '—';
    ownerCell.title = repo.owner_email ?? 'No owner set';

    const statusCell = document.createElement('td');
    statusCell.textContent = native ? '—' : repo.is_cloned ? '● cloned' : '○ not cloned yet';
    statusCell.title = native ? 'Stored in Pentaflake; there is no git working copy.' : repo.is_cloned
      ? 'This server has a local working copy of the repo, ready to serve.'
      : 'No local copy yet — this happens automatically on first sync, browse, or Import.';
    statusCell.style.color = !native && repo.is_cloned ? 'var(--success)' : 'var(--muted)';

    const guestCell = document.createElement('td');
    if (canManage) {
      const guestBtn = mkBtn(repo.allow_guest ? 'On' : 'Off', repo.allow_guest ? 'toggle-on' : 'toggle-off');
      guestCell.appendChild(guestBtn);
      guestBtn.addEventListener('click', async () => {
        const next = !repo.allow_guest;
        guestBtn.disabled = true;
        try {
          await setRepoGuestAccess(repo.id, next);
          repo.allow_guest = next;
          guestBtn.textContent = next ? 'On' : 'Off';
          applyToggleStyle(guestBtn, next);
        } catch (e: unknown) {
          alert(e instanceof Error ? e.message : String(e));
        } finally {
          guestBtn.disabled = false;
        }
      });
    } else {
      guestCell.textContent = repo.allow_guest ? 'On' : 'Off';
      guestCell.style.color = repo.allow_guest ? 'var(--success)' : 'var(--muted)';
    }

    const actionsCell = document.createElement('td');
    actionsCell.style.whiteSpace = 'nowrap';

    if (canManage) {
      const editLink = document.createElement('a');
      editLink.href = `#/repos/${repo.id}`;
      editLink.textContent = 'Edit';
      editLink.title = 'Repository, storage, and access settings';
      editLink.style.cssText = 'color:var(--accent);text-decoration:underline;font-size:0.8rem;margin-right:8px';
      const importBtn = mkBtn('Import', 'link');
      importBtn.title = 'Scan the remote repo\u2019s existing markdown files and register them as notes in Pentaflake (useful if the repo already had notes before being added here, or after pushing changes outside the Obsidian plugin).';
      importBtn.style.marginRight = '8px';
      const delBtn = mkBtn('Delete', 'link-danger');
      actionsCell.appendChild(editLink);
      if (!native) actionsCell.appendChild(importBtn);
      if (native) {
        const backupBtn = mkBtn('Backup', 'link');
        backupBtn.title = 'Download a .zip backup of the current files';
        backupBtn.style.marginRight = '8px';
        backupBtn.addEventListener('click', async () => {
          backupBtn.disabled = true;
          backupBtn.textContent = 'Preparing…';
          try {
            await downloadRepoBackup(repo.id, repo.name);
          } catch (e: unknown) {
            alert(e instanceof Error ? e.message : String(e));
          } finally {
            backupBtn.textContent = 'Backup';
            backupBtn.disabled = false;
          }
        });
        actionsCell.appendChild(backupBtn);
      } else {
        const migrateBtn = mkBtn('Migrate to Pentaflake storage', 'link');
        migrateBtn.style.marginRight = '8px';
        migrateBtn.addEventListener('click', () => {
          openMigrateDialog(repo, () => {
            void listRepos().then(fresh => renderTable(container, fresh, me)).catch(e => alert(e instanceof Error ? e.message : String(e)));
          });
        });
        actionsCell.appendChild(migrateBtn);
      }
      actionsCell.appendChild(delBtn);

      importBtn.addEventListener('click', async () => {
        importBtn.textContent = 'Importing…';
        importBtn.disabled = true;
        try {
          const { imported } = await importRepo(repo.id);
          alert(`Imported ${imported} note(s) from git.`);
        } catch (e: unknown) {
          alert(e instanceof Error ? e.message : String(e));
        } finally {
          importBtn.textContent = 'Import';
          importBtn.disabled = false;
        }
      });

      delBtn.addEventListener('click', async () => {
        if (!confirm(`Delete repo "${repo.name}"?\n\nThis removes the repo from Pentaflake (the remote git repo is not affected).`)) return;
        try {
          await deleteRepo(repo.id);
          const fresh = await listRepos();
          renderTable(container, fresh, me);
        } catch (e: unknown) {
          alert(e instanceof Error ? e.message : String(e));
        }
      });
    }

    row.appendChild(nameCell);
    row.appendChild(storageCell);
    row.appendChild(remoteCell);
    row.appendChild(branchCell);
    row.appendChild(ownerCell);
    row.appendChild(statusCell);
    row.appendChild(guestCell);
    row.appendChild(actionsCell);
    tbody.appendChild(row);
  }

  table.appendChild(tbody);
  container.appendChild(table);
}

type RepoFormData = {
  name: string;
  remote_url: string;
  default_branch: string;
  username: string;
  password: string;
};

function repoForm(
  existing: Repo | null,
  onSave: (data: RepoFormData) => Promise<void>,
  onCancel: () => void,
): HTMLElement {
  const wrap = document.createElement('div');
  wrap.style.cssText =
    'background:var(--hover);border:1px solid var(--border);border-radius:8px;padding:20px;margin:12px 0';

  const heading = document.createElement('h3');
  heading.style.cssText = 'margin:0 0 16px;font-size:1rem;font-family:system-ui,sans-serif';
  heading.textContent = existing ? 'Edit repo' : 'New repo';
  wrap.appendChild(heading);

  const grid = document.createElement('div');
  grid.style.cssText = 'display:grid;grid-template-columns:1fr 1fr;gap:12px';

  const fields: Array<{ name: string; label: string; placeholder: string; type?: string; value?: string }> = [
    { name: 'name',           label: 'Name',              placeholder: 'my-blog',                          value: existing?.name ?? '' },
    { name: 'remote_url',     label: 'Remote URL (optional)', placeholder: 'https://github.com/user/repo.git', value: existing?.remote_url ?? '' },
    { name: 'default_branch', label: 'Default branch',    placeholder: 'main',                             value: existing?.default_branch ?? 'main' },
    { name: '_spacer',        label: '',                  placeholder: '' },
    { name: 'username',       label: 'Git username',      placeholder: existing ? 'leave blank to keep' : '' },
    { name: 'password',       label: 'Password / token',  placeholder: existing ? 'leave blank to keep' : '', type: 'password' },
  ];
  const gitOnly = new Set(['default_branch', '_spacer', 'username', 'password']);
  const gitOnlyEls: HTMLElement[] = [];

  for (const f of fields) {
    if (f.name === '_spacer') {
      const sp = document.createElement('div');
      gitOnlyEls.push(sp);
      grid.appendChild(sp);
      continue;
    }
    const label = document.createElement('label');
    label.style.cssText = 'font-family:system-ui,sans-serif;font-size:0.8rem;font-weight:500;color:var(--text)';
    label.textContent = f.label;
    const input = document.createElement('input');
    input.name = f.name;
    input.type = f.type ?? 'text';
    input.placeholder = f.placeholder;
    input.value = f.value ?? '';
    input.style.cssText =
      'display:block;width:100%;margin-top:4px;padding:6px 10px;' +
      'border:1px solid var(--border-strong);border-radius:4px;font-size:0.875rem';
    label.appendChild(input);
    if (gitOnly.has(f.name)) gitOnlyEls.push(label);
    grid.appendChild(label);
  }
  wrap.appendChild(grid);

  // Creating: an empty remote URL makes a repository stored in Pentaflake, which
  // has no remote, branch or credentials, so hide those fields.
  if (!existing) {
    const hint = document.createElement('div');
    hint.style.cssText = 'margin-top:10px;font-size:0.8rem;color:var(--muted)';
    hint.textContent = 'Leave the remote URL empty to create a repository stored in Pentaflake (recommended).';
    wrap.appendChild(hint);
    const urlInput = grid.querySelector('input[name="remote_url"]') as HTMLInputElement;
    const syncGit = (): void => {
      const show = urlInput.value.trim() !== '';
      for (const el of gitOnlyEls) el.style.display = show ? '' : 'none';
    };
    urlInput.addEventListener('input', syncGit);
    syncGit();
  }

  const footer = document.createElement('div');
  footer.style.cssText = 'margin-top:16px;display:flex;gap:8px;align-items:center';

  const saveBtn = mkBtn('Save', 'primary');
  const cancelBtn = mkBtn('Cancel', 'ghost');
  const errSpan = document.createElement('span');
  errSpan.style.cssText = 'color:var(--danger);font-size:0.8rem;display:none';

  footer.appendChild(saveBtn);
  footer.appendChild(cancelBtn);
  footer.appendChild(errSpan);
  wrap.appendChild(footer);

  cancelBtn.addEventListener('click', onCancel);

  saveBtn.addEventListener('click', async () => {
    const val = (n: string) =>
      (wrap.querySelector(`input[name="${n}"]`) as HTMLInputElement).value.trim();
    errSpan.style.display = 'none';
    saveBtn.disabled = true;
    saveBtn.textContent = 'Saving…';
    try {
      const remoteUrl = val('remote_url');
      if (!val('name')) throw new Error('Name is required');
      // Empty URL = native repo: send no git settings or credentials at all.
      await onSave(remoteUrl === ''
        ? { name: val('name'), remote_url: '', default_branch: '', username: '', password: '' }
        : {
            name: val('name'),
            remote_url: remoteUrl,
            default_branch: val('default_branch'),
            username: val('username'),
            password: val('password'),
          });
    } catch (e: unknown) {
      errSpan.textContent = e instanceof Error ? e.message : String(e);
      errSpan.style.display = 'inline';
      saveBtn.disabled = false;
      saveBtn.textContent = 'Save';
    }
  });

  return wrap;
}

function applyToggleStyle(b: HTMLButtonElement, on: boolean): void {
  b.style.cssText = on
    ? 'padding:2px 8px;background:transparent;color:var(--success);border:1px solid var(--success);border-radius:4px;cursor:pointer;font-size:0.75rem'
    : 'padding:2px 8px;background:var(--hover);color:var(--muted);border:1px solid var(--border-strong);border-radius:4px;cursor:pointer;font-size:0.75rem';
}

function mkBtn(text: string, variant: 'primary' | 'ghost' | 'link' | 'link-danger' | 'toggle-on' | 'toggle-off'): HTMLButtonElement {
  const b = document.createElement('button');
  b.textContent = text;
  if (variant === 'toggle-on' || variant === 'toggle-off') {
    applyToggleStyle(b, variant === 'toggle-on');
    return b;
  }
  const styles: Record<string, string> = {
    primary:
      'padding:8px 16px;background:var(--accent);color:var(--on-accent);border:none;border-radius:6px;cursor:pointer;font-size:0.875rem',
    ghost:
      'padding:8px 16px;background:none;border:1px solid var(--border-strong);border-radius:6px;cursor:pointer;font-size:0.875rem',
    link:
      'background:none;border:none;cursor:pointer;color:var(--accent);text-decoration:underline;font-size:0.8rem;padding:0',
    'link-danger':
      'background:none;border:none;cursor:pointer;color:var(--danger);text-decoration:underline;font-size:0.8rem;padding:0',
  };
  b.style.cssText = styles[variant];
  return b;
}

function errEl(e: unknown): HTMLElement {
  const p = document.createElement('p');
  p.style.cssText = 'color:var(--danger);font-family:system-ui,sans-serif';
  p.textContent = e instanceof Error ? e.message : String(e);
  return p;
}
