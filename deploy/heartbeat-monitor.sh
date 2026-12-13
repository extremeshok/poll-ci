#!/usr/bin/env bash
# poll-ci-heartbeat checks the container and the progress of the promotion
# branch. Alerts go to the journal and optionally to a JSON webhook. A separate
# dead-man's-switch can detect failure of the monitor or the entire host.
set -uo pipefail
umask 077

# poll-ci.env is a Docker env file. Read only the required literal values.
# In particular, never source it as a shell script running as root.
ENV_FILE="${HEARTBEAT_ENV_FILE:-/etc/poll-ci/poll-ci.env}"
if [[ -r "$ENV_FILE" ]]; then
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%$'\r'}"
    case "$line" in
      GITHUB_TOKEN=*)      file_token="${line#*=}" ;;
      GITHUB_TOKEN_FILE=*) file_path="${line#*=}" ;;
      GITHUB_API=*)        file_api="${line#*=}" ;;
      POLL_CI_NAME=*)      file_name="${line#*=}" ;;
    esac
  done < "$ENV_FILE"
fi

REPO="${HEARTBEAT_REPO:-}"
WATCH="${HEARTBEAT_WATCH_BRANCH:-master}"
TARGET="${HEARTBEAT_TARGET_BRANCH:-release}"
MAX_LAG="${HEARTBEAT_MAX_LAG:-0}"
GRACE="${HEARTBEAT_GRACE_SECONDS:-2400}"
CONTAINER="${POLL_CI_NAME:-${file_name:-poll-ci}}"
ALERT_URL="${HEARTBEAT_ALERT_URL:-}"
PING_URL="${HEARTBEAT_PING_URL:-}"
STATE="${HEARTBEAT_STATE_FILE:-/var/lib/poll-ci/heartbeat.state}"
API="${GITHUB_API:-${file_api:-https://api.github.com}}"
TOKEN="${GITHUB_TOKEN:-${file_token:-}}"
TOKEN_FILE="${GITHUB_TOKEN_FILE:-${file_path:-}}"
DOCKER="${DOCKER_BIN:-docker}"

