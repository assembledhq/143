#!/usr/bin/env bash
# Bound host syslog growth so a log flood cannot fill a worker's disk.
#
# install-log-rotation.sh caps Docker json-file container logs, but the
# host's own /var/log/syslog had no size cap. dockerd writes to stderr,
# journald forwards every line to rsyslog, and Ubuntu's stock policy rotates
# /var/log/syslog weekly with delaycompress. A sustained dockerd warning flood
# can therefore add gigabytes a day and keep a whole week of it uncompressed
# in syslog.1.
#
# This helper installs three idempotent pieces:
#
#   1. /etc/logrotate.d/rsyslog: the stock rsyslog policy rewritten so
#      /var/log/syslog rotates daily or as soon as it passes SYSLOG_MAXSIZE,
#      keeps SYSLOG_ROTATE files, and compresses every rotated file at once
#      (no delaycompress). The remaining rsyslog outputs keep the stock weekly
#      policy plus the same size cap. Rotated syslog files use dateext names,
#      so this policy never renames over a legacy numbered syslog.1 left by the
#      stock policy. Cleaning those up is an operator decision.
#   2. A logrotate.timer drop-in that runs logrotate hourly. maxsize is only
#      checked when logrotate runs, and the stock timer runs daily.
#   3. A per-process rate limit on rsyslog's system socket (imuxsock), so one
#      noisy process cannot dominate /var/log/syslog. journald forwards to
#      rsyslog before applying its own rate limit, so a journald or per-unit
#      LogRateLimit* setting would not reduce syslog lines. Dropped lines stay
#      in the journal (`journalctl -u docker`), which journald caps on its own
#      (SystemMaxUse, 10% of the filesystem up to 4G by default).
#
# Worst case, per flood: the live file reaches SYSLOG_MAXSIZE plus one hour of
# writes before the hourly run rotates it, and the rotated files hold at most
# SYSLOG_ROTATE compressed copies of that. For a 500 MB/hour flood and a
# conservative 5x gzip ratio, that is under 1 GB live plus about 1 GB rotated.
#
# Each piece is written atomically, validated, and reloads only the service it
# changed. A piece is rolled back if logrotate reports new config errors or
# its reload fails, so the next run retries it. The helper never restarts
# Docker and never deletes existing log files. Steady-state runs change
# nothing.
#
# Runs as root. Called by install-log-rotation.sh --host-syslog on worker
# deploys (already covered by the deploy user's sudoers grant), by
# provision.sh for workers, and by worker cloud-init on first boot.
#
# Usage:
#   install-syslog-limits.sh

set -euo pipefail

if [ "$#" -ne 0 ]; then
  echo "Usage: $0" >&2
  exit 2
fi

SYSLOG_MAXSIZE="256M"
SYSLOG_ROTATE="7"
OTHER_LOGS_ROTATE="4"
RATE_LIMIT_INTERVAL="30"
RATE_LIMIT_BURST="1000"

# SYSLOG_LIMITS_ROOT exists only so tests can run this against a temp tree.
# sudo resets the environment, so deploys cannot redirect it.
ROOT="${SYSLOG_LIMITS_ROOT:-}"
LOGROTATE_CONF="$ROOT/etc/logrotate.conf"
LOGROTATE_RSYSLOG="$ROOT/etc/logrotate.d/rsyslog"
RSYSLOG_CONF="$ROOT/etc/rsyslog.conf"
RSYSLOG_ROTATE_HOOK="/usr/lib/rsyslog/rsyslog-rotate"
TIMER_DROPIN="$ROOT/etc/systemd/system/logrotate.timer.d/143-hourly.conf"

STATUS=0

log() {
  echo "syslog-limits: $*"
}

warn() {
  echo "syslog-limits: WARNING: $*" >&2
}

# The install_* functions run as `install_x || STATUS=1`, where bash ignores
# `set -e`, so every step that can fail is checked explicitly. A failed
# reload or restart puts the previous file back, so the next deploy sees a
# difference and retries instead of trusting a config that never went live.

# stage_file <dest> <content>: write content next to dest, under a name no
# config loader reads (logrotate skips names ending in "~", systemd reads only
# *.conf drop-ins, rsyslog includes only rsyslog.d/*.conf). Prints the path.
stage_file() {
  local dest="$1" content="$2"
  local staged="${dest}.143-staged~"
  if ! mkdir -p "$(dirname "$dest")" \
    || ! printf '%s\n' "$content" > "$staged" \
    || ! chmod 0644 "$staged"; then
    rm -f "$staged"
    warn "could not write $staged; leaving $dest unchanged."
    return 1
  fi
  printf '%s\n' "$staged"
}

# swap_in <dest> <staged>: replace dest with staged, keeping the previous file
# as <dest>.143-previous~ until commit_swap or restore_previous.
swap_in() {
  local dest="$1" staged="$2"
  local previous="${dest}.143-previous~"
  rm -f "$previous"
  if [ -f "$dest" ] && ! cp -p "$dest" "$previous"; then
    rm -f "$staged" "$previous"
    warn "could not back up $dest; leaving it unchanged."
    return 1
  fi
  if ! mv -f "$staged" "$dest"; then
    rm -f "$staged" "$previous"
    warn "could not replace $dest; leaving it unchanged."
    return 1
  fi
}

