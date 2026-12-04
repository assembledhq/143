#!/usr/bin/env bash
set -euo pipefail
set +x

# The SSH caller frames the username and token before the command's stdin.
export -n username token auth
IFS= read -r username
IFS= read -r token
[[ -n "$username" && -n "$token" ]]

original_umask="$(umask)"
umask 077
config="$(mktemp -d "${TMPDIR:-/tmp}/143-ghcr.XXXXXXXX")"
trap 'rm -rf -- "$config"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# Writing this isolated config directly avoids a host credential helper
# persisting the job token beyond the SSH command.
auth="$(printf '%s:%s' "$username" "$token" | base64 | tr -d '\n')"
printf '{"auths":{"ghcr.io":{"auth":"%s"}}}\n' "$auth" > "$config/config.json"
unset username token auth
umask "$original_umask"

DOCKER_CONFIG="$config" bash -c "$1"
