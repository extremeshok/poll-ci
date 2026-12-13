#!/usr/bin/env bash
# Run from the repository root with a locally loaded, single-platform image.
set -euo pipefail
image=${1:?usage: deploy/test-image.sh IMAGE linux/amd64-or-linux/arm64}
platform=${2:?specify linux/amd64 or linux/arm64}
case "$platform" in linux/amd64|linux/arm64) ;; *) exit 2 ;; esac
export DOCKER_DEFAULT_PLATFORM="$platform"
run=(docker run --pull never --rm --platform "$platform" --cap-drop ALL
     --tmpfs "/tmp:exec,mode=1777,size=450m" --read-only)
offline=("${run[@]}" --network none)
"${offline[@]}" -e POLL_CI_TOOLS=invalid "$image" --version
"${offline[@]}" -e GITHUB_TOKEN=test -e REPO=owner/test "$image" --check-config
"${offline[@]}" -v "$PWD/.poll-ci.yml:/checks.yml:ro" "$image" --validate /checks.yml
# Check the no-argument watcher, local health and SIGTERM without attaching
# the host socket, contacting GitHub or reusing production state.
watcher=$("${offline[@]}" -d -e GITHUB_TOKEN=test -e REPO=owner/test -e POLL_CI_TOOLS=invalid "$image")
trap 'docker stop -t 5 "$watcher" >/dev/null 2>&1 || true' EXIT
for _ in {1..20}; do
  if docker exec "$watcher" poll-ci --health >/dev/null 2>&1; then break; fi
  sleep 1
done
docker exec "$watcher" poll-ci --health
docker exec "$watcher" poll-ci --status-json >/dev/null
docker stop -t 10 "$watcher" >/dev/null
trap - EXIT

"${offline[@]}" -i --user runner -w /tmp -e GOMAXPROCS=2 -e GOCACHE=/tmp/go-cache \
  -e EXPECT_ARCH="${platform#linux/}" "$image" sh -es <<'CHECK'
test "$(id -u)" = 10001
test "$(go env GOARCH)" = "$EXPECT_ARCH"
test ! -S /var/run/docker.sock
test -z "${GITHUB_TOKEN:-}"
if command -v dnscontrol || command -v npm; then exit 1; fi
for cmd in git curl jq openssl make patch gcc g++ python3 flock; do command -v "$cmd"; done
git --version
docker --version
gitleaks version
hadolint --version
shellcheck --version
node --version
python3 --version
pkg-config --exists cairo pango pixman-1
echo '#include <node.h>' | g++ -std=c++20 -I/usr/local/include/node -fsyntax-only -x c++ -
# Under some user-mode CPU translators the sanitizer exits successfully
# before main. Check both execution and detection with the same binary.
cat > probe.go <<'GO'
package main
import ("os"; "sync")
func main() {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var n int
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if len(os.Args) == 1 { mu.Lock(); defer mu.Unlock() }
			n++
		}()
	}
	wg.Wait()
	if len(os.Args) == 1 && n == 2 { println("race-runtime-ok") }
}
GO
go build -race -o probe probe.go
result=$(./probe 2>&1)
if [ "$result" != race-runtime-ok ]; then
  echo "Go race runtime failed to start. Check CPU emulation. $result" >&2
  exit 1
fi
code=0
./probe deliberate-race > report 2>&1 || code=$?
test "$code" = 66
grep -q 'WARNING: DATA RACE' report
CHECK

# A failing setup must never start the command.
if "${offline[@]}" -e POLL_CI_TOOLS='invalid' "$image" true; then
  echo "Malformed tool definition accepted" >&2
  exit 1
fi
POLL_CI_TEST_IMAGE="$image" go test -count=1 -run '^TestDockerPollCIImage$' -v .

if [[ ${TEST_DOWNLOADS:-0} == 1 ]]; then
  pins=$(awk '/^        / {print $1}' examples/optional-tool/.poll-ci.yml | paste -sd ' ' -)
  "${run[@]}" --user runner -e POLL_CI_TOOLS="$pins" "$image" dnscontrol version
  bad=$(printf '%064d' 0)
  if output=$("${run[@]}" --user runner -e POLL_CI_TOOLS="${pins% * *} $bad $bad" "$image" true 2>&1) ||
     [[ $output != *'SHA-256 mismatch'* ]]; then
    echo "Expected the checksum gate to reject the download" >&2
    exit 1
  fi
fi
echo "$image passed on $platform"