# restore_previous <dest>: undo swap_in (remove dest if it did not exist).
restore_previous() {
  local dest="$1"
  local previous="${dest}.143-previous~"
  if [ -f "$previous" ]; then
    mv -f "$previous" "$dest" || warn "could not restore $dest from $previous."
  else
    rm -f "$dest"
  fi
}

commit_swap() {
  rm -f "${1}.143-previous~"
}

# unchanged <dest> <staged>: true (and drops staged) when dest already matches.
unchanged() {
  local dest="$1" staged="$2"
  if [ -f "$dest" ] && cmp -s "$dest" "$staged"; then
    rm -f "$staged"
    return 0
  fi
  return 1
}

install_logrotate_policy() {
  if ! command -v logrotate >/dev/null 2>&1; then
    warn "logrotate is not installed; /var/log/syslog stays unbounded."
    return 1
  fi
  if [ ! -x "$ROOT$RSYSLOG_ROTATE_HOOK" ]; then
    warn "$RSYSLOG_ROTATE_HOOK is missing; leaving $LOGROTATE_RSYSLOG unchanged."
    return 1
  fi

  local desired
  desired="$(cat <<POLICY
# Managed by 143: deploy/scripts/install-syslog-limits.sh rewrites this file on
# worker deploys. Change the script, not this file.
#
# /var/log/syslog rotates daily or as soon as it passes $SYSLOG_MAXSIZE (logrotate
# runs hourly via a logrotate.timer drop-in), and every rotated file is
# compressed immediately. dateext names keep this policy from renaming over
# numbered files left by the stock delaycompress policy.
/var/log/syslog
{
    rotate $SYSLOG_ROTATE
    daily
    maxsize $SYSLOG_MAXSIZE
    missingok
    notifempty
    compress
    dateext
    dateformat -%Y%m%d%H%M%S
    postrotate
        $RSYSLOG_ROTATE_HOOK
    endscript
}

# Other rsyslog outputs (union of the Ubuntu 22.04 and 24.04 stock lists) keep
# the stock weekly policy, with the same size cap.
/var/log/mail.info
/var/log/mail.warn
/var/log/mail.err
/var/log/mail.log
/var/log/daemon.log
/var/log/kern.log
/var/log/auth.log
/var/log/user.log
/var/log/lpr.log
/var/log/cron.log
/var/log/debug
/var/log/messages
{
    rotate $OTHER_LOGS_ROTATE
    weekly
    maxsize $SYSLOG_MAXSIZE
    missingok
    notifempty
    compress
    delaycompress
    sharedscripts
    postrotate
        $RSYSLOG_ROTATE_HOOK
    endscript
}
POLICY
)"

  local staged
  staged="$(stage_file "$LOGROTATE_RSYSLOG" "$desired")" || return 1
  if unchanged "$LOGROTATE_RSYSLOG" "$staged"; then
    log "$LOGROTATE_RSYSLOG already bounded (maxsize $SYSLOG_MAXSIZE, rotate $SYSLOG_ROTATE)."
    return 0
  fi

  # The policy only parses cleanly inside the full config: it relies on the
  # global `su root adm` in logrotate.conf, and a path another file already
  # lists would make logrotate skip this whole file. So install it, compare
  # the full config's errors against the errors it had before, and put the
  # previous file back if the new policy added any.
  local errors_before errors_after new_errors
  errors_before="$(logrotate_config_errors)"
  swap_in "$LOGROTATE_RSYSLOG" "$staged" || return 1
  errors_after="$(logrotate_config_errors)"
  new_errors="$(LC_ALL=C comm -13 <(printf '%s\n' "$errors_before") <(printf '%s\n' "$errors_after") | sed '/^$/d')"
  if [ -n "$new_errors" ]; then
    restore_previous "$LOGROTATE_RSYSLOG"
    warn "logrotate rejected the new policy; restored the previous $LOGROTATE_RSYSLOG:"
    printf '%s\n' "$new_errors" >&2
    return 1
  fi
  commit_swap "$LOGROTATE_RSYSLOG"
  log "installed $LOGROTATE_RSYSLOG (maxsize $SYSLOG_MAXSIZE, rotate $SYSLOG_ROTATE, compress)."
}

# logrotate_config_errors: sorted error lines from a dry run of the full
# config. --debug rotates nothing, and the throwaway state file keeps the real
# /var/lib/logrotate/status untouched.
logrotate_config_errors() {
  local state
  state="$(mktemp)"
  { logrotate --debug --state "$state" "$LOGROTATE_CONF" 2>&1 || true; } | grep '^error:' | LC_ALL=C sort -u || true
  rm -f "$state"
}

