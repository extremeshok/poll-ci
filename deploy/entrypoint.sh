#!/bin/bash
# Keep the watcher and all of its flags on the original code path. Optional
# downloads belong to fresh command containers, never the watcher process.
set -euo pipefail
case ${1-} in
  ''|-*) exec /usr/local/bin/poll-ci "$@" ;;
  poll-ci|/usr/local/bin/poll-ci) exec "$@" ;;
esac

die() { echo "poll-ci: $*" >&2; exit 1; }

if [[ -n ${POLL_CI_TOOLS:-} ]]; then
  case $(apk --print-arch) in
    x86_64) arch=amd64 ;;
    aarch64) arch=arm64 ;;
    *) die "unsupported tool architecture" ;;
  esac
  bin=$(mktemp -d /tmp/poll-ci-bin.XXXXXXXX)
  while read -r name url amd64 arm64 extra; do
    [[ -n $name ]] || continue
    [[ $name =~ ^[a-zA-Z0-9][a-zA-Z0-9_.+-]*$ && $url == https://* && -z $extra &&
       $amd64 =~ ^[0-9a-f]{64}$ && $arm64 =~ ^[0-9a-f]{64}$ ]] ||
      die "expected POLL_CI_TOOLS lines with NAME HTTPS_URL AMD64_SHA256 ARM64_SHA256"
    if [[ -e $bin/$name ]] || command -v "$name" >/dev/null; then
      die "duplicate or existing command $name"
    fi
    url=${url//\{arch\}/$arch}
    digest=$amd64
    if [[ $arch == arm64 ]]; then digest=$arm64; fi
    curl -qfsSL --globoff --proto '=https' --proto-redir '=https' --retry 2 \
      --max-time 180 --max-filesize 268435456 -o "$bin/.download" -- "$url"
    printf '%s  %s\n' "$digest" "$bin/.download" | sha256sum --check --status ||
      die "SHA-256 mismatch for $name ($arch)"
    case $url in
      *.tar.gz|*.tgz)
        # Stream only the named member. Never extract archive paths into the job.
        (ulimit -f 524288; tar -xzOf "$bin/.download" -- "$name") > "$bin/$name"
        rm "$bin/.download"
        ;;
      *) mv "$bin/.download" "$bin/$name" ;;
    esac
    [[ -s $bin/$name ]] || die "missing executable $name"
    chmod 0755 "$bin/$name"
  done <<< "$POLL_CI_TOOLS"
  export PATH="$PATH:$bin"
fi
exec "$@"
