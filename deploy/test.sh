#!/usr/bin/env bash
# Isolated deployment regression tests. No root, running daemon or network needed.
set -euo pipefail
cd "$(dirname "$0")"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp"/{bin,etc/systemd/system,usr/local/bin}
export PATH="$tmp/bin:$PATH" LOG="$tmp/commands" SANDBOX="$tmp"
unset GITHUB_TOKEN GITHUB_TOKEN_FILE GITHUB_API POLL_CI_IMAGE POLL_CI_NAME DOCKER_BIN
fail() { echo "FAIL: $*" >&2; cat "$LOG" >&2; exit 1; }
expect() { grep -Fq -- "$1" "$LOG" || fail "missing $1"; }
reject() { if grep -Fq -- "$1" "$LOG"; then fail "unexpected $1"; fi; }
: > "$LOG"

cat > "$tmp/bin/id" <<'SH'
#!/bin/sh
echo 0
SH
cat > "$tmp/bin/systemctl" <<'SH'
#!/bin/bash
echo "systemctl $*" >> "$LOG"
case "$1" in
  is-active) [[ "$SCENARIO" != inactive ]] ;;
  show)
    if [[ "$*" == *ActiveState* ]]; then
      echo active
    else
      echo "POLL_CI_NAME=custom POLL_CI_IMAGE=${TEST_IMAGE:-registry:5000/acme/ci:v1}"
    fi ;;
  try-restart) [[ "$SCENARIO" != restart-failed ]] ;;
  restart) touch "$SANDBOX/restored" ;;
esac
SH
cat > "$tmp/bin/docker" <<'SH'
#!/bin/bash
echo "docker $*" >> "$LOG"
case "$1 $2" in
  'container inspect')
    case "$4" in
      *Config.Image*) echo "true registry:5000/acme/ci:v1 sha256:old" ;;
      *'{{.Id}}'*)
        if [[ -f "$SANDBOX/restored" ]]; then echo "a sha256:old healthy"
        elif [[ "$SCENARIO" == unhealthy ]]; then echo "b sha256:new unhealthy"
        elif [[ "$SCENARIO" == legacy ]]; then echo "b sha256:new running"
        else echo "b sha256:new healthy"
        fi ;;
      *) echo "${CONTAINER_STATUS:-running}" ;;
    esac ;;
  'pull -q') [[ "$SCENARIO" != pull-failed ]] ;;
  'image inspect')
    if [[ "$SCENARIO" == unchanged ]]; then echo sha256:old; else echo sha256:new; fi ;;
  'image tag'|'image rm'|'build -t') ;;
  *) exit 1 ;;
esac
SH
cat > "$tmp/bin/sleep" <<'SH'
#!/bin/sh
exit 0
SH
cat > "$tmp/bin/curl" <<'SH'
#!/bin/bash
echo "curl $*" >> "$LOG"
case "$*" in
  *'/compare/'*)
    cat > "$SANDBOX/headers"
    if [[ "$SCENARIO" == api-failed ]]; then exit 22; fi
    cat "$SANDBOX/response" ;;
  *'--config -'*) cat >> "$LOG" ;;
esac
SH
chmod +x "$tmp/bin/"*

# Redirect only the test copy of the installer into a private filesystem tree.
cp -R systemd "$tmp/"
sed -e "s|/etc/poll-ci|$tmp/etc/poll-ci|g" \
    -e "s|/etc/systemd/system|$tmp/etc/systemd/system|g" \
    -e "s|/usr/local/bin|$tmp/usr/local/bin|g" install.sh > "$tmp/install.sh"
cp heartbeat-monitor.sh autoupdate.sh "$tmp/"
install_ci() { bash "$tmp/install.sh" "$@" > "$tmp/installer.log" 2>&1; }
POLL_CI_NAME=custom POLL_CI_IMAGE=local/ci:v1 install_ci --heartbeat
expect 'enable --now poll-ci-update.timer'
expect 'enable --now poll-ci-heartbeat.timer'
conf="$tmp/etc/poll-ci"
units="$tmp/etc/systemd/system"
echo 'repos: [{repo: example/project}]' > "$conf/valid.yml"
cp "$conf/repos.yml" "$conf/placeholder.yml"
cp "$conf/valid.yml" "$conf/repos.yml"
if install_ci --start; then fail "started with placeholder credentials"; fi
echo 'GITHUB_TOKEN=test-token' > "$conf/poll-ci.env"
cp "$conf/placeholder.yml" "$conf/repos.yml"
if install_ci --start; then fail "started with a placeholder repo"; fi
cp "$conf/valid.yml" "$conf/repos.yml"
echo 'HEARTBEAT_REPO=example/project' > "$conf/heartbeat.env"
install_ci --noautoupdate --start
expect 'disable --now poll-ci-update.timer'
expect 'restart poll-ci.service'
: > "$LOG"
install_ci
reject 'poll-ci-update.timer'
grep -qx 'Environment=POLL_CI_IMAGE=local/ci:v1' "$units/poll-ci.service.d/10-image.conf"
grep -qx 'Environment=POLL_CI_NAME=custom' "$units/poll-ci-heartbeat.service.d/10-name.conf"
grep -qx 'GITHUB_TOKEN=test-token' "$conf/poll-ci.env"
grep -qx 'repos: \[{repo: example/project}\]' "$conf/repos.yml"
grep -qx 'HEARTBEAT_REPO=example/project' "$conf/heartbeat.env"
install_ci --build
expect 'docker build -t local/ci:v1'
expect 'disable --now poll-ci-update.timer'
install_ci --autoupdate
expect 'enable --now poll-ci-update.timer'
if POLL_CI_NAME='invalid name' install_ci; then fail "invalid name accepted"; fi
echo 'PASS installer and reinstall'

