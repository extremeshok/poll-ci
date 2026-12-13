#!/usr/bin/env bash
#
# install.sh — install poll-ci as a systemd-managed Docker service.
#
#   sudo deploy/install.sh              # install + enable, incl. the daily self-update timer
#   sudo deploy/install.sh --build      # build locally, disable updates unless --autoupdate
#   sudo deploy/install.sh --start      # also (re)start once config is in place
#   sudo deploy/install.sh --noautoupdate # disable the daily image self-update timer
#   sudo deploy/install.sh --heartbeat  # also install the dead-man's-switch timer
#
# Creates (config files only if missing — re-running never overwrites secrets):
#   /etc/poll-ci/poll-ci.env            0600, holds GITHUB_TOKEN
#   /etc/poll-ci/repos.yml              repos to watch
#   /etc/systemd/system/poll-ci.service + a drop-in pinning the image
#   /usr/local/bin/poll-ci-autoupdate                      the image-update script
#   /etc/systemd/system/poll-ci-update.{service,timer}     the daily upgrade check
# With --heartbeat, also:
#   /usr/local/bin/poll-ci-heartbeat                       the monitor script
#   /etc/poll-ci/heartbeat.env                             0640, HEARTBEAT_* config
#   /etc/systemd/system/poll-ci-heartbeat.{service,timer}  the periodic check
#
# Override the image/name:  sudo POLL_CI_IMAGE=… POLL_CI_NAME=… deploy/install.sh
set -euo pipefail

CONF_DIR=/etc/poll-ci
UNIT_DIR=/etc/systemd/system
UNIT_DST="$UNIT_DIR/poll-ci.service"
DROP_IN="${UNIT_DST}.d/10-image.conf"
SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
UNIT_SRC="${SRC_DIR}/systemd/poll-ci.service"

DO_BUILD=false
DO_START=false
DO_HEARTBEAT=false
DO_AUTOUPDATE=auto
for a in "$@"; do
  case "$a" in
    --build) DO_BUILD=true ;;
    --start) DO_START=true ;;
    --heartbeat) DO_HEARTBEAT=true ;;
    --autoupdate) DO_AUTOUPDATE=true ;;
    --noautoupdate) DO_AUTOUPDATE=false ;;
    -h|--help) sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown arg: $a" >&2; exit 2 ;;
  esac
done

[ "$(id -u)" -eq 0 ] || { echo "run as root (sudo)" >&2; exit 1; }
command -v docker    >/dev/null 2>&1 || { echo "docker is required" >&2; exit 1; }
command -v systemctl >/dev/null 2>&1 || { echo "systemd is required" >&2; exit 1; }
[ -f "$UNIT_SRC" ] || { echo "missing unit file: $UNIT_SRC" >&2; exit 1; }

# A plain reinstall retains the last image, name and timer policy. Read only
# the keys we write, and reject unsafe values before writing systemd syntax.
old_image='' old_name=''
if [[ -f "$DROP_IN" ]]; then
  old_image="$(sed -n 's/^Environment=POLL_CI_IMAGE=//p' "$DROP_IN")"
  old_name="$(sed -n 's/^Environment=POLL_CI_NAME=//p' "$DROP_IN")"
fi
IMAGE="${POLL_CI_IMAGE:-${old_image:-ghcr.io/extremeshok/poll-ci:latest}}"
NAME="${POLL_CI_NAME:-${old_name:-poll-ci}}"
if [[ ! "$IMAGE" =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$ || ! "$NAME" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ]]; then
  echo "invalid POLL_CI_IMAGE or POLL_CI_NAME" >&2
  exit 2
fi
if [[ "$DO_AUTOUPDATE" == auto ]]; then
  if [[ "$DO_BUILD" == true ]]; then
    DO_AUTOUPDATE=false
  elif [[ -f "$UNIT_DIR/poll-ci-update.timer" ]]; then
    DO_AUTOUPDATE=keep
  else
    DO_AUTOUPDATE=true
  fi
fi
if [[ "$DO_HEARTBEAT" == true || -f "$UNIT_DIR/poll-ci-heartbeat.timer" ]]; then
  command -v curl >/dev/null || { echo "heartbeat requires curl" >&2; exit 1; }
  command -v jq >/dev/null || command -v python3 >/dev/null || {
    echo "heartbeat requires jq or python3" >&2; exit 1;
  }
fi

if [ "$DO_BUILD" = true ]; then
  echo ">> building ${IMAGE} from ${SRC_DIR}/.."
  docker build -t "$IMAGE" "${SRC_DIR}/.."
fi

install -d -m 0750 "$CONF_DIR"

if [ ! -f "$CONF_DIR/poll-ci.env" ]; then
  ( umask 077
    cat > "$CONF_DIR/poll-ci.env" <<'ENV'
# poll-ci config — THIS FILE HOLDS THE TOKEN ONLY. Keep it 0600.
# Fine-grained PAT repository permissions:
#   Contents: Read (add write only for promote:)
#   Commit statuses: Read and write
# The repo list lives in repos.yml; REPOS_FILE is set by the systemd unit. So
# this file can safely contain just GITHUB_TOKEN.
GITHUB_TOKEN=REPLACE_WITH_TOKEN
# Optional overrides:
# POLL_INTERVAL=60
# POLL_PRS=true
# DEFAULT_IMAGE=alpine:latest
ENV
  )
  chmod 600 "$CONF_DIR/poll-ci.env"
  echo ">> created $CONF_DIR/poll-ci.env  (edit it: set GITHUB_TOKEN)"