log() { printf '%s poll-ci-heartbeat: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }

json_body() {
  if command -v jq >/dev/null 2>&1; then
    jq -cn --arg body "$1" '{title:"poll-ci heartbeat",body:$body}'
  else
    python3 -c 'import json,sys; print(json.dumps({"title":"poll-ci heartbeat","body":sys.argv[1]}))' "$1"
  fi
}

# Webhook URLs often carry secret keys. Pass them as curl configuration
# over stdin and reject characters that could escape the quoted argument.
webhook() {
  local url="$1"
  shift
  [[ "$url" != *\"* && "$url" != *\\* && "$url" != *$'\n'* && "$url" != *$'\r'* ]] || return 1
  printf 'url = "%s"\n' "$url" |
    curl -qfgsS --proto '=https,http' -m 15 --config - "$@" >/dev/null 2>&1
}

alert() {
  local payload
  log "ALERT: $1"
  if [[ -n "$ALERT_URL" ]]; then
    if ! payload="$(json_body "$1")" ||
       ! webhook "$ALERT_URL" -H 'Content-Type: application/json' -d "$payload"; then
      log "warn: alert POST failed"
    fi
  fi
  exit 0
}

ping_ok() {
  [[ -n "$PING_URL" ]] || return 0
  webhook "$PING_URL" || log "warn: heartbeat ping failed"
}

# Encode Git refs as path components, including slashes in feature branches.
urlencode() {
  local LC_ALL=C value="$1" char i
  for ((i=0; i<${#value}; i++)); do
    char="${value:i:1}"
    case "$char" in
      [a-zA-Z0-9.~_-]) printf '%s' "$char" ;;
      *) printf '%%%02X' "'$char" ;;
    esac
  done
}

# Reject absent fields, invalid JSON and API errors instead of silently
# treating a failed compare as zero commits ahead.
compare_result() {
  if command -v jq >/dev/null 2>&1; then
    jq -er 'select((.ahead_by|type) == "number" and (.base_commit.sha|type) == "string") |
            [.ahead_by, .base_commit.sha] | @tsv'
  else
    python3 -c 'import json,sys
d = json.load(sys.stdin)
ahead, sha = d["ahead_by"], d["base_commit"]["sha"]
if type(ahead) is not int or type(sha) is not str: sys.exit(1)
print(ahead, sha)'
  fi
}

if [[ -z "$REPO" ]]; then
  log "HEARTBEAT_REPO is not set (owner/name), nothing to check."
  exit 0
fi
if [[ ! "$REPO" =~ ^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$ ||
      ! "$MAX_LAG" =~ ^(0|[1-9][0-9]{0,9})$ || ! "$GRACE" =~ ^(0|[1-9][0-9]{0,9})$ ]]; then
  alert "check HEARTBEAT_REPO, HEARTBEAT_MAX_LAG and HEARTBEAT_GRACE_SECONDS"
fi

status="$("$DOCKER" container inspect -f '{{if .State.Running}}{{if .State.Health}}{{.State.Health.Status}}{{else}}running{{end}}{{else}}stopped{{end}}' "$CONTAINER" 2>/dev/null)" || status=missing
case "$status" in
  running|healthy) ;;
  starting) log "container '$CONTAINER' is starting, deferring progress check"; exit 0 ;;
  *) alert "poll-ci container '$CONTAINER' is not healthy (state=$status) on $(hostname)." ;;
esac

if [[ -n "$TOKEN_FILE" ]]; then
  [[ -z "$TOKEN" ]] || alert "configure only one of GITHUB_TOKEN or GITHUB_TOKEN_FILE"
  TOKEN="$(cat -- "$TOKEN_FILE" 2>/dev/null)" || alert "cannot read GITHUB_TOKEN_FILE on the heartbeat host"
  [[ -n "$TOKEN" ]] || alert "GITHUB_TOKEN_FILE is empty"
fi
[[ "$TOKEN" != *$'\n'* && "$TOKEN" != *$'\r'* ]] || alert "invalid GitHub token"

# Compare returns ahead_by and base_commit in the page metadata. A single
# commit per page suffices, regardless of how many commits are outstanding.
# Supply the authorization header on stdin to keep it out of process listings.
headers() {
  printf 'Accept: application/vnd.github+json\n'
  if [[ -n "$TOKEN" ]]; then printf 'Authorization: Bearer %s\n' "$TOKEN"; fi
}
url="${API%/}/repos/$REPO/compare/$(urlencode "$TARGET")...$(urlencode "$WATCH")?per_page=1"
result="$(headers | curl -qfgsS --proto '=https,http' -m 25 -H @- --url "$url" 2>/dev/null | compare_result 2>/dev/null)" ||
  alert "GitHub compare failed for $REPO. Check network, token, branches, API limits and jq or python3."
read -r ahead release_sha <<< "$result"
if [[ "$result" == *$'\n'* || ! "$ahead" =~ ^(0|[1-9][0-9]{0,9})$ || ! "$release_sha" =~ ^[0-9a-f]{40}$ ]]; then
  alert "invalid GitHub compare response for $REPO"
fi

if ((ahead <= MAX_LAG)); then
  rm -f -- "$STATE" || alert "cannot clear heartbeat state"
  log "ok: $WATCH is $ahead commit(s) ahead of $TARGET (<= MAX_LAG=$MAX_LAG)."
  ping_ok
  exit 0
fi

# A changed target tip resets the clock. A changing source alone does not.
now="$(date +%s)"
prev_sha='' prev_since=''
if [[ -s "$STATE" ]]; then
  read -r prev_sha prev_since < "$STATE" || alert "cannot read heartbeat state"
  [[ "$prev_since" =~ ^[1-9][0-9]{0,10}$ ]] || alert "invalid heartbeat state timestamp"
fi
if [[ "$prev_sha" != "$release_sha" || -z "$prev_since" || "$prev_since" -gt "$now" ]]; then
  mkdir -p "$(dirname "$STATE")" || alert "cannot create heartbeat state directory"
  tmp="$(mktemp "$STATE.XXXXXX")" || alert "cannot create heartbeat state"
  if ! printf '%s %s\n' "$release_sha" "$now" > "$tmp" || ! mv -f "$tmp" "$STATE"; then
    rm -f "$tmp"
    alert "cannot save heartbeat state"
  fi
  log "note: $WATCH ahead of $TARGET by $ahead, starting stall clock."
else
  stuck_for=$((now - prev_since))
  if ((stuck_for > GRACE)); then
    alert "$WATCH is $ahead commit(s) ahead of $TARGET and $TARGET has not advanced for $((stuck_for/60))m. Check gate and promotion on $(hostname)."
  fi
  log "note: $WATCH ahead by $ahead, $TARGET unchanged for $((stuck_for/60))m (grace $((GRACE/60))m)."
fi
# A gate within its grace period is healthy.
ping_ok
exit 0
