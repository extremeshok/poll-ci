# Production verification and rollout

This plan covers the poll-ci engine, its Docker image, and the bundled systemd
deployment. A Git push changes the source tree. Hosts upgrade through a new
image or a local build. Verify the running image ID on each host separately.

## What changed and how to verify it

| Priority | Failure to guard against | Control | Evidence to require |
| --- | --- | --- | --- |
| 1 | A push between lookup and clone records a commit that never ran | Record only the checked-out object. Separate PR results from watched branch runs. | The checkout race test leaves the sampled SHA eligible. The branch still promotes after a PR run. |
| 1 | A stale green result advances a release branch | With short-circuiting enabled, recheck the source before promotion. Request a fast-forward. Retry transient failures while the tip remains eligible. | Force-push and rate-limit tests pass. Confirm the release ref and the actual green commit match. |
| 1 | A restart loses a final result or overwrites unrelated statuses | Record owned contexts before posting pending statuses. Save failed terminal deliveries and retry during later sweeps. | Restart, API failure and recovery tests pass. The outstanding delivery count drains in operation. |
| 1 | Two watchers share state or remove each other's containers | Lock each state file, persist an instance ID on its volume, scope both container and checkout cleanup. | A second writer is refused. Unrelated checkouts survive cleanup. |
| 1 | A malformed gate silently drops work | Validate one strict YAML document, refs, limits and status names. Restrict repository file reads and cache destinations. | All watched check files validate. Misspelled fields, duplicate names and repository config symlinks fail. |
| 1 | A timer replaces a local build, starts a stopped service or leaves a bad image running | Preserve installer choices, check the active image and verify the replacement. Restore the prior image if startup fails. | Deployment harness covers opt-out, pinned images, failed pulls and rollback. Verify systemd on the target. |
| 2 | Operators see a healthy container despite delivery or promotion problems | Expose watcher activity, undelivered results and per-ref problems. Check promotion progress separately. | Inspect status JSON and GitHub. Confirm a heartbeat and an alert reach the configured destinations. |
| 2 | Cache refresh publishes a partial set of directories | Stage the whole cache and metadata together. Invalidate on manifest, image reference, path or recipe changes. | Cold and warm checks both pass. A failed harvest preserves the last successful cache. |
| 2 | Parallel jobs exhaust a host or leave work running | Set measured concurrency and explicit Docker limits. Bound subprocess lifetime and remove check containers and anonymous volumes. | Test peak concurrency on the worker. Check memory, disk, duration, cancellation and cleanup. |
| 3 | Diagnosis requires sharing logs or opening a network port | Searchable local report with branch errors, recent results and a check timeline. | Open an export offline. Test keyboard navigation, status filters, empty history, narrow screens and long check names. |

Keep the outbound-only architecture. The dashboard stores metadata locally.
Avoid adding a token-bearing web endpoint, a second scheduler, a shared
writable checkout, or a separate database for this workload.

## Reproduce the release checks

Run these commands from the repository root. Use Go 1.26 or newer, Bash,
ShellCheck and either jq or Python 3. The deployment harness redirects its
installer and commands to a temporary directory. It needs no host privileges.

```bash
git remote get-url origin
git status --short --branch
git diff --check
test -z "$(gofmt -l *.go)"
go mod verify
go vet ./...
go test -race -count=1 -cover ./...
shellcheck deploy/*.sh
bash deploy/test.sh
go build -trimpath -o poll-ci .
./poll-ci --validate .poll-ci.yml
for file in examples/*/.poll-ci.yml; do ./poll-ci --validate "$file"; done
GITHUB_TOKEN=placeholder docker compose --profile autoupdate config --quiet
```

Run the Docker checks on an isolated worker with registry access. The
integration test creates disposable sibling containers and talks to a local
HTTP test server. It does not need GitHub credentials.

```bash
POLL_CI_TEST_DOCKER=1 go test -run '^TestDockerCacheRoundTrip$' -count=1 -v ./...
revision="$(git rev-parse HEAD)"
image="poll-ci:git-$revision"
docker build --pull --build-arg VERSION="$revision" -t "$image" .
docker run --rm "$image" --version
govulncheck ./...
trivy image --scanners vuln --severity HIGH,CRITICAL --exit-code 1 "$image"
```

## Verify the shared watcher and check image

Run the image harness for both platforms on a worker with native support or
full-system emulation. On an ARM Mac, Docker's AMD64 translation can exit
with status zero before a Go race-instrumented program reaches main. The
harness requires a clean synchronized run and detection of a deliberate
race. If translation fails, run the probe on Linux with an x86-64 kernel.
Use `TEST_DOWNLOADS=1` to check the optional public tool example
and rejection of a bad digest. The watcher test has no network or host socket.
The check integration test uses a local HTTP fixture for commit statuses.

```bash
revision="$(git rev-parse HEAD)"
for arch in amd64 arm64; do
  image="poll-ci:git-$revision-$arch"
  docker buildx build --platform "linux/$arch" --load --provenance=false \
    --build-arg VERSION="$revision" -t "$image" .
  TEST_DOWNLOADS=1 bash deploy/test-image.sh "$image" "linux/$arch"
  trivy image --platform "linux/$arch" --scanners vuln,secret --exit-code 1 "$image"
done
```

Refresh the digest-pinned Go and Node images and the matching Node license
together. Maintain Gitleaks separately in `deploy/gitleaks`. Verify the pinned
module graph and update the version stamp in the Dockerfile when it changes.
Check both upstream Hadolint release digests before updating the download URLs.

## Verify registry delivery