else
  echo ">> keeping existing $CONF_DIR/poll-ci.env"
fi

if [ ! -f "$CONF_DIR/repos.yml" ]; then
  cat > "$CONF_DIR/repos.yml" <<'YML'
# Uncomment and change the example to a trusted repository.
# repos:
#   - repo: owner/name
#     branch: main
YML
  echo ">> created $CONF_DIR/repos.yml  (edit it for your repo[s])"
else
  echo ">> keeping existing $CONF_DIR/repos.yml"
fi

install -m 0644 "$UNIT_SRC" "$UNIT_DST"
# Drop-in pins the image/name this host runs (overrides the unit defaults).
install -d -m 0755 "${UNIT_DST}.d"
if [[ "$IMAGE" != "$old_image" || "$NAME" != "$old_name" ]]; then
  cat > "$DROP_IN" <<EOF
[Service]
Environment=POLL_CI_IMAGE=${IMAGE}
Environment=POLL_CI_NAME=${NAME}
EOF
fi

if [[ "$DO_HEARTBEAT" == true || -f "$UNIT_DIR/poll-ci-heartbeat.timer" ]]; then
  install -m 0755 "${SRC_DIR}/heartbeat-monitor.sh" /usr/local/bin/poll-ci-heartbeat
  install -m 0644 "${SRC_DIR}/systemd/poll-ci-heartbeat.service" "$UNIT_DIR/poll-ci-heartbeat.service"
  install -m 0644 "${SRC_DIR}/systemd/poll-ci-heartbeat.timer"   "$UNIT_DIR/poll-ci-heartbeat.timer"
  install -d -m 0755 "$UNIT_DIR/poll-ci-heartbeat.service.d"
  cat > "$UNIT_DIR/poll-ci-heartbeat.service.d/10-name.conf" <<EOF
[Service]
Environment=POLL_CI_NAME=${NAME}
EOF
  if [ ! -f "$CONF_DIR/heartbeat.env" ]; then
    ( umask 027
      cat > "$CONF_DIR/heartbeat.env" <<'HENV'
# The monitor also reads GITHUB_TOKEN from poll-ci.env.
# HEARTBEAT_REPO=owner/name
# Where to send alerts (apprise JSON endpoint or any webhook taking {title,body}):
# HEARTBEAT_ALERT_URL=
# Optional external dead-man's-switch pinged on every HEALTHY run (e.g. healthchecks.io):
# HEARTBEAT_PING_URL=
# Tuning (defaults shown). MAX_LAG=0: GRACE alone debounces an in-progress
# gate; a higher value would never alert on a promote failure affecting only
# the tip commit.
# HEARTBEAT_WATCH_BRANCH=master
# HEARTBEAT_TARGET_BRANCH=release
# HEARTBEAT_MAX_LAG=0
# HEARTBEAT_GRACE_SECONDS=2400
HENV
    )
    echo ">> created $CONF_DIR/heartbeat.env  (set HEARTBEAT_REPO and HEARTBEAT_ALERT_URL)"
  else
    echo ">> keeping existing $CONF_DIR/heartbeat.env"
  fi
fi

install -m 0755 "${SRC_DIR}/autoupdate.sh" /usr/local/bin/poll-ci-autoupdate
install -m 0644 "${SRC_DIR}/systemd/poll-ci-update.service" "$UNIT_DIR/poll-ci-update.service"
install -m 0644 "${SRC_DIR}/systemd/poll-ci-update.timer"   "$UNIT_DIR/poll-ci-update.timer"

systemctl daemon-reload
systemctl enable poll-ci.service >/dev/null
echo ">> installed + enabled poll-ci.service (image ${IMAGE})"
if [ "$DO_HEARTBEAT" = true ]; then
  systemctl enable --now poll-ci-heartbeat.timer >/dev/null
  echo ">> installed + enabled poll-ci-heartbeat.timer (edit ${CONF_DIR}/heartbeat.env, set HEARTBEAT_REPO and HEARTBEAT_ALERT_URL)"
fi
if [ "$DO_AUTOUPDATE" = true ]; then
  systemctl enable --now poll-ci-update.timer >/dev/null
  echo ">> installed + enabled poll-ci-update.timer (daily image self-update; apply now with: systemctl start poll-ci-update.service)"
elif [ "$DO_AUTOUPDATE" = false ]; then
  systemctl disable --now poll-ci-update.timer >/dev/null
  echo ">> disabled poll-ci-update.timer"
else
  echo ">> kept current poll-ci-update.timer policy"
fi

if [ "$DO_START" = true ]; then
  if grep -q '^GITHUB_TOKEN=REPLACE_WITH_TOKEN$' "$CONF_DIR/poll-ci.env" ||
     ! grep -Eq '^[[:space:]]*[^#[:space:]]' "$CONF_DIR/repos.yml"; then
    echo "edit $CONF_DIR/poll-ci.env and $CONF_DIR/repos.yml before starting poll-ci" >&2
    exit 1
  fi
  systemctl restart poll-ci.service
  echo ">> (re)started — follow logs:  journalctl -u poll-ci -f"
else
  echo
  echo "Next:"
  echo "  1. edit ${CONF_DIR}/poll-ci.env   (set GITHUB_TOKEN)"
  echo "  2. edit ${CONF_DIR}/repos.yml      (your repo[s])"
  echo "  3. sudo systemctl start poll-ci"
  echo "  4. journalctl -u poll-ci -f"
fi
