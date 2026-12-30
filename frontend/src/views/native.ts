// UI pieces for native (Pentaflake-stored) repositories: storage badge, the
// git -> native migration dialog, the bulk migration panel (instance admin),
// the backup download and the read-only versions list.
import {
  migrateRepoToNative, startMigrateJob, getLatestMigrateJob, getMigrateJob,
  listSnapshots, downloadRepoBackup, rebuildHistory,
  type MigrateOptions, type MigrateResult, type MigrateJob, type Snapshot, type User,
} from '../api';
import { createSpinner } from '../spinner';

export const DEFAULT_MAX_COMMITS = 500;
export const MAX_MAX_COMMITS = 5000;

export function isNative(repo: { content_backend?: string }): boolean {
  return repo.content_backend === 'native';
}

/** Small pill: "Pentaflake storage" (native) or "Git remote". Text only, no HTML. */
export function storageBadge(repo: { content_backend?: string }): HTMLElement {
  const native = isNative(repo);
  const b = document.createElement('span');
  b.textContent = native ? 'Pentaflake storage' : 'Git remote';
  b.style.cssText = 'display:inline-block;padding:1px 8px;border-radius:999px;font-size:0.72rem;font-weight:500;border:1px solid ' +
    (native ? 'var(--accent);background:transparent;color:var(--accent)' : 'var(--border-strong);background:transparent;color:var(--muted)');
  return b;
}

function btn(text: string, variant: 'primary' | 'ghost' | 'link'): HTMLButtonElement {
  const b = document.createElement('button');
  b.textContent = text;
  b.style.cssText = {
    primary: 'padding:8px 16px;background:var(--accent);color:var(--on-accent);border:none;border-radius:6px;cursor:pointer;font-size:0.875rem',
    ghost: 'padding:8px 16px;background:none;border:1px solid var(--border-strong);border-radius:6px;cursor:pointer;font-size:0.875rem',
    link: 'background:none;border:none;cursor:pointer;color:var(--accent);text-decoration:underline;font-size:0.8rem;padding:0',
  }[variant];
  return b;
}

function errStatus(e: unknown): number | undefined {
  return (e as { status?: number }).status;
}

function errText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

// ---- history options (shared by the dialog and the bulk panel) ----

export interface HistoryOptions {
  el: HTMLElement;
  get(): MigrateOptions;
  setDisabled(d: boolean): void;
}

export function historyOptions(): HistoryOptions {
  const el = document.createElement('div');
  el.style.cssText = 'display:flex;flex-direction:column;gap:8px;font-size:0.875rem;color:var(--text)';
  const name = `hist-${Math.random().toString(36).slice(2)}`;

  const mkRadio = (label: string, checked: boolean): { row: HTMLLabelElement; input: HTMLInputElement } => {
    const row = document.createElement('label');
    row.style.cssText = 'display:flex;align-items:center;gap:8px;cursor:pointer';
    const input = document.createElement('input');
    input.type = 'radio';
    input.name = name;
    input.checked = checked;
    row.appendChild(input);
    const span = document.createElement('span');
    span.textContent = label;
    row.appendChild(span);
    return { row, input };
  };

  const head = mkRadio('Current files only (fast)', true);
  const hist = mkRadio('Include history (last N commits)', false);
  el.appendChild(head.row);
  el.appendChild(hist.row);

  const nInput = document.createElement('input');
  nInput.type = 'number';
  nInput.min = '1';
  nInput.max = String(MAX_MAX_COMMITS);
  nInput.value = String(DEFAULT_MAX_COMMITS);
  nInput.style.cssText = 'width:80px;padding:4px 8px;border:1px solid var(--border-strong);border-radius:4px;font-size:0.875rem';
  hist.row.appendChild(nInput);
  const cap = document.createElement('span');
  cap.style.cssText = 'color:var(--muted);font-size:0.8rem';
  cap.textContent = `commits (max ${MAX_MAX_COMMITS})`;
  hist.row.appendChild(cap);

  const sync = (): void => { nInput.disabled = !hist.input.checked; };
  head.input.addEventListener('change', sync);
  hist.input.addEventListener('change', sync);
  sync();

  return {
    el,
    get(): MigrateOptions {
      if (!hist.input.checked) return { history: false, max_commits: 0 };
      let n = Math.floor(Number(nInput.value));
      if (!Number.isFinite(n) || n < 1) n = DEFAULT_MAX_COMMITS;
      return { history: true, max_commits: Math.min(n, MAX_MAX_COMMITS) };
    },
    setDisabled(d: boolean): void {
      head.input.disabled = d;
      hist.input.disabled = d;
      nInput.disabled = d || !hist.input.checked;
    },
  };
}