For a release candidate, build both platforms from the reviewed, clean
revision. Use the existing GHCR package. Push only after checking the
candidate on a test worker. Verify the resulting index by digest, including
the `linux/amd64` and `linux/arm64` manifests and the version printed by
each binary.

```bash
revision="$(git rev-parse HEAD)"
candidate="ghcr.io/extremeshok/poll-ci:git-$revision"
docker buildx build --platform linux/amd64,linux/arm64 \
  --build-arg VERSION="$revision" --tag "$candidate" --push .
docker buildx imagetools inspect "$candidate"
docker run --rm "$candidate" --version
```

A Git tag alone provides no evidence of a published image. Before promoting
a release, compare the candidate digest to its versioned registry tag.
Moving `latest` also rolls out to unattended installations. Treat that as
a separate release decision after a successful host trial.

## Upgrade an existing systemd host

1. **Identify the worker.** Confirm its hostname, SSH host key, unit, current
   image ID, state volume, active timers and watched branches. Record the
   previous source revision and image. Keep private identifiers in the
   operator's change record. Use the configured container name in place of
   `poll-ci` below. Confirm the installed unit uses the expected mounts.
2. **Check compatibility.** Validate the current check file from each watched
   repository. Fix unknown keys and case-insensitive name collisions.
   `promote` is reserved. Use a full SHA with `--once`. Use a single token
   source. Confirm access to contents and statuses, PR read access when
   enabled and write access to contents only for promotion.
3. **Prepare the candidate.** Build the image above from a clean checkout
   at the reviewed revision, or pull its verified digest. Test the host's
   actual environment and read-only repo list in a disposable container.
   The preflight parses local configuration. It cannot verify network access
   or token scopes.

   ```bash
   sudo docker run --rm --env-file /etc/poll-ci/poll-ci.env \
     -e REPOS_FILE=/config/repos.yml \
     -v /etc/poll-ci/repos.yml:/config/repos.yml:ro \
     "$image" --check-config
   ```

   Include any additional read-only token file mounts from your service.
   Check available disk and RAM. Size `CHECK_MEMORY`, `CHECK_PIDS`,
   `CHECK_CPUS`, `CHECK_CONCURRENCY` and `CONCURRENCY` for the largest
   expected combination of repositories and checks. Scheduler weights do
   not impose hard limits on uncapped containers.
4. **Back up and switch.** Wait for active runs and queued reports to drain.
   Suspend the update timer and wait for any update service to finish.
   Tag the running image locally for rollback. Stop the watcher gracefully.
   Take a private backup of the state volume, service files, drop-ins,
   scripts and configuration, and verify it can be read. Do not print the
   token. Keep the previous image until the new build has completed a sweep.
   Use the verified candidate and keep automatic changes disabled during
   the rollout.

   ```bash
   sudo POLL_CI_IMAGE="$image" deploy/install.sh --noautoupdate --start
   sudo systemctl is-active poll-ci.service
   sudo docker inspect -f '{{.Image}} {{.State.Health.Status}}' poll-ci
   sudo docker image inspect -f '{{.Id}}' "$image"
   sudo docker exec poll-ci poll-ci --version
   sudo docker exec poll-ci poll-ci --status
   sudo journalctl -u poll-ci.service -n 60 --no-pager
   ```

5. **Verify a real sweep.** Wait for Docker health and confirm the IDs
   match. Check every ref's poll time and SHA. On a trusted test branch,
   verify a failing check blocks promotion, a green check posts terminal
   contexts and only the expected target advances. Confirm the queue drains
   and no completed check containers linger. A local health result alone
   proves neither GitHub delivery nor promotion. Inspect the heartbeat
   journal and independently verify alert receipt where configured.
6. **Resume the intended update policy.** Keep the timer disabled for a
   locally built or pinned candidate. For a tracked registry tag, set the
   intended image explicitly and enable updates only after verifying the
   tag resolves to the approved build. Ensure systemd and Watchtower never
   both manage one container. Record the observed revision, digest, time
   and results.

## Migration and rollback

- The first load of legacy state keeps each branch's recorded last result.
  Older entries may represent PR-only or untested sampled SHAs. They still
  deduplicate PRs and can run once if they become a branch tip. State
  without a recorded last result can therefore trigger a branch run.
- Trivy cache names are now scoped by instance, watched branch and cache
  key. Expect a fresh database download. Inspect older volumes individually
  and remove them only after verifying that no service needs them.
- The watcher saves a private JSON state file, a persistent `.lock`
  identity and an independent `.status` history. Preserve the lock file
  across normal restarts. Never clone a live state volume into a second
  watcher on the same Docker daemon. Old containers and `co-*` directories
  with legacy names require individual ownership checks before removal.
- If the unit fails to become healthy, the wrong SHA is checked, reports
  accumulate or promotion is incorrect, stop the rollout. Keep the timer
  off, stop the new watcher and preserve its state for investigation.
  Restore the previous unit, drop-ins, scripts, settings and known-good
  image. Use a compatible state backup when reverting across schemas.
  Account for statuses posted since the backup before resuming. Run
  `systemctl daemon-reload`, start the service and repeat the live checks.
- The timer's image rollback protects startup. It cannot reverse a branch
  update or restore a previous state schema. Investigate any incorrect
  promotion separately with the repository owner. Avoid force-pushing a
  deployment branch during recovery.

## Ongoing operations

Watch for repeated polling failures, outbox growth, promotion lag beyond
the grace period, timeout or exit 137 clusters, and disk growth in the cache
and logs. Review resource limits using measured check durations. After
rotating a token, restart the watcher and verify a fresh status and any
configured promotion. Re-run the release checks after dependency, engine,
Docker or systemd updates.
