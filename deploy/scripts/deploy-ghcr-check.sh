#!/usr/bin/env bash
set -euo pipefail
set +x

# The probe runs from the target's network and only reads manifests. No
# credential files, Docker pulls, or rollout state are created on the host.
role="${1:-}"
host="${2:-}"
key="${3:-}"
sha="${4:-}"
case "$role" in app|worker) ;; *) exit 40 ;; esac
if ! [[ -n "$host" && -n "$key" && "$sha" =~ ^[a-f0-9]{40}$ ]]; then
  exit 40
fi
username="${DEPLOY_GHCR_USERNAME:-}"
token="${DEPLOY_GHCR_TOKEN:-}"
export -n username token
if [[ -z "$username" || -z "$token" || "$username$token" == *[$'\r\n']* ]]; then
  exit 40
fi
unset DEPLOY_GHCR_USERNAME DEPLOY_GHCR_TOKEN

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source="$(< "$script_dir/check-ghcr-manifests.py")"
# Quote the source for the target's login shell. Only the source, role, and
# SHA go in the SSH command. The credentials are framed on stdin.
source="${source//\'/\'\\\'\'}"
if printf '%s\n' "$username" "$token" | ssh -T -o BatchMode=yes \
  -o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 \
  -o ServerAliveInterval=10 -o ServerAliveCountMax=2 -i "$key" "deploy@$host" \
  "timeout --kill-after=5s 40s python3 -I -S -B -c '$source' $role $sha"; then
  exit 0
else
  status=$?
  case "$status" in 40|41|42|43) exit "$status" ;; *) exit 43 ;; esac
fi
