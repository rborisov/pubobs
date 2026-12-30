#!/usr/bin/env bash
# Deploy what is on origin/main to a Pentaflake server, from your own machine:
# back up the database there, then run the current installer with --update.
#
#   ./deploy.sh root@your-server
#   PUBOBS_HOST=root@your-server ./deploy.sh
set -euo pipefail

HOST="${1:-${PUBOBS_HOST:-}}"
if [ -z "$HOST" ] || [ "${HOST#-}" != "$HOST" ]; then
  echo "Usage: $0 user@server   (or set PUBOBS_HOST)" >&2
  exit 2
fi

# The server downloads from GitHub, so anything not pushed is not deployed.
cd "$(dirname "$0")"
git fetch -q origin main
if [ "$(git rev-parse main)" != "$(git rev-parse origin/main)" ]; then
  echo "Local main and origin/main differ. Push (or pull) first." >&2
  exit 1
fi
echo "Deploying $(git log -1 --format='%h %s' origin/main) to $HOST"

# The braces make bash read the whole script before running it, so nothing in
# it can consume the rest from stdin.
ssh "$HOST" bash -s <<'REMOTE'
{
set -euo pipefail
dir="${PUBOBS_DIR:-/opt/pubobs}"
sudo=""
[ "$(id -u)" -eq 0 ] || sudo="sudo"

echo "Free space:"
df -h /

if ! command -v sqlite3 >/dev/null; then
  echo "sqlite3 is not installed on the server (apt install sqlite3). Nothing was changed." >&2
  exit 1
fi
backup="$HOME/pubobs-backup-$(date +%Y%m%d-%H%M%S).db"
$sudo sqlite3 "$dir/backend/data/db/pubobs.db" ".backup '$backup'"
echo "Database backed up to $backup on the server. Copy it elsewhere and delete old ones."

installer="$(mktemp)"
trap 'rm -f "$installer"' EXIT
curl -fsSL https://raw.githubusercontent.com/rborisov/pubobs/main/install.sh -o "$installer"
$sudo bash "$installer" --update
exit 0
}
REMOTE