function summaryLines(r: MigrateResult): string[] {
  const lines = [`${r.snapshots} snapshot(s) and ${r.files} file(s) imported.`];
  if (r.history_commits !== undefined) lines.push(`${r.history_commits} history commit(s) replayed.`);
  const skipped = r.skipped_history_entries;
  if (skipped && skipped.total > 0) {
    const ex = skipped.examples.length ? ` e.g. ${skipped.examples.join(', ')}` : '';
    lines.push(`${skipped.total} historical entr${skipped.total === 1 ? 'y' : 'ies'} skipped (not representable in native storage).${ex}`);
  }
  if (r.comment_files_normalized > 0) lines.push(`${r.comment_files_normalized} comment file(s) normalized.`);
  return lines;
}

// ---- single-repo migration dialog ----

export function openMigrateDialog(repo: { id: string; name: string }, onDone: () => void): void {
  const overlay = document.createElement('div');
  overlay.style.cssText = 'position:fixed;inset:0;background:var(--overlay);display:flex;align-items:center;justify-content:center;z-index:1000;font-family:system-ui,sans-serif';
  const dlg = document.createElement('div');
  dlg.setAttribute('role', 'dialog');
  dlg.style.cssText = 'background:var(--surface);border-radius:10px;padding:24px;max-width:480px;width:calc(100% - 32px);box-shadow:0 10px 30px var(--shadow);font-size:0.875rem;color:var(--text)';
  overlay.appendChild(dlg);

  const h = document.createElement('h3');
  h.style.cssText = 'margin:0 0 12px;font-size:1.05rem;color:var(--text)';
  h.textContent = `Migrate "${repo.name}" to Pentaflake storage`;
  dlg.appendChild(h);

  const explain = document.createElement('p');
  explain.style.cssText = 'margin:0 0 14px;line-height:1.5';
  explain.textContent =
    'The git remote is never modified or deleted and stays as your backup. ' +
    'The repository is read-only for a short time while it is imported. ' +
    'Comment records are normalized during the import.';
  dlg.appendChild(explain);

  const opts = historyOptions();
  dlg.appendChild(opts.el);

  const status = document.createElement('div');
  status.style.cssText = 'margin-top:14px;line-height:1.5';
  dlg.appendChild(status);

  const footer = document.createElement('div');
  footer.style.cssText = 'margin-top:18px;display:flex;gap:8px;justify-content:flex-end';
  const cancelBtn = btn('Cancel', 'ghost');
  const confirmBtn = btn('Migrate', 'primary');
  footer.appendChild(cancelBtn);
  footer.appendChild(confirmBtn);
  dlg.appendChild(footer);

  // The caller's view must refresh after a success, and after any failure
  // that may have left the server in a changed state (timeout, 5xx, 409...),
  // but not after a plain request-validation error (400).
  const onHashChange = (): void => overlay.remove();
  const close = (): void => {
    window.removeEventListener('hashchange', onHashChange);
    overlay.remove();
  };
  window.addEventListener('hashchange', onHashChange);
  let needsRefresh = false;
  cancelBtn.addEventListener('click', () => { close(); if (needsRefresh) onDone(); });

  confirmBtn.addEventListener('click', async () => {
    confirmBtn.disabled = true;
    cancelBtn.disabled = true;
    opts.setDisabled(true);
    status.style.color = 'var(--muted)';
    status.innerHTML = '';
    const row = document.createElement('div');
    row.style.cssText = 'display:flex;align-items:center;gap:8px';
    row.appendChild(createSpinner(16));
    const label = document.createElement('span');
    label.textContent = 'Migrating… this can take several minutes. Keep this page open.';
    row.appendChild(label);
    status.appendChild(row);
    try {
      const res = await migrateRepoToNative(repo.id, opts.get());
      needsRefresh = true;
      status.innerHTML = '';
      status.style.color = 'var(--success)';
      const ok = document.createElement('div');
      ok.style.fontWeight = '600';
      ok.textContent = 'Migration complete.';
      status.appendChild(ok);
      for (const line of summaryLines(res)) {
        const d = document.createElement('div');
        d.textContent = line;
        status.appendChild(d);
      }
      confirmBtn.style.display = 'none';
      cancelBtn.textContent = 'Close';
      cancelBtn.disabled = false;
    } catch (e: unknown) {
      status.innerHTML = '';
      status.style.color = 'var(--danger)';
      status.textContent = errText(e);
      if (errStatus(e) !== 400) needsRefresh = true;
      confirmBtn.disabled = false;
      confirmBtn.textContent = 'Try again';
      cancelBtn.disabled = false;
      opts.setDisabled(false);
    }
  });

  document.body.appendChild(overlay);
}

