#!/usr/bin/env bash
# Update a running poll-ci.service, retaining the previous image until the
# replacement is up. Stopping an instance for maintenance must survive a timer.
set -euo pipefail

unit=poll-ci.service
if ! systemctl is-active --quiet "$unit"; then
  echo "$unit is not active, skipping update"
  exit 0
fi

# The installer writes both as simple unquoted values. Do not eval the unit
# environment or fall back to a different container if it can't be read.
settings="$(systemctl show "$unit" -p Environment --value)"
read -ra fields <<< "$settings"
image='' name=''
for field in "${fields[@]}"; do
  case "$field" in
    POLL_CI_IMAGE=*) image="${field#*=}" ;;
    POLL_CI_NAME=*)  name="${field#*=}" ;;
  esac
done
if [[ ! "$image" =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$ || ! "$name" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ]]; then
  echo "cannot read a valid POLL_CI_IMAGE and POLL_CI_NAME from $unit" >&2
  exit 1
fi
if [[ "$image" == *@* || "$image" == sha256:* ]]; then
  echo "poll-ci image pinned by digest, skipping update"
  exit 0
fi

# A pending configuration change needs an explicit restart by the operator.
# Otherwise a rollback might repoint an unrelated image tag.
running="$(docker container inspect -f '{{.State.Running}} {{.Config.Image}} {{.Image}}' "$name")"
read -r active source_image before <<< "$running"
if [[ "$active" != true || "$source_image" != "$image" || -z "$before" ]]; then
  echo "running container does not match $unit, skipping update" >&2
  exit 1
fi
docker pull -q "$image" >/dev/null
after="$(docker image inspect -f '{{.Id}}' "$image")"
if [[ "$before" == "$after" ]]; then
  echo "poll-ci already on current image ($after)"
  exit 0
fi

# systemctl may return before docker run has even created the new container.
# Require Docker health where available, otherwise a stable running instance.
wait_for_image() {
  local expected="$1" info id actual state last_id='' stable=0 attempt
  for ((attempt=0; attempt<60; attempt++)); do
    info="$(docker container inspect -f '{{.Id}} {{.Image}} {{if .State.Running}}{{if .State.Health}}{{.State.Health.Status}}{{else}}running{{end}}{{else}}stopped{{end}}' "$name" 2>/dev/null || true)"
    read -r id actual state <<< "$info"
    if [[ "$actual" == "$expected" && "$state" == healthy ]]; then
      return 0
    fi
    if [[ "$actual" == "$expected" && "$state" == running && "$last_id" == "$id" ]]; then
      stable=$((stable + 1))
      if ((stable >= 3)); then return 0; fi
    else
      stable=0
    fi
    last_id="$id"
    sleep 1
  done
  return 1
}

# Keep the old image out of dangling-image cleanup during the switch.
backup="poll-ci-rollback:$$-$RANDOM"
docker image tag "$before" "$backup"
echo "poll-ci image changed: $before -> $after, restarting $unit"
if systemctl try-restart "$unit" && wait_for_image "$after"; then
  docker image rm "$backup" >/dev/null
  echo "poll-ci is running $after"
  exit 0
fi

echo "update failed, restoring $before from $backup" >&2
docker image tag "$backup" "$image"
# Respect an explicit stop even if it arrived during the pull or restart.
if [[ "$(systemctl show "$unit" -p ActiveState --value)" != inactive ]]; then
  systemctl reset-failed "$unit"
  if ! systemctl restart "$unit" || ! wait_for_image "$before"; then
    echo "rollback failed, previous image retained as $backup" >&2
    exit 1
  fi
  echo "restored $before" >&2
fi
docker image rm "$backup" >/dev/null
exit 1