install_hourly_logrotate_timer() {
  if ! command -v systemctl >/dev/null 2>&1 || ! systemctl cat logrotate.timer >/dev/null 2>&1; then
    warn "logrotate.timer not found; maxsize is only enforced when logrotate next runs."
    return 1
  fi

  local desired
  desired="$(cat <<'TIMER'
# Managed by 143: deploy/scripts/install-syslog-limits.sh.
# Run logrotate hourly so the maxsize caps in /etc/logrotate.d/rsyslog take
# effect within an hour instead of once a day.
[Timer]
OnCalendar=
OnCalendar=hourly
AccuracySec=1m
TIMER
)"

  local staged
  staged="$(stage_file "$TIMER_DROPIN" "$desired")" || return 1
  if unchanged "$TIMER_DROPIN" "$staged"; then
    log "logrotate.timer already hourly."
    return 0
  fi
  swap_in "$TIMER_DROPIN" "$staged" || return 1
  if ! systemctl daemon-reload || ! systemctl restart logrotate.timer; then
    restore_previous "$TIMER_DROPIN"
    systemctl daemon-reload || true
    systemctl restart logrotate.timer || true
    warn "could not reload logrotate.timer; removed the hourly drop-in so the next run retries."
    return 1
  fi
  commit_swap "$TIMER_DROPIN"
  log "logrotate.timer now runs hourly."
}

install_rsyslog_rate_limit() {
  if [ ! -f "$RSYSLOG_CONF" ]; then
    warn "$RSYSLOG_CONF not found; skipping the per-process rate limit."
    return 1
  fi

  # Ubuntu loads imuxsock (the system socket journald forwards to) in
  # rsyslog.conf before it includes rsyslog.d, and rsyslog rejects rate-limit
  # settings for an already-loaded module, so a drop-in cannot set them. Edit
  # that one load line, and only when it is the stock line or one this script
  # wrote. Anything else is a hand-tuned config to leave alone.
  local desired_line current_line count
  desired_line="module(load=\"imuxsock\" SysSock.RateLimit.Interval=\"$RATE_LIMIT_INTERVAL\" SysSock.RateLimit.Burst=\"$RATE_LIMIT_BURST\") # per-process rate limit, managed by 143 install-syslog-limits.sh"
  count="$(grep -c '^module(load="imuxsock"' "$RSYSLOG_CONF" || true)"
  if [ "$count" != "1" ]; then
    warn "expected one imuxsock load line in $RSYSLOG_CONF, found $count; skipping the rate limit."
    return 1
  fi
  current_line="$(grep '^module(load="imuxsock"' "$RSYSLOG_CONF")"
  if [ "$current_line" = "$desired_line" ]; then
    log "rsyslog per-process rate limit already set ($RATE_LIMIT_BURST lines per ${RATE_LIMIT_INTERVAL}s)."
    return 0
  fi
  local managed_re='^module\(load="imuxsock"( SysSock\.RateLimit\.(Interval|Burst)="[0-9]+")*\)[[:space:]]*(#.*)?$'
  if ! [[ "$current_line" =~ $managed_re ]]; then
    warn "imuxsock in $RSYSLOG_CONF has custom settings; skipping the rate limit."
    return 1
  fi

  local updated staged
  if ! updated="$(awk -v line="$desired_line" '/^module\(load="imuxsock"/ { print line; next } { print }' "$RSYSLOG_CONF")"; then
    warn "could not read $RSYSLOG_CONF; skipping the rate limit."
    return 1
  fi
  staged="$(stage_file "$RSYSLOG_CONF" "$updated")" || return 1
  if command -v rsyslogd >/dev/null 2>&1 && ! rsyslogd -N1 -f "$staged" >/dev/null 2>&1; then
    rm -f "$staged"
    warn "rsyslogd rejected the rate-limited config; leaving $RSYSLOG_CONF unchanged."
    return 1
  fi
  if ! command -v systemctl >/dev/null 2>&1; then
    rm -f "$staged"
    warn "systemctl not found; cannot restart rsyslog, so skipping the rate limit."
    return 1
  fi
  swap_in "$RSYSLOG_CONF" "$staged" || return 1
  # Module parameters need a restart; a HUP only reopens files. journald
  # keeps every line while rsyslog restarts.
  if ! systemctl restart rsyslog; then
    restore_previous "$RSYSLOG_CONF"
    systemctl restart rsyslog || warn "rsyslog also failed to restart with the restored $RSYSLOG_CONF; check systemctl status rsyslog."
    warn "rsyslog failed to restart with the rate limit; restored the previous $RSYSLOG_CONF so the next run retries."
    return 1
  fi
  commit_swap "$RSYSLOG_CONF"
  log "rsyslog now rate-limits each process to $RATE_LIMIT_BURST lines per ${RATE_LIMIT_INTERVAL}s on the system socket."
}

if ! command -v rsyslogd >/dev/null 2>&1 && [ ! -f "$RSYSLOG_CONF" ]; then
  log "rsyslog is not installed; nothing writes /var/log/syslog."
  exit 0
fi

install_logrotate_policy || STATUS=1
install_hourly_logrotate_timer || STATUS=1
install_rsyslog_rate_limit || STATUS=1
exit "$STATUS"
