## Quick Install (VPS)

```bash
curl -fsSL https://raw.githubusercontent.com/rborisov/pubobs/main/install.sh -o /tmp/pubobs-install.sh
sudo bash /tmp/pubobs-install.sh
```

The installer sets up Docker, configures nginx, and obtains a TLS certificate automatically. Follow the prompts.

---

# Pentaflake — VPS Deployment Guide

Pentaflake is a self-hosted publishing platform for Obsidian notes. It stores your notes either in Pentaflake itself (native repositories) or in a Git repository it clones, serves notes to readers, and handles authentication via OIDC.

---

## Prerequisites

- A VPS running Ubuntu/Debian (or any Linux distro with `apt`)
- A domain name pointing to your VPS (e.g. `pubobs.example.com`)
- Root or sudo access

The installer handles everything else (Docker, nginx, Certbot).

---

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/rborisov/pubobs/main/install.sh -o /tmp/pubobs-install.sh
sudo bash /tmp/pubobs-install.sh
```

You will be prompted for:

- Domain name
- Admin email
- OIDC provider credentials (Google, Yandex, or custom)
- Whether to configure nginx and TLS automatically

At the end, the installer prints the URL where Pentaflake is running.

---

## Update

Download the latest installer and run with `--update`:

```bash
curl -fsSL https://raw.githubusercontent.com/rborisov/pubobs/main/install.sh -o /tmp/pubobs-install.sh
sudo bash /tmp/pubobs-install.sh --update
```

This pulls the latest binary from GitHub, rebuilds the Docker image, and restarts the container. Your data and `.env` are untouched. Once the new container is confirmed healthy, the installer also prunes dangling Docker images and stale build cache left over from the rebuild — useful on small VPS instances where disk space is tight.

> **Note:** Piping directly to bash (`curl | bash --update`) does not work — save the script first, then run it.

From a checkout on your own machine, `./deploy.sh user@server` does the same
over SSH after backing up the database (needs `sqlite3` on the server). It
refuses to run unless `main` matches `origin/main`.

### In-app self-update (admin UI)

Instance admins can also trigger an equivalent update from the **Updates**
page in the admin UI, without SSHing into the VPS at all:

1. Sign in as an instance admin and open **Updates** in the nav.
2. Click **Check for updates** to compare the running build against the
   latest commit on the configured branch (`main` by default).
3. Click **Apply update**. The server does the same thing `install.sh
   --update` does under the hood — a throwaway sparse clone of just
   `backend/Dockerfile`, `backend/docker-compose.yml`, and the binary for
   the host architecture (no persistent source checkout is kept), then
   `docker compose up -d --build` to rebuild and restart. Progress and logs
   stream into the page as it runs.

The container briefly restarts as part of applying the update — the page
keeps polling and reconnects automatically once the new container is up.
While an update is applying, the rest of the app shows a maintenance page
to other visitors (health checks, auth, and the update status endpoint
itself stay reachable throughout).

This is the same underlying mechanism as the `install.sh --update` CLI
path above, just triggered from the UI instead of a shell — use whichever
is more convenient; both remain fully supported. The CLI path is the only
option for the *very first* install (there's no running app yet to click a
button in), and remains a useful fallback for scripted/CI-driven deploys
or if the UI is unreachable for some reason.

**Requirements:** the in-app path needs `docker`/`git` inside the container
and the host's `/var/run/docker.sock` and install dir bind-mounted in —
`backend/docker-compose.yml` already sets this up for the default
`/opt/pubobs` install path. See [Environment
variables](#environment-variables) for how to point it at a different
git remote/branch (e.g. a fork), and the note in that section about the
container running as root as a consequence.

---

## Reinstall (preserve data)

```bash
curl -fsSL https://raw.githubusercontent.com/rborisov/pubobs/main/install.sh -o /tmp/pubobs-install.sh
sudo bash /tmp/pubobs-install.sh --reinstall
```

You will be asked whether to keep or wipe the database and repo cache. Like `--update`, it prunes leftover Docker images/build cache once the reinstalled container is healthy.

---

## Migrating an existing VPS off the old `develop`/Gogs setup

If your VPS was set up before this update mechanism existed, it's most
likely still tracking the stale `develop` branch on a self-hosted Gogs
remote (via a persistent full `git clone` at `/opt/pubobs` from that
era's `install.sh`), with no knowledge of GitHub or `main` at all.

The good news: **no manual `git remote`/checkout surgery is needed.**
Current `install.sh`'s `--update` path doesn't consult whatever remote or
branch the existing `/opt/pubobs/.git` checkout happens to be tracking —
it always sparse-clones fresh from the hardcoded
`https://github.com/rborisov/pubobs.git`, branch `main`, into a throwaway
temp dir, and copies just the 3 files it needs (`Dockerfile`,
`docker-compose.yml`, the binary) into place. So simply running the
*current* installer's update path against that VPS moves it over in one
step:

```bash
curl -fsSL https://raw.githubusercontent.com/rborisov/pubobs/main/install.sh -o /tmp/pubobs-install.sh
sudo bash /tmp/pubobs-install.sh --update
```

This pulls in the new `docker-compose.yml` (which adds the
`/var/run/docker.sock` and install-dir bind mounts the in-app updater
needs) and the new `Dockerfile` (which adds `docker`/`git` to the image
and drops the non-root user — see the note in [Environment
variables](#environment-variables)), rebuilds, and restarts. After this
one-time update, both the CLI (`install.sh --update`) and the admin UI's
**Updates** page track `main` on GitHub going forward.

The VPS's old `develop`-era `.git` checkout, and whatever other
now-irrelevant source directories it kept around (this era's
`install.sh` didn't clean those up the way the current one does), are
harmless leftover cruft at that point — safe to remove if you want the
disk space back, but not required:

```bash
rm -rf /opt/pubobs/.git /opt/pubobs/frontend /opt/pubobs/cmd /opt/pubobs/internal \
       /opt/pubobs/go.mod /opt/pubobs/go.sum 2>/dev/null || true
```

(Exact leftover paths depend on how old that VPS's initial install was;
`ls /opt/pubobs` first if unsure, and never remove `backend/.env` or
`backend/data/`.)

---

## Auth Setup

Pentaflake requires an OIDC provider. The installer asks interactively, but you can also edit `/opt/pubobs/backend/.env` afterwards.

### Google

1. [Google Cloud Console](https://console.cloud.google.com) → APIs & Services → Credentials → Create OAuth 2.0 Client ID (Web application)
2. Authorized redirect URI: `https://pubobs.example.com/auth/callback`
3. Set in `.env`:

   ```env
   PUBOBS_OIDC_ISSUER=https://accounts.google.com
   PUBOBS_OIDC_CLIENT_ID=....apps.googleusercontent.com
   PUBOBS_OIDC_CLIENT_SECRET=GOCSPX-...
   ```

### Yandex (optional second provider)

1. [Yandex OAuth](https://oauth.yandex.ru) → Create app → callback: `https://pubobs.example.com/auth/callback`
2. Set in `.env`:

   ```env
   PUBOBS_YANDEX_CLIENT_ID=...
   PUBOBS_YANDEX_CLIENT_SECRET=...
   ```

### Self-hosted (Authentik / Keycloak / Dex)

Set `PUBOBS_OIDC_ISSUER` to your provider's issuer URL and configure the redirect URI as above.

---

## Environment variables

Full list of supported variables in `/opt/pubobs/backend/.env`:

```env
# Required
PUBOBS_BASE_URL=https://pubobs.example.com   # no trailing slash
PUBOBS_OIDC_ISSUER=https://accounts.google.com
PUBOBS_OIDC_CLIENT_ID=...
PUBOBS_OIDC_CLIENT_SECRET=...
PUBOBS_SECRET_KEY=...                        # openssl rand -hex 32

# Optional
PUBOBS_ADMIN_EMAIL=admin@example.com         # grants admin on first login
PUBOBS_YANDEX_CLIENT_ID=
PUBOBS_YANDEX_CLIENT_SECRET=

# Render storage (bootstrap default only — see Storage section below)
PUBOBS_RENDER_STORE=local                    # or "s3"
PUBOBS_RENDER_DIR=/data/renders              # used when RENDER_STORE=local
PUBOBS_ASSET_DIR=/data/assets                # used when RENDER_STORE=local
PUBOBS_CONTENT_DIR=/data/content             # native repo content when stored locally; default /data/content if /data exists, else ~/.pubobs/content

# S3-compatible render storage (bootstrap default only, required when RENDER_STORE=s3)
PUBOBS_S3_ENDPOINT=s3.amazonaws.com
PUBOBS_S3_BUCKET=my-pubobs-renders
PUBOBS_S3_ACCESS_KEY=...
PUBOBS_S3_SECRET_KEY=...
PUBOBS_S3_REGION=us-east-1
PUBOBS_S3_USE_SSL=true

# Tuning
PUBOBS_PORT=8080
PUBOBS_REPO_CACHE_TTL=24h
PUBOBS_CACHE_CHECK_INTERVAL=1h
PUBOBS_DISK_WARN_PCT=20
PUBOBS_DISK_CRIT_PCT=5

# In-app self-update (admin UI "Updates" page) — optional, defaults shown
PUBOBS_UPDATE_REPO_URL=https://github.com/rborisov/pubobs.git
PUBOBS_UPDATE_BRANCH=main
PUBOBS_UPDATE_INSTALL_DIR=/opt/pubobs   # must match the real path on the host — see note below
```

> **Note on `PUBOBS_UPDATE_INSTALL_DIR`:** the in-app updater runs
> `docker compose` from *inside* the container, against the *host's*
> Docker daemon (via the `/var/run/docker.sock` bind mount in
> `docker-compose.yml`). For the file paths it passes to `docker compose`
> to resolve correctly on the host, the container-internal path
> (`/opt/pubobs`, via the `..:/opt/pubobs` bind mount) must be identical to
> the real path on the host — which is exactly why `install.sh` always
> installs to `/opt/pubobs` and why this variable defaults to the same
> path. Don't change it unless you also relocate the actual install dir
> and update the bind mount to match.
>
> Because it needs `docker.sock` access to rebuild/restart itself, the
> container image runs as **root** rather than the unprivileged user
> earlier revisions used — a non-root user would need docker-group
> membership to use the socket anyway, which is root-equivalent on the
> host, so the separation wouldn't add real protection once that mount is
> present.

After editing `.env`, restart the container:

```bash
cd /opt/pubobs/backend
docker compose restart
```

---

## Storage

Each repo's render blobs and media assets can live on local disk or on an
S3-compatible object storage destination, chosen per repo. Git checkouts
themselves always stay on local disk regardless of this setting.

The `PUBOBS_RENDER_STORE` / `PUBOBS_S3_*` / `PUBOBS_ASSET_DIR` environment
variables above are **bootstrap-only**: they seed the database the first
time the server starts with an empty `storage_settings` table, and are
ignored on every subsequent boot. If they described an S3 configuration,
that configuration becomes a **default** S3 destination and every existing
repo is assigned to it; with no S3 configuration, repos default to local
storage.

After first boot, manage storage from the admin panel:

- **New repos are stored on**, on the **Storage** page (instance admin), sets
  where repos created from then on are kept, whether they are created in the
  web UI or from Obsidian. It starts as **Local**. A destination chosen there
  cannot be deleted until you choose another.

- The **Storage** page (instance admin nav) manages the list of S3
  destinations available instance-wide — add, edit, or remove S3
  credentials and view per-destination usage. Changes apply live — no
  container restart needed.
- Each repo's detail page lets you pick that repo's storage: **Local** or
  any configured S3 destination. Switching a repo's destination migrates
  its existing renders and assets to the new location as a background job;
  the page reflects progress and updated usage once the migration
  completes.

---

## Native repository storage

A repository can be **native**: its notes and data files live in Pentaflake
itself instead of in a Git remote that Pentaflake clones. This is the recommended
way to create new repositories.

How it differs from a git-remote repository:

- **One credential.** Users sign in to Pentaflake only; there is no Git remote,
  token or per-editor git credential to manage. (The git remote, credential and
  strict-mode settings are hidden for native repos.)
- **Linear versions.** Every sync that changes something becomes a numbered
  version (snapshot) with author, time and message. There are no branches and
  no merges. Concurrent edits to the same note are detected by the server.
  When a note changed both on your device and on the server, the plugin saves
  the **server's** version next to the note as
  `<name>.server-<version>.pubobs-conflict` and then publishes your local
  version over it; the overwritten server version also stays in the repo's
  history. Obsidian hides `.pubobs-conflict` files unless **Detect all file
  extensions** is enabled (Settings → Files and links).
- **Content store.** File contents are kept in the content store of the
  repo's storage destination: local disk under `PUBOBS_CONTENT_DIR`
  (`/data/content` in the container) or the `content/` prefix of the assigned
  S3 destination. A new native repo starts on the default set on the Storage
  page (**local disk** until you choose one). The destination can be set or changed only while the repo
  has **no stored versions**; after the first version is written it is fixed.
  So to keep one repo somewhere else than the default, change it on its page
  **before its first sync**.
- **Encrypted at rest.** Content is encrypted with the server's asset
  encryption key before it is written (see "Back up the server key" below).

### Creating a native repository

In the admin UI choose **+ New repo**, enter a name and **leave the remote URL
empty**. With a remote URL the repo is created as a git-remote repo, as before.

Use Obsidian plugin **0.4.0 or newer** (the first version that tracks file
versions, per `obsidian-plugin/manifest.json`) for native repos. The server
does **not** reject older plugins: their syncs are accepted *without* conflict
checking and can silently overwrite concurrent edits made on another device.
Upgrade the plugin on every device.

### Migrating an existing git repository

On a git repo's page (or in the repos list) a repo admin or instance admin can
choose **Migrate to Pentaflake storage**. Two modes:

- **Current files only** (fast): one version containing the files at the
  remote's head.
- **Include history**: replays the last N commits as versions (default 500,
  at most 5000), oldest first.

What is converted: the notes and data files at head (and, in history mode, the
files of each replayed commit). What is **not**: branches and merges (history becomes one linear sequence of
versions) and executable bits (all files
become plain files).

While the import runs the repository is **write-locked** (writes such as plugin
sync are refused with HTTP 503 "repo is migrating" for that time; the plugin
shows "this repository is being migrated"). The git remote is
**never modified or deleted** and remains your backup. Comment records are
normalized into the native format during the import. After the import has been
verified against the remote the repo is switched to native.

The single-repo migration is synchronous and can take minutes on a large
repository; if your browser or a proxy times out, the migration may still be
running on the server, so check the repo again after a few minutes.

Retrying is safe. If the server stops in the middle of an import, the repo is
still a git repo (the switch is the last step). A crash marker records where the
import began: when the repo had no versions before, the next import throws away
everything the interrupted one wrote and starts clean; when it already had
versions, those are kept and the next import appends on top.

Instance admins can migrate everything at once from the **Storage** page
(**Migrate all git repositories**), or via the API (instance admin token):

```text
POST /api/admin/repos/migrate-native        {"history":false,"max_commits":0,"repo_ids":["..."]}   -> 202 {"job_id"}
GET  /api/admin/repos/migrate-native                                                              -> latest job, or {"state":"idle"}
GET  /api/admin/repos/migrate-native/{job_id}                                                     -> per-repo state and results
```

`repo_ids` is optional (default: every git repo). Repos are imported one after
another; one failing does not stop the rest. Only one job runs at a time (a
second start returns 409 with the running job's id). Jobs are kept in memory
and a server restart loses them; repos not yet imported simply stay on git.
The per-repo endpoint is `POST /api/admin/repos/{id}/migrate-native` with
`{"history":bool,"max_commits":n}`.

### Export, history and restore

- **Backup download:** a native repo's page has **Download backup (.zip)**
  (API: `GET /api/repos/{id}/export.zip`, reader role) with the current files.
- **History:** `GET /api/repos/{id}/snapshots` lists versions (newest first),
  `GET /api/repos/{id}/snapshots/{seq}/files/{path}` returns one file as of that
  version. The admin UI shows the latest versions read-only.
- **Restore:** `POST /api/repos/{id}/restore` with `{"seq":N}` (whole repo) or
  `{"seq":N,"path":"note.md"}` (one file), editor role, writes that earlier
  state as a **new** version, so no history is lost. There is no restore button
  in the UI yet. A restore changes the stored content only: notes that are not
  in the restored version keep their entries and renders in the web reader
  (they are not pruned in v1).

### The file menu

Right-click a file in a project folder (or open a note's **⋯** menu) for
**Sync file**, **Sync project**, **Copy share link** and **File history**.
**Sync file** pulls and pushes that file only and never deletes anything.
The share link appears once a note has been synced, and history for projects
stored in Pentaflake.

### The sign on project folders

In the file list, a synced folder carries one icon. Shape and colour give the
state: ✓ up to date, ↑ you have changes, ↓ the server has a newer version,
↕ both, ? the server cannot be reached. The ring gives your access: solid for
admin, none for editor, dashed for read only. Hover for the words; click to
sync. Server changes are checked at start, after a sync and every 5 minutes,
and only for projects stored in Pentaflake.

### Switching accounts

**Switch account** in the plugin settings first syncs every linked project as
the current user and lists anything it could not send or receive, so you can
cancel. A project the new account cannot see keeps its folder and sync record
and is not synced until an account that can see it signs in again; **Unlink**
removes it. The vault's files are shared by all accounts that use it.

### File history and rebuilding it

The Obsidian plugin's **Show file history** command lists the versions in which
a file changed, shows the differences and restores one into your vault; the
next sync publishes it. History is available for repositories stored in
Pentaflake only.

It opens in a tab split off to the right of the note, and the comparison
updates as you edit. Each tab stays on the note it was opened for; turn on
**History tab follows the current note** in the plugin settings to have one tab
that shows whichever note you open.

**Rebuild history** (web UI: the repository page) recreates the version list from the stored data. Use it after
restoring the database from a backup, or if history looks incomplete. When the
server finds storage ahead of its database it refuses new saves until you do.

### Back up the server key and the database

> **Important: Pentaflake does not back these up for you.** The content store is
> encrypted with a server key that exists only in the SQLite database. If you
> lose the key **and** the database, the stored content (including everything in
> S3) is **unrecoverable**. Keep off-server copies of both, and of `.env`.

- Encryption key: column `asset_encryption_key` of table `storage_settings`.
- Database: `/opt/pubobs/backend/data/db/pubobs.db` (the `./data/db` volume).
- Secrets: `/opt/pubobs/backend/.env` (`PUBOBS_SECRET_KEY` and OIDC settings).

On the VPS (install `sqlite3` with `sudo apt install sqlite3` if missing):

```bash
cd /opt/pubobs/backend
# consistent copy of the database, safe while Pentaflake is running
sqlite3 data/db/pubobs.db ".backup '/tmp/pubobs-$(date +%F).db'"
# the key on its own (store it in a password manager)
sqlite3 data/db/pubobs.db "SELECT asset_encryption_key FROM storage_settings;"
# copy the backup and .env off the server, e.g.
scp /tmp/pubobs-*.db .env you@backup-host:pubobs-backup/
```

Repeat after changes (the key is generated once on first boot and does not
change, but the database does). If you use local content storage also back up
`data/content/` (it must be on a persistent volume such as
`./data/content:/data/content`, which the shipped docker-compose.yml and installer set up), and the `renders/` and `assets/` data as you
did before. Content stored in S3 is covered by your S3 provider's own
durability and backups.

What **Rebuild history** cannot do:

- It needs the database, with the encryption key. It cannot recover content
  whose database is lost.
- After restoring an older backup, if storage is only one version ahead, that
  version is lost at the next save.
- Repositories created after the backup are not brought back.

### Limitations

- Run **one** Pentaflake server process per set of repos. Several processes
  against the same database and content store are unsupported (write coordination happens inside the process).
- No branches or merges in native repos; no per-file executable bit.
- Restore is API-only for now, and does not prune reader entries for notes
  missing from the restored version.

### Known limitations

- **Asset content types.** Public asset files are served with a content type
  guessed from their extension, so an editor can publish an `.html` or `.svg`
  asset that is then displayed from the app's origin. This is pre-existing
  behavior, unchanged by native storage; only give the editor role to people
  you trust.
- **Single process only** (see above).
- **Very large repositories.** Importing a git repo holds the whole head in
  server memory, and the clone / `git cat-file` steps run under timeouts, so a
  very large repo can fail to import.
- **Backup download in the browser.** The **Download backup (.zip)** button
  holds the whole zip in browser memory before saving it, which can fail for a
  very large repo.

---

## File layout on VPS

```text
/opt/pubobs/
└── backend/
    ├── Dockerfile
    ├── docker-compose.yml
    ├── .env                  ← your secrets (never commit this)
    └── data/
        ├── db/pubobs.db      ← SQLite database
        ├── repos/            ← cloned repo cache
        ├── renders/          ← encrypted render blobs
        ├── assets/           ← media assets (images, etc.)
        └── content/          ← native repo content (local storage destination)
```

---

## Obsidian plugin

### Install via BRAT (recommended)

[BRAT](https://github.com/TfTHacker/obsidian42-brat) lets you install and auto-update beta plugins from GitHub.

1. Install the **BRAT** community plugin in Obsidian
2. BRAT settings → **Add Beta Plugin** → enter `rborisov/pubobs`
3. Enable **Pentaflake** in Obsidian's community plugins list

### Manual install

Download `main.js` and `manifest.json` from the [latest release](https://github.com/rborisov/pubobs/releases/latest) and copy them to `.obsidian/plugins/pubobs/` in your vault.

Plugin **0.4.0 and newer** also works with backends that predate native storage, for
git-remote repos: it sends the new per-file version fields only in a form
older servers accept (deletions carry versions only for native repos).

### Synced-folder marker

Each synced folder carries a small hidden file named `.pubobs` that records
which repo the folder belongs to and a folder id. It is never synced or
published, and it is what lets the plugin recognise a folder by identity
rather than by path:

- **Self-repairing.** If the file is edited or deleted, the plugin recreates
  it on the next sync.
- **Rename and move.** Renaming or moving a synced folder is followed
  automatically; the mapping updates and nothing is re-uploaded or deleted.
- **Copies pause sync.** If you copy a synced folder, the copy carries the
  same marker, so sync pauses and asks which folder is the real one. Open the
  plugin settings and choose **Use this folder** for the one that should stay
  synced; it asks for confirmation and removes only the other folder's
  `.pubobs` marker, never notes. A copy placed inside a synced folder counts
  too and pauses sync the same way.
- **Moves.** A synced folder moved to the vault root is not followed
  automatically; pick the folder again in settings.
- **No nesting.** Choosing a folder that is inside, or contains, another
  synced folder is refused.
- **Second device.** Markers are adopted automatically when your sync tool
  copies hidden files (e.g. iCloud, Syncthing, rsync). Obsidian Sync does not
  sync dot-files; in that case each device claims its own marker and they
  converge via the plugin settings.
- **Notes are safe.** Marker repair only ever writes the `.pubobs` file. It
  never reads, changes or deletes your notes.

### Data files

Besides notes, Pentaflake syncs non-markdown files both ways — Obsidian Bases
(`.base`), CSV, JSON and YAML by default (the default list carries both the
`yaml` and `yml` spellings). Two plugin settings control this:

- **Data file types** — comma-separated extensions. Empty means notes only.
- **Data file size limit (MB)** — default 5. Larger files are skipped in both
  directions and named in the sync report. The server caps this at 25 MB.

Data files are stored in git alongside your notes but are never published:
they get no note row, no encryption key and no rendered HTML, so they never
appear in the reader or the notes list.

A note or data file that already exists in your vault at the same path as a
repo file this vault has never synced (two devices created the same daily
note, or plugin data was cleared) is never overwritten: identical content is
adopted silently; otherwise the repo's copy is saved next to it as a
`.pubobs-conflict` file and your local version is published. After a sync,
local edits you haven't pushed are never overwritten either.

Removing an extension from the setting stops files of that type being synced,
and while it stays removed they are never deleted from the repo. It is not a
full "forget this file type": the plugin keeps the pull-state it already
recorded for those paths, so re-adding the extension resumes from where it left
off rather than starting fresh.

---

## Development

This section is for building and deploying Pentaflake from source. If you just want to run Pentaflake, use the [Quick Install](#quick-install-vps) instructions above instead.

### Server (backend + frontend)

Prerequisites: Go 1.25+, Node 20+.

The backend serves a bundled frontend (`backend/frontend/static/`) via `go:embed`, and its Docker image doesn't compile Go — `backend/Dockerfile` just copies a prebuilt binary from `backend/bin/`. That means **the binaries in `backend/bin/` are committed to git** and must be rebuilt and committed as part of any change that touches the frontend or backend source.

> **Commit source and rebuilt binaries in two separate commits, never one.**
> `make build` bakes `git rev-parse HEAD` into the binary as its self-update
> version string (see the Makefile's `VERSION` comment). If you build the
> binary and then commit it *together with* the source changes it reflects,
> `HEAD` at build time was necessarily the *previous* commit — a commit can
> never embed its own hash, since the hash is derived from a tree that
> would have to include the binary's already-embedded value. The result is
> a binary that silently ships the wrong (parent) version forever, with no
> error anywhere — this has happened for real (commit `7baf844a`) and looks
> exactly like "the deploy didn't take effect" even though the correct code
> did ship. Follow the two-commit sequence below and run `make
> check-version` before pushing to catch it if it recurs.

1. Build the frontend (regenerates `backend/frontend/static/app.js`, embedded into the binary at compile time):

   ```bash
   cd frontend
   npm install
   npm run build
   ```

2. Commit the source changes (including the rebuilt `backend/frontend/static/app.js`) on their own — **do not include `backend/bin/` in this commit.**

3. Only now, with that commit as `HEAD`, build the Linux binaries the Docker image copies in:

   ```bash
   cd backend
   make build          # builds bin/pubobs-linux-amd64 and bin/pubobs-linux-arm64
   ```

4. Commit *only* `backend/bin/pubobs-linux-amd64` and `backend/bin/pubobs-linux-arm64` in their own follow-up commit (conventionally titled `build: rebuild deployed binaries with <summary of step 2's change>`), then verify before pushing:

   ```bash
   make check-version  # fails loudly if the committed binaries don't embed this HEAD's SHA
   ```

5. Push both commits to `main`.

6. Deploy by running the updater on the VPS — it pulls `main`, copies the new binary, rebuilds the Docker image, and restarts the container:

   ```bash
   curl -fsSL https://raw.githubusercontent.com/rborisov/pubobs/main/install.sh -o /tmp/pubobs-install.sh
   sudo bash /tmp/pubobs-install.sh --update
   ```

For local iteration without a full deploy, `cd frontend && npm run dev` runs an unminified esbuild watch build, and `cd backend && go run ./cmd/server` runs the server directly (needs the same env vars as [Environment variables](#environment-variables)).

### Obsidian plugin release

Prerequisites: Node 20+.

```bash
cd obsidian-plugin
npm install
npm run dev      # watch mode, for local testing in a vault
npm run build    # typecheck + production build -> main.js
```

Releases are automated by [`.github/workflows/release-plugin.yml`](.github/workflows/release-plugin.yml): pushing a tag matching `[0-9]+.[0-9]+.[0-9]+` (e.g. `0.3.0`) builds the plugin and publishes a GitHub release with `main.js` and `manifest.json` attached, which is what BRAT and manual installs pull from.

To cut a release:

1. Bump `"version"` in **both** `obsidian-plugin/package.json` and `obsidian-plugin/manifest.json` to the new version, commit, push to `main`.
2. Tag and push the tag: `git tag 0.3.0 && git push origin 0.3.0`.

> **Note:** past releases (e.g. `0.2.1`–`0.2.5`) were tagged without bumping `manifest.json`'s `version` field, which still reads `0.2.0` at those tags — keep the two in sync going forward so the version Obsidian displays matches the actual release.

---

## Troubleshooting

**Container won't start:**

```bash
cd /opt/pubobs/backend && docker compose logs pubobs
```

**OIDC login fails:**

- Verify the redirect URI in your provider matches exactly: `https://your-domain/auth/oidc/callback`
- Check `PUBOBS_BASE_URL` has no trailing slash

**"PUBOBS_SECRET_KEY must be 64 hex chars":**
```bash
openssl rand -hex 32   # produces exactly 64 hex characters
```

**Reset everything (wipes all data):**
```bash
cd /opt/pubobs/backend
docker compose down
rm -rf data/
docker compose up -d --build
```