// ---- backup download ----

/** Wires a button to download the repo's export.zip; shows errors inline in `errEl`. */
export function wireBackupButton(button: HTMLButtonElement, errEl: HTMLElement, repo: { id: string; name: string }): void {
  const original = button.textContent ?? 'Download backup (.zip)';
  button.addEventListener('click', async () => {
    errEl.style.display = 'none';
    button.disabled = true;
    button.textContent = 'Preparing backup…';
    try {
      await downloadRepoBackup(repo.id, repo.name);
    } catch (e: unknown) {
      errEl.textContent = errText(e);
      errEl.style.display = 'block';
    } finally {
      button.disabled = false;
      button.textContent = original;
    }
  });
}

// ---- history rebuild ----

/** Wires a button that rebuilds version history; the outcome goes to `msgEl`. */
export function wireRebuildButton(button: HTMLButtonElement, msgEl: HTMLElement, repoId: string): void {
  const original = button.textContent ?? 'Rebuild history';
  button.title = 'Recreate the version history from stored data. Use it after restoring the database, or if history looks incomplete.';
  button.addEventListener('click', async () => {
    button.disabled = true;
    button.textContent = 'Rebuilding…';
    msgEl.style.display = 'none';
    try {
      const res = await rebuildHistory(repoId);
      msgEl.style.color = 'var(--success)';
      msgEl.textContent = `Read ${res.read} version(s), restored ${res.restored}.`;
    } catch (e: unknown) {
      msgEl.style.color = 'var(--danger)';
      msgEl.textContent = errText(e);
    } finally {
      msgEl.style.display = 'block';
      button.disabled = false;
      button.textContent = original;
    }
  });
}

// ---- read-only versions list ----