update() {
  : > "$LOG"
  rm -f "$tmp/restored"
  SCENARIO="$1" bash autoupdate.sh > "$tmp/update.log" 2>&1
}
update inactive
reject 'docker '
TEST_IMAGE='registry:5000/acme/ci@sha256:pin' update pinned
reject 'docker '
update unchanged
expect 'docker pull -q registry:5000/acme/ci:v1'
reject 'try-restart'
if update pull-failed; then fail "pull failure ignored"; fi
reject 'try-restart'
for scenario in changed legacy; do
  update "$scenario"
  expect 'systemctl try-restart poll-ci.service'
  reject 'custom.service'
  reject 'systemctl restart '
  expect 'docker image rm poll-ci-rollback:'
done
for scenario in unhealthy restart-failed; do
  if update "$scenario"; then fail "update failure ignored"; fi
  expect 'docker image tag poll-ci-rollback:'
  expect 'systemctl restart poll-ci.service'
  grep -q 'restored sha256:old' "$tmp/update.log" || fail "rollback not verified"
done
echo 'PASS updates and rollback'

export HEARTBEAT_ENV_FILE="$conf/poll-ci.env" HEARTBEAT_REPO=example/project
export HEARTBEAT_WATCH_BRANCH=feature/test HEARTBEAT_TARGET_BRANCH=release
export HEARTBEAT_STATE_FILE="$tmp/state" HEARTBEAT_PING_URL=https://ping.invalid
export HEARTBEAT_ALERT_URL=https://alert.invalid
# shellcheck disable=SC2016 # Intentionally literal Docker env value.
printf 'IGNORED=$(touch %s/executed)\n' "$tmp" >> "$HEARTBEAT_ENV_FILE"
sha=0123456789012345678901234567890123456789
response() { echo "{\"ahead_by\":$1,\"base_commit\":{\"sha\":\"$sha\"}}" > "$tmp/response"; }
check() {
  : > "$LOG"
  SCENARIO="$1" bash heartbeat-monitor.sh 2> "$tmp/heartbeat.log"
  if grep -Eq '^curl .*https://(ping|alert).invalid' "$LOG"; then fail "webhook URL exposed"; fi
  if [[ "$1" == healthy ]]; then
    expect "$HEARTBEAT_PING_URL"
    reject "$HEARTBEAT_ALERT_URL"
  else
    expect "$HEARTBEAT_ALERT_URL"
    reject "$HEARTBEAT_PING_URL"
  fi
}
response 0
check healthy
[[ ! -e "$tmp/executed" ]] || fail "executed Docker env file"
expect '/compare/release...feature%2Ftest'
reject 'test-token'
grep -q 'Authorization: Bearer test-token' "$tmp/headers"
echo 'file-token' > "$tmp/token"
echo "GITHUB_TOKEN_FILE=$tmp/token" > "$HEARTBEAT_ENV_FILE"
response 1
HEARTBEAT_MAX_LAG=bad check invalid-config
check healthy
grep -q 'Authorization: Bearer file-token' "$tmp/headers"
grep -q "^$sha " "$tmp/state"
echo "$sha 1" > "$tmp/state"
check stalled
echo 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 1' > "$tmp/state"
check healthy
response 0
check healthy
[[ ! -e "$tmp/state" ]] || fail "stall clock not cleared"
CONTAINER_STATUS=unhealthy check stopped
reject '/compare/'
check api-failed
for data in '{}' 'not-json' '{"ahead_by":0}' '{"ahead_by":1,"base_commit":{"sha":"bad"}}'; do
  echo "$data" > "$tmp/response"
  check malformed
done
echo 'PASS heartbeat, grace, alerts and invalid responses'