// onLoaded, if given, receives the number of versions listed once they load
// (not called when the list fails to load).
export function versionsSection(repoId: string, users: User[], onLoaded?: (count: number) => void): HTMLElement {
  const sec = document.createElement('div');
  sec.style.cssText = 'background:var(--surface);border:1px solid var(--border);border-radius:8px;padding:16px;margin-bottom:24px;font-size:0.875rem';
  const h = document.createElement('div');
  h.style.cssText = 'font-weight:600;color:var(--muted);margin-bottom:8px';
  h.textContent = 'Versions';
  sec.appendChild(h);
  const body = document.createElement('div');
  body.style.color = 'var(--muted)';
  body.textContent = 'Loading…';
  sec.appendChild(body);

  listSnapshots(repoId, 20).then((rows: Snapshot[]) => {
    body.innerHTML = '';
    onLoaded?.(rows.length);
    if (rows.length === 0) {
      body.textContent = 'No versions yet.';
      return;
    }
    const table = document.createElement('table');
    table.innerHTML = '<thead><tr><th>#</th><th>Author</th><th>Date</th><th>Message</th></tr></thead>';
    const tbody = document.createElement('tbody');
    for (const s of rows.slice().sort((a, b) => b.seq - a.seq).slice(0, 20)) {
      const tr = document.createElement('tr');
      const author = users.find(u => u.id === s.author);
      const cells = [
        String(s.seq),
        author ? (author.name || author.email) : (s.author || '—'),
        new Date(s.created_at).toLocaleString(),
        s.message,
      ];
      for (const c of cells) {
        const td = document.createElement('td');
        td.textContent = c;
        tr.appendChild(td);
      }
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    body.appendChild(table);
  }).catch((e: unknown) => {
    body.innerHTML = '';
    body.style.color = 'var(--danger)';
    body.textContent = errText(e);
  });
  return sec;
}

// ---- bulk migration panel (instance admin; lives on the Storage page) ----

const POLL_MS = 3000;

export function bulkMigratePanel(): HTMLElement {
  const panel = document.createElement('div');
  panel.style.cssText = 'background:var(--hover);border:1px solid var(--border);border-radius:8px;padding:16px;margin-top:32px;font-size:0.875rem;color:var(--text)';

  const h = document.createElement('h3');
  h.style.cssText = 'font-size:1rem;margin:0 0 8px';
  h.textContent = 'Migrate git repositories to Pentaflake storage';
  panel.appendChild(h);

  const p = document.createElement('p');
  p.style.cssText = 'margin:0 0 12px;color:var(--muted);line-height:1.5';
  p.textContent =
    'Imports every repository that still uses a git remote into Pentaflake storage, one after another, in the background. ' +
    'Remotes are never modified or deleted. Each repository is read-only while it is imported; comment records are normalized.';
  panel.appendChild(p);

  const opts = historyOptions();
  panel.appendChild(opts.el);

  const actions = document.createElement('div');
  actions.style.cssText = 'margin-top:12px;display:flex;align-items:center;gap:12px';
  const startBtn = btn('Migrate all git repositories', 'primary');
  actions.appendChild(startBtn);
  const msg = document.createElement('span');
  msg.style.cssText = 'font-size:0.8rem;color:var(--muted)';
  actions.appendChild(msg);
  panel.appendChild(actions);

  const jobWrap = document.createElement('div');
  jobWrap.style.marginTop = '14px';
  panel.appendChild(jobWrap);

  let timer: ReturnType<typeof setTimeout> | null = null;
  let polling = false;

  const stop = (): void => {
    polling = false;
    if (timer !== null) { clearTimeout(timer); timer = null; }
  };

  const render = (job: MigrateJob): void => {
    jobWrap.innerHTML = '';
    const repos = job.repos ?? [];
    const running = job.state === 'running';
    startBtn.disabled = running;
    opts.setDisabled(running);
    if (job.state === 'idle' || (!running && repos.length === 0 && !job.job_id)) return;

    const st = document.createElement('div');
    st.style.cssText = 'display:flex;align-items:center;gap:8px;margin-bottom:8px;font-weight:600';
    if (running) st.appendChild(createSpinner(14));
    const stLabel = document.createElement('span');
    const finished = repos.filter(r => r.state !== 'pending' && r.state !== 'running').length;
    stLabel.textContent = running
      ? `Migration running (${finished}/${repos.length} repositories processed)…`
      : `Migration finished (${repos.filter(r => r.state === 'done').length} migrated, ${repos.filter(r => r.state === 'failed').length} failed, ${repos.filter(r => r.state === 'skipped').length} skipped).`;
    st.appendChild(stLabel);
    jobWrap.appendChild(st);

    if (repos.length === 0) {
      const none = document.createElement('div');
      none.style.color = 'var(--muted)';
      none.textContent = 'No git repositories to migrate.';
      jobWrap.appendChild(none);
      return;
    }
    const table = document.createElement('table');
    table.innerHTML = '<thead><tr><th>Repository</th><th>State</th><th>Result</th></tr></thead>';
    const tbody = document.createElement('tbody');
    for (const r of repos) {
      const tr = document.createElement('tr');
      const nameTd = document.createElement('td');
      nameTd.textContent = r.name;
      const stateTd = document.createElement('td');
      stateTd.textContent = r.state;
      stateTd.style.color = r.state === 'failed' ? 'var(--danger)' : r.state === 'done' ? 'var(--success)' : 'var(--muted)';
      const resTd = document.createElement('td');
      if (r.state === 'failed') {
        resTd.style.color = 'var(--danger)';
        resTd.textContent = r.error || 'failed';
      } else if (r.state === 'done') {
        const parts = [`${r.snapshots} snapshot(s)`, `${r.files} file(s)`];
        if (r.history_commits > 0) parts.push(`${r.history_commits} history commit(s)`);
        if (r.comment_files_normalized > 0) parts.push(`${r.comment_files_normalized} comment file(s) normalized`);
        resTd.textContent = parts.join(', ');
      } else {
        resTd.textContent = '—';
      }
      tr.appendChild(nameTd);
      tr.appendChild(stateTd);
      tr.appendChild(resTd);
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    jobWrap.appendChild(table);
  };

  // Polls while the job runs; stops when it finishes, on error, or as soon as
  // the panel is no longer in the document (the admin navigated away).
  const poll = (jobId: string): void => {
    if (polling) return;
    polling = true;
    const tick = async (): Promise<void> => {
      timer = null;
      if (!polling) return;
      if (!panel.isConnected) { stop(); return; }
      try {
        const job = await getMigrateJob(jobId);
        if (!panel.isConnected) { stop(); return; }
        render(job);
        if (job.state !== 'running') { stop(); return; }
      } catch (e: unknown) {
        const code = errStatus(e);
        if (code === 404 || code === 403) {
          // Permanent: the server lost the in-memory job (restart) or access was withdrawn.
          stop();
          startBtn.disabled = false;
          opts.setDisabled(false);
          msg.style.color = 'var(--danger)';
          msg.textContent = 'The migration job is no longer known to the server; check the repository list.';
          return;
        }
        // Transient failure: keep polling, but say so.
        msg.style.color = 'var(--danger)';
        msg.textContent = `Status check failed (${errText(e)}); retrying…`;
        timer = setTimeout(() => void tick(), POLL_MS);
        return;
      }
      msg.textContent = '';
      timer = setTimeout(() => void tick(), POLL_MS);
    };
    timer = setTimeout(() => void tick(), POLL_MS);
  };

  startBtn.addEventListener('click', async () => {
    const o = opts.get();
    if (!confirm('Migrate ALL git repositories to Pentaflake storage now? Each repository is read-only while it is imported. Remotes are not modified.')) return;
    startBtn.disabled = true;
    msg.style.color = 'var(--muted)';
    msg.textContent = 'Starting…';
    try {
      const { job_id, alreadyRunning } = await startMigrateJob(o);
      msg.textContent = alreadyRunning ? 'A migration is already running; showing its progress.' : '';
      const job = await getMigrateJob(job_id);
      render(job);
      if (job.state === 'running') poll(job_id);
    } catch (e: unknown) {
      msg.style.color = 'var(--danger)';
      msg.textContent = errText(e);
      startBtn.disabled = false;
    }
  });

  // Attach to a job that is already running (or show the last result).
  void (async () => {
    try {
      const job = await getLatestMigrateJob();
      render(job);
      if (job.state === 'running' && job.job_id) poll(job.job_id);
    } catch {
      // Panel stays usable; the start button reports errors itself.
    }
  })();

  return panel;
}
