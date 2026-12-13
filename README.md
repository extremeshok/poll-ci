# poll-ci

<a href="https://extremeshok.github.io/poll-ci/"><img align="right" width="192" src="docs/assets/watcher.webp" alt="A tabby sleeps on a computer with a green check mark"></a>

**Self-hosted CI for GitHub, without webhooks.** Run checks on a Docker host
behind NAT or a firewall. One watcher polls your branches, runs each check in
a fresh container and posts native **GitHub commit statuses**. No inbound ports,
listening server or database.

The [public GHCR image](https://github.com/extremeshok/poll-ci/pkgs/container/poll-ci)
includes the watcher, Go, Node.js, Python, native build tools, ShellCheck,
Hadolint and Gitleaks for Linux AMD64 and ARM64. Use it for checks or choose
your own image.

**[See it run](https://extremeshok.github.io/poll-ci/#how-it-works)** ·
**[Choose a starter config](https://extremeshok.github.io/poll-ci/#quickstart)** ·
[Quickstart](#quickstart) · [Bundled tools](#watcher-and-build-commands-in-one-image) ·
[Contribute](CONTRIBUTING.md)

[![Release](https://img.shields.io/github/v/release/extremeshok/poll-ci)](https://github.com/extremeshok/poll-ci/releases)
[![Container image](https://img.shields.io/badge/ghcr.io-poll--ci-blue?logo=docker&logoColor=white)](https://github.com/extremeshok/poll-ci/pkgs/container/poll-ci)
[![License](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

Try the bundled tools with just Docker. These commands need no GitHub token or
Docker socket mount.

```sh
image=ghcr.io/extremeshok/poll-ci:v1.7.0
docker run --rm --user runner "$image" go version
docker run --rm --user runner "$image" shellcheck --version
```

---

## Contents

- [Why poll-ci](#why-poll-ci)
- [How it works](#how-it-works)
- [Quickstart](#quickstart)
- [Tutorial: your first green check](#tutorial-your-first-green-check)
- [The `.poll-ci.yml` file](#the-poll-ciyml-file)
- [Run build commands with Docker](#watcher-and-build-commands-in-one-image)
- [Example configs](#example-configs)
- [Configuration](#configuration)
- [Deploying](#deploying)
- [Token setup](#token-setup)
- [Required status checks](#required-status-checks)
- [Operating poll-ci](#operating-poll-ci)
- [Security](#security)
- [Troubleshooting](#troubleshooting)
- [Limitations](#limitations)
- [FAQ](#faq)
- [Building from source](#building-from-source)
- [Deployment and verification plan](PRODUCTION.md)
- [Contributing](CONTRIBUTING.md)
- [License](#license)

---

## Why poll-ci

If you already have a Docker host, you can use its CPU and storage for
GitHub checks. A home lab, private VM or machine behind a firewall works as
long as it can reach GitHub and the registries your checks need. If GitHub
Actions minutes are tight, move your build and test commands into
`.poll-ci.yml`. The watcher uses its own check format and cannot execute
Actions workflow files.

- **One watcher for multiple repositories.** Point it at one branch or
  [give it a list](#watching-multiple-repos). It remembers tested commits.
- **Results where you review code.** Require the overall `ci` status or
  individual checks before merging. Inspect the watcher from the
  [terminal or an offline HTML report](#watcher-dashboard).
- **A small configuration file.** Put named commands in `.poll-ci.yml`.
  Run them in parallel, limit CPU and memory, or enable dependency caching.

Polling trades instant triggers for outbound-only requests. Each sweep checks
the branch tip, so intermediate commits can be skipped. Only watch branches
whose authors you trust. See [Security](#security) and [Limitations](#limitations).

### What it does *not* do (on purpose)

No hosted dashboard · no webhooks or inbound ports · no database or external queue · no
server↔agent split · no pipeline DSL (stages, `depends-on`, matrices, plugins,
conditionals, secret vaults) · no artifact/log hosting · no shared build outputs.
Just a flat list of named checks. Keeping these out is the whole point.

---

## How it works

The watcher sweeps the configured branches, then waits `POLL_INTERVAL`
seconds (60 by default) before starting the next sweep. For each branch it
follows these steps.

1. **Read HEAD** — `git ls-remote` returns the branch's tip SHA (a cheap
   outbound call). If poll-ci has already tested that SHA, it does nothing.
2. **Check out** — on a new SHA, it shallow-clones that commit.
3. **Read config** — `.poll-ci.yml` (or `.poll-ci.yaml`) from the repo root.
4. **Announce** — posts a `pending` status for the `ci` rollup and each
   `ci/<check>`.
5. **Run** — for each check, it creates a container from the repo's `image:`,
   streams the checkout in over `docker cp`, runs the command, and captures the
   exit code and output.
6. **Report** — posts `success`/`failure` per check with a one-line summary,
   then an overall `ci` rollup (`success` only if every check passed). Posts
   are retried on transient failures. The watcher saves undelivered final
   results for retry on later polls.
7. **Remember** — records only the SHA actually tested. A PR result alone
   cannot suppress the first branch run of that SHA. Old results expire after
   roughly six months, except for the last tested SHA of each watched branch.

Sources reach the check container over the Docker API (a streamed tar), so the
canonical deployment needs **nothing mounted but the Docker socket** — no shared
host work directory.

### What it looks like on GitHub

On the commit (and on any PR that includes it), you get native status checks:

```
✓ ci          all 3 checks passed
✓ ci/build    passed in 12s
✓ ci/test     passed in 48s
✓ ci/lint     passed in 3s
```

These are real commit statuses — usable as **required checks** in branch
protection, shown in the PR merge box, and visible via the API.

---

<a id="quickstart-60-seconds"></a>

## Quickstart

**1. Create a check file.** In a trusted repo, save the following as
`.poll-ci.yml` at the root. This starter runs the bundled tools in any repo.
For project tests, [pick a Go, Node.js, Python or lint example](https://extremeshok.github.io/poll-ci/#quickstart).

```yaml
image: ghcr.io/extremeshok/poll-ci:v1.7.0
checks:
  - name: tools
    run: go version && node --version && python3 --version
```

**2. Validate locally.** From the repo root, run the following command.
Docker pulls the image if needed. Validation checks the file without starting
jobs or connecting to GitHub. Commit and push the file once it passes.

```sh
docker run --rm -v "$PWD:/repo:ro" -w /repo \
  ghcr.io/extremeshok/poll-ci:v1.7.0 \
  --validate .poll-ci.yml
```

**3. Start the watcher.** On a dedicated Docker host, export a
[scoped `GITHUB_TOKEN`](#token-setup) with read access to contents and
read/write access to commit statuses. Replace `you/your-repo` and `main`.
The watcher controls the Docker daemon. [Only watch trusted branches](#security).

```sh
docker run -d --name poll-ci --restart always \
  -e GITHUB_TOKEN \
  -e REPO=you/your-repo \
  -e BRANCH=main \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v poll-ci-state:/var/lib/poll-ci \
  ghcr.io/extremeshok/poll-ci:v1.7.0
```

Follow the first sweep with `docker logs -f poll-ci`. Open the latest commit
on GitHub to see `ci/tools` and the overall `ci` status. Replace the smoke test
with your project's [own checks](#example-configs) and push again.

> **The two volumes.** The Docker socket lets poll-ci start your check
> containers (see [Security](#security)). The `poll-ci-state` volume persists
> the set of tested commits so a restart doesn't re-run them. Drop it and the
> bare socket-only form still works — it just re-tests the current HEAD once
> after each restart.

> **Deploying for real?** Skip the manual `docker run` and use the **one-command
> installer** for a boot-managed systemd service using the checked-out code.
>
> ```bash
> git clone https://github.com/extremeshok/poll-ci && sudo poll-ci/deploy/install.sh --build
> ```
>
> It builds the local checkout, disables registry updates and creates a 0600
> env file for your token — see [As a Docker service (systemd)](#as-a-docker-service-systemd).

---

## Tutorial: your first green check

A complete walk-through, from nothing to a green check-mark.

**1. Create a token.** A fine-grained PAT scoped to one repo, with
**Contents: Read-only** and **Commit statuses: Read and write**
(full steps in [Token setup](#token-setup)). Copy it.

**2. Add checks to your repo.** In the repo you want to test, create
`.poll-ci.yml` at the root. Here's one that always passes and one that always
fails, so you can see both colors:

```yaml
image: alpine:3.24
checks:
  - name: hello
    run: echo "poll-ci is working"
  - name: willfail
    run: exit 1
```

Commit and push it.

**3. Start the watcher** on a [dedicated Docker host](#security) with your
token exported as `GITHUB_TOKEN`. If the quickstart watcher is already
watching this branch, skip to step 4.

```bash
docker run -d --name poll-ci --restart always \
  -e GITHUB_TOKEN \
  -e REPO=you/your-repo -e BRANCH=main \
  -e POLL_INTERVAL=15 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v poll-ci-state:/var/lib/poll-ci \
  ghcr.io/extremeshok/poll-ci:v1.7.0
```

**4. Watch it work:**

```bash
docker logs -f poll-ci
# [you/your-repo@main] new commit a1b2c3d
# [you/your-repo@main] a1b2c3d ci/hello → success (passed in 0s)
# [you/your-repo@main] a1b2c3d ci/willfail → failure (exit 1: ...)
```

**5. See it on GitHub.** Open the commit (or run
`gh api repos/you/your-repo/commits/main/status --jq '.state'`). You'll see
`ci/hello` green, `ci/willfail` red, and the `ci` rollup red.

**6. Make it green.** Remove the `willfail` check and push again. When the
watcher finishes testing the new tip, both `ci/hello` and `ci` should be green.

---

## The `.poll-ci.yml` file

Lives at the **root of each watched repo** (named `.poll-ci.yml` or
`.poll-ci.yaml`). This is the entire schema:

```yaml
image: golang:1.26        # toolchain container the checks run in
                          #   optional → defaults to DEFAULT_IMAGE (alpine:latest)
checks:
  - name: test            # → commit status context "ci/test"
    run: go test ./...    # command, run as `sh -ec` inside `image`
    timeout: 900          # seconds (optional → DEFAULT_TIMEOUT, 1800)
  - name: lint
    run: golangci-lint run
scan: {}                  # optional: trivy source scan → "ci/trivy" (see below)
promote:                  # optional: fast-forward a branch on green (see below)
  branch: release
```

Validate the file before pushing, without credentials or Docker.

```bash
poll-ci --validate .poll-ci.yml
```

Configuration must be a single YAML document up to 1 MiB. Unknown fields
fail validation, as do symlinked repository check files. Check names must
be distinct ignoring case. Reserve `promote` for automatic promotion and
`trivy` when using the built-in scan.

**Rules and behavior**

- Each check becomes a commit status `ci/<name>`. An overall `ci` status rolls
  them up (`success` only if **every** check passed).
- A check **passes if its command exits `0`**. On failure the status
  description is the last line of output (stderr preferred) — e.g.
  `exit 1: FAIL: expected 4 but got 5`. A check that exceeds its `timeout` is a
  failure (`timed out after 15m0s`) and its container is killed.
- Checks run **in parallel by default** (up to `CHECK_CONCURRENCY`, default: the
  host CPU count), **each in its own fresh container** built from `image`, with the commit's files
  at `/repo` (the working directory). Set `CHECK_CONCURRENCY=1` to run them one at
  a time. `.git` is included too, but it's a **shallow, depth-1 clone** — full
  history and tags aren't fetched, so `git describe --tags` and `git log` beyond
  the tip won't work.
- **Concurrency and per-check resources.** By default a commit's checks run up to
  `CHECK_CONCURRENCY` (default: the host CPU count) at a time and **share the host
  CPUs** — checks are *not* pinned to one core, so a `go test` or a bundler still
  uses several.
  A check may *optionally* set `cpus:` and `memory:` (docker `--cpus`/`--memory`)
  to cap itself; `cpus:` is then also its **scheduler weight**, and poll-ci admits
  checks against a per-commit `CHECK_CPU_BUDGET` (default: the
  host CPU count) — so a heavy check (`cpus: 4`) reserves its slice and light ones
  can run together. The scheduler uses the global `CHECK_CPUS` if set,
  otherwise a weight of one. An oversized check runs alone. Only explicit
  limits cap CPU usage. Under parallelism each
  check's output is buffered and printed as one labeled block; a single serial
  check (`CHECK_CONCURRENCY=1`) streams live. Parallel blocks retain the last 2 MiB per check.
- **There is no shared workspace between checks** — this is not a pipeline. A
  check that needs dependencies must install them itself. Combine setup with the
  check rather than splitting them:

  ```yaml
  # ✗ "test" runs in a clean container and won't see install's node_modules
  - { name: install, run: npm ci }
  - { name: test,    run: npm test }

  # ✓ self-contained
  - { name: test, run: npm ci && npm test }
  ```

  (Tools like `go build` / `go test` are naturally self-contained.)
- **One `image:` per repo** — all of a repo's checks share it. For a polyglot
  repo, use an image that has every toolchain you need, or `install` what each
  check needs inside its `run`.
- `run` may be multi-line YAML (`run: |`). It is **not** interpolated by
  poll-ci; it's handed verbatim to `sh -ec` in the container, so normal shell
  (`&&`, `|`, `$(...)`, env vars) works.

### Watcher and build commands in one image

Starting with `v1.7.0`, the standard image works as a watcher, a check image
and a standalone build environment. Docker selects Linux AMD64 or ARM64.
Running with no arguments starts the watcher. Flags such as `--version` go
to poll-ci. A command runs directly, without a GitHub token or Docker socket.

```bash
image=ghcr.io/extremeshok/poll-ci:v1.7.0
docker pull "$image"
docker run --rm "$image" --version
docker run --rm --user runner "$image" go version
docker run --rm --user runner -v "$PWD:/repo:ro" -w /repo "$image" sh -ec 'node -v && git --version'
```

The Alpine 3.25 image includes Go 1.27.5 with race support, Node.js 26.15.0
and its native headers, Python 3, GCC/G++, Make, pkg-config, Cairo, Pango,
Pixman, JPEG and GIF development libraries. It also provides Git, Docker
CLI, Bash, curl, jq, OpenSSL, patch, flock, ShellCheck, Hadolint and Gitleaks.
Projects supply their own pinned package managers such as npm. Allow room
for the larger toolchain when upgrading a watcher.

To use these tools for checks, select this same image in `.poll-ci.yml` or set
`DEFAULT_IMAGE` on the watcher for repositories that omit `image:`. The existing
default stays `alpine:latest`. Each check still gets a separate container.

```yaml
image: ghcr.io/extremeshok/poll-ci:v1.7.0
checks:
  - name: test
    env:
      GOMAXPROCS: "2"
    run: go test -race ./...
```

#### Optional tools

For public binaries, set `POLL_CI_TOOLS` with Docker `-e` or under a check's
`env:`. The [DNSControl example](examples/optional-tool/.poll-ci.yml) pins both
builds of a release. The base image contains no DNSControl binary.

Each line has four space-separated fields in this order.

```text
NAME HTTPS_URL SHA256_FOR_AMD64 SHA256_FOR_ARM64
```

Use `{arch}` in the URL for `amd64` or `arm64`. Supply the two lowercase
SHA-256 digests from a trusted source. Each download must be a standalone
executable or a `.tar.gz` or `.tgz` containing the executable named `NAME` at
the archive root. The entrypoint checks the digest before extracting anything.
It adds the command to a temporary directory on `PATH` for this container.
A failed download, mismatched digest or existing command name stops the job.

On the watcher, `POLL_CI_TOOLS` sets a default for check containers. A check
can override it or set an empty string to opt out. The watcher never installs
the tools itself. Other images need their own support for this variable.
Cache priming and Trivy scans receive no check environment.

Use only public, literal values in `env:`. Docker receives each entry as
`NAME=value`, including empty strings. The runner does not expand variables or
copy the watcher's credentials. Keep tokens, signed URLs, state mounts and
the Docker socket out of build commands. Use `--user runner` for standalone
commands that need no root privileges and `--no-healthcheck` for long-running
standalone commands. The bundled health check monitors the watcher.

### Scanning the source with trivy (`scan:`)

Add a `scan:` block and poll-ci runs a [trivy](https://trivy.dev) **filesystem
scan of the checkout** as a built-in gate step, reported as the **`ci/trivy`**
commit status. A finding fails the gate exactly like a failing check — so paired
with `promote:`, reported findings block the deploy branch update. This is shift-left scanning of the
**source** (manifests, secrets, config), complementary to scanning built images
at deploy time. No GitHub token is needed.

Minimal — every field defaults:

```yaml
scan: {}
```

Full form, defaults shown:

```yaml
scan:
  image: aquasec/trivy:latest       # the trivy image (pin a digest for reproducibility)
  scanners: vuln,secret,misconfig   # trivy --scanners
  severity: HIGH,CRITICAL           # trivy --severity (a finding at/above this fails)
  ignore-unfixed: true              # only fail on vulnerabilities that have a fix
  path: .                           # sub-path under the repo to scan
  timeout: 1800                     # seconds (optional → DEFAULT_TIMEOUT)
  cache-volume: poll-ci-trivy-cache # key for the branch’s Trivy DB cache
```

- The scan shares the check scheduler. It runs the image entrypoint with
  separate arguments against the copied checkout under `/repo`. A finding
  and an operational scanner error both block the gate, with distinct status
  messages.
- The engine derives the Docker volume name from its instance, watched
  branch and `cache-volume` key. Repository YAML cannot choose a literal
  host volume. PRs and one-off runs use disposable volumes. Allow network
  access for Trivy's database download and refresh.

### Caching dependencies (`cache:`)

To avoid re-downloading dependencies every run, poll-ci can keep a **clean
"golden" cache** per repo+branch and **copy it into each check container**. It is
**opt-in** — enable it with `CACHE=true` (and tune per repo with `cache:`).

> **When caching helps — and when it doesn't.** Because poll-ci is mount-free, the
> golden cache is **copied into every check container** (the price of needing
> nothing mounted but the Docker socket). That copy is only worth it when your
> checks are **download-dominated**. For **compute-bound** checks — `go test`,
> coverage, a webpack/vite build — the wall-clock is the compilation, which
> caching can't shorten, and at high `CHECK_CONCURRENCY` the concurrent copy-in
> can even add I/O contention. Measure your repo before enabling it; **parallelism
> (on by default) is the bigger, universal win.** Leave `CACHE` off unless a check
> spends real time on `npm ci` / `go mod download` / `pip install` over the
> network.

How the cache is isolated

- The golden cache is built by a **prime command** run in an *isolated* container,
  then copied into each check as a **private copy**. **Checks never write the
  golden back**. Trust the branch and its prime command. Keep secrets out of cache paths.
- It's **auto-detected** from ecosystem marker files: `go.mod` → `/go/pkg/mod` +
  `/root/.cache/go-build`, primed with `go mod download`; npm / yarn / pnpm / pip
  / poetry / cargo are detected similarly. Override per repo:

  ```yaml
  cache:
    paths: [/go/pkg/mod, /root/.cache/go-build]   # container dirs to persist
    prime: go mod download                        # run in a clean container to populate them
  ```

- A watched branch refreshes its cache on changes to detected dependency
  files, image reference, paths or prime command, and after
  `CACHE_REFRESH_HOURS` (24 by default). A zero interval disables timed refresh.
  PRs and `--once` runs only read the cache. Each repository's PRs use its
  first configured branch for cache lookup.
- Keep cache paths outside `/repo`, `/proc`, `/sys` and `/dev`. Prefer download
  caches such as `/root/.npm`. A failed prime or incomplete collection leaves
  the previous cache available. Checks must also pass with no cache.
- Monitor disk use under `WORK_DIR/cache/`. Stop the watcher before clearing
  cached files. The cache is separate from state and check history.

### Promoting a deploy branch on green (`promote:`)

Optionally, when **every check passes on a watched branch**, poll-ci can
fast-forward another branch to the tested commit. This turns "green on `master`"
into "`release` updated", so a deploy poller on your server can ship it — a
fully poll-based, GitHub-Actions-free CD pipeline:

```yaml
image: golang:1.26
checks:
  - name: test
    run: go test ./...
promote:
  branch: release         # on green of the watched branch, fast-forward this branch
```

- Runs **only for branch commits** — never for PR heads (`POLL_PRS`) or `--once`.
- The update is **fast-forward only** (GitHub rejects a non-fast-forward), so a
  `release` someone moved by hand is never clobbered — poll-ci reports the
  refusal instead. If the target branch doesn't exist yet, it's created.
- With `SHORT_CIRCUIT=true`, the runner rechecks the source tip before each
  attempt. A transient promotion failure leaves the tip eligible for a new
  run. A permanent refusal needs operator attention.
- The outcome is its own commit status, **`ci/promote`** (`success` / `error`),
  alongside the per-check statuses.
- This needs the token to have **`Contents: write`** (status reporting alone only
  needs `Commit statuses: write` + `Contents: read`). Promotion is opt-in, so the
  extra scope is required only when a repo asks for it; a token without it yields
  a clear `ci/promote` failure rather than a silent no-op.

#### Heartbeat (dead-man's-switch for the promotion pipeline)

poll-ci is a single container on one host holding one token. If it dies, the
token expires, or the gate silently goes red, `release` just stops advancing and
nobody is paged. [`deploy/heartbeat-monitor.sh`](deploy/heartbeat-monitor.sh)
(run from [`poll-ci-heartbeat.timer`](deploy/systemd/poll-ci-heartbeat.timer))
closes that gap. It alerts when the container is stopped or unhealthy,
when the GitHub comparison fails or returns malformed data,
**or** the watched branch has led the target branch by more than `MAX_LAG`
commits **and** the target has not advanced for longer than `GRACE` (so a gate
that is merely in progress doesn't page you — only a genuine stall does). On
every healthy run it can also ping an external dead-man's-switch
(`HEARTBEAT_PING_URL`, e.g. healthchecks.io), so you're covered even if the
monitor or the whole host dies.

```bash
sudo deploy/install.sh --heartbeat     # installs the script + timer + heartbeat.env
sudoedit /etc/poll-ci/heartbeat.env   # set HEARTBEAT_REPO, branches and HEARTBEAT_ALERT_URL
```

Install `curl` and either `jq` or `python3` on the host. The monitor reads
literal values from `poll-ci.env`. If using `GITHUB_TOKEN_FILE`, the path
must also be readable on the host. Configure `HEARTBEAT_WATCH_BRANCH`
(default `master`) and `HEARTBEAT_TARGET_BRANCH` (default `release`).
The monitor sends healthy pings during the grace period. Inspect the journal
for alerts and delivery failures, even if the timer exited successfully.

---

## Example configs

Copy one into your repo as `.poll-ci.yml`. Ready-made files live in
[`examples/`](examples/).

**Go and ShellCheck in one image** — [`examples/bundled`](examples/bundled/.poll-ci.yml)

Use the [published poll-ci image](#watcher-and-build-commands-in-one-image)
for both checks. This example expects a Go module and shell scripts under
`deploy/`.

```yaml
image: ghcr.io/extremeshok/poll-ci:v1.7.0
checks:
  - { name: test, run: go test ./..., timeout: 600 }
  - { name: shellcheck, run: shellcheck deploy/*.sh }
```

**Go** — [`examples/go`](examples/go/.poll-ci.yml)

```yaml
image: golang:1.26
checks:
  - { name: build, run: go build ./... }
  - { name: vet,   run: go vet ./... }
  - { name: test,  run: go test ./..., timeout: 600 }
```

**Node** — [`examples/node`](examples/node/.poll-ci.yml)

```yaml
image: node:22
checks:
  - { name: test, run: npm ci && npm test, timeout: 600 }
  - { name: lint, run: npm ci && npm run lint --if-present }
```

**Python** — [`examples/python`](examples/python/.poll-ci.yml)

```yaml
image: python:3.12
checks:
  - { name: test, run: pip install --no-cache-dir -r requirements.txt && pytest -q, timeout: 600 }
  - { name: lint, run: pip install --no-cache-dir ruff && ruff check . }
```

**Rust**

```yaml
image: rust:1
checks:
  - { name: test,  run: cargo test --all, timeout: 900 }
  - { name: clippy, run: rustup component add clippy && cargo clippy -- -D warnings }
```

**A plain shell / Makefile project**

```yaml
image: alpine:3.24
checks:
  - { name: ci, run: apk add --no-cache make && make test }
```

---

## Configuration

All configuration is environment variables.

| Variable          | Default                  | Meaning                                                       |
|-------------------|--------------------------|---------------------------------------------------------------|
| `GITHUB_TOKEN`    | *(one token source required)* | Token with Contents:read + Commit statuses:write |
| `GITHUB_TOKEN_FILE` | — | Path to a mounted token file. Set exactly one token source. |
| `REPO`            | —                        | Single repo to watch, `owner/name`                            |
| `BRANCH`          | `main`                   | Branch for `REPO`                                             |
| `REPOS_FILE`      | —                        | Path to a `repos.yml` (instead of `REPO`/`BRANCH`)            |
| `POLL_INTERVAL`   | `60`                     | Seconds between polls                                         |
| `POLL_CI_TOOLS` | empty | [Public tool URLs and checksums](#optional-tools) for check containers |
| `DEFAULT_IMAGE`   | `alpine:latest`          | Image used when a `.poll-ci.yml` omits `image:`               |
| `DEFAULT_TIMEOUT` | `1800`                   | Per-check timeout (seconds) when `timeout:` is omitted        |
| `WORK_DIR`        | `/var/lib/poll-ci`       | Scratch clones + state file (mount a volume here to persist)  |
| `STATE_FILE`      | `$WORK_DIR/state.json`   | Where the tested-SHA set is stored                            |
| `POLL_PRS`        | `false`                  | Also test open **same-repo** PR heads (see [Security](#security)) |
| `SHORT_CIRCUIT`   | `true`                   | Abort a run when a newer commit lands mid-run and jump to it ([why](#short-circuiting-superseded-runs)) |
| `MARK_SKIPPED`    | `false`                  | Post a terminal `ci` status on never-tested intermediate commits ([details](#marking-skipped-commits-mark_skipped)) |
| `CONCURRENCY`     | `1`                      | Repositories swept in parallel. Branches within one repo run sequentially. |
| `CHECK_CONCURRENCY` | *(host CPU count)*     | A commit's checks run in parallel up to this many; `1` = serial (old behavior) |
| `CHECK_CPU_BUDGET` | *(host CPU count)*      | Max summed per-check `cpus` admitted at once across a commit ([details](#the-poll-ciyml-file)) |
| `CACHE`           | `false`                  | **Opt-in** clean dependency-cache copy-in; `CACHE=true` enables it ([when it helps](#caching-dependencies-cache)) |
| `CACHE_REFRESH_HOURS` | `24`                 | Re-prime the golden cache at least this often (`0` = only when missing/stale) |
| `CHECK_MEMORY`    | *(unlimited)*            | Global `docker --memory` for check/scan containers, e.g. `2g` (per-check `memory:` overrides) |
| `CHECK_CPUS`      | *(unlimited)* | Global Docker CPU cap and scheduler weight. A check may override it. |
| `CHECK_PIDS`      | *(unlimited)*            | `docker --pids-limit` for check/scan containers, e.g. `4096`  |
| `IMAGE_REFRESH_HOURS` | `0` (never)          | Re-pull present check images this often, so `:latest` tags don't freeze at first pull |
| `GITHUB_API`      | `https://api.github.com` | HTTPS API base for GitHub Enterprise Server. HTTP is accepted on loopback only.                   |
| `GIT_HOST`        | `github.com`             | Git host for clones — set for GHES                            |
| `DOCKER_BIN`      | `docker`                 | Docker CLI to invoke                                          |

### Short-circuiting superseded runs

On a busy branch, commits can land faster than CI finishes. By default poll-ci
**short-circuits**: while a run is in flight it keeps watching the branch tip,
and the moment a newer commit appears it **aborts the stale run** (killing the
in-flight check container), marks every unfinished status on that commit
`superseded by <sha>` (checks that had already finished keep their real result),
and jumps straight to the newest commit — so you never wait on CI for a commit
that has already been replaced.

The runner rechecks the tip every `POLL_INTERVAL` seconds during a run and
again before promotion. Set `SHORT_CIRCUIT=false` to disable it
and run every commit you start to completion. With `POLL_PRS`, PR runs get the
same treatment: a force-push to the PR head aborts the now-stale run.

A superseded commit is *not* remembered as processed: if the branch is later
force-pushed **back** to it (a revert), it re-runs for real instead of keeping
its stale "superseded" statuses forever.

### Marking skipped commits (`MARK_SKIPPED`)

poll-ci tests branch **HEADs** only, so the intermediate commits of a fast
multi-commit push get no statuses at all — ambiguous on the commits page, and
they ride into a `promote:` branch untested. With `MARK_SKIPPED=true`, after
each branch run poll-ci compares the previously tested commit to the new one
and posts a single terminal `ci` status on every commit in between:

```
✗ ci    not tested — superseded by a1b2c3d
```

It is an `error` status on purpose — a green check would let branch protection
pass a commit that never ran. Off by default.

### Watching multiple repos

Point `REPOS_FILE` at a small list instead of `REPO`/`BRANCH`:

```yaml
# repos.yml
repos:
  - { repo: your-org/api, branch: main }
  - { repo: your-org/web, branch: develop }
  - { repo: you/side-project, branch: main }
```

```bash
docker run -d --name poll-ci --restart always \
  -e GITHUB_TOKEN \
  -e REPOS_FILE=/config/repos.yml \
  -v "$PWD/repos.yml:/config/repos.yml:ro" \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v poll-ci-state:/var/lib/poll-ci \
  ghcr.io/extremeshok/poll-ci:v1.7.0
```

### Run a single commit and exit (`--once`)

For ad-hoc runs, debugging a `.poll-ci.yml`, or re-running a commit. It ignores
state and exits non-zero if any check failed. Use a full 40- or 64-character
hexadecimal commit ID. This mode never promotes, records history or queues
failed status deliveries. Avoid running it while the watcher still has
undelivered results for the same commit.

```bash
docker run --rm \
  -e GITHUB_TOKEN -e REPO=you/your-repo \
  -v /var/run/docker.sock:/var/run/docker.sock \
  ghcr.io/extremeshok/poll-ci:v1.7.0 --once "$COMMIT_SHA"
```

`poll-ci --version` prints the build version.

---

## Deploying

### Container images

The [GitHub Container Registry](https://github.com/extremeshok/poll-ci/pkgs/container/poll-ci)
publishes images for `linux/amd64` and `linux/arm64`. The
[v1.7.0 release notes](https://github.com/extremeshok/poll-ci/releases/tag/v1.7.0)
list the image digest and the source revision printed by `--version`. This
image includes validation, the offline dashboard and the build tools.

This README tracks the source checkout. Git releases and container tags
are published separately. For unreleased changes, build locally or verify
the exact revision tag first.

```bash
# From the checked-out revision, verify the candidate before using it.
image="ghcr.io/extremeshok/poll-ci:git-$(git rev-parse HEAD)"
docker buildx imagetools inspect "$image"
docker run --rm "$image" --version
```

`ghcr.io/extremeshok/poll-ci:latest` tracks the public update channel.
Use a verified digest for a fixed production installation. A revision tag
is available only when that commit has been built and pushed.

Prefer building your own? `docker build -t poll-ci .` from a checkout — the
[`Dockerfile`](Dockerfile) builds the watcher and [bundled commands](#watcher-and-build-commands-in-one-image) together.

### docker run

The [Quickstart](#quickstart) command, with `--restart always`, is a
complete deployment. It survives reboots (Docker restarts the container) and
restarts (the state volume means tested commits aren't re-run).

### docker compose

Use the included [`docker-compose.yml`](docker-compose.yml):

```bash
export GITHUB_TOKEN=github_pat_xxx
cp repos.example.yml repos.yml      # then edit it
docker compose up -d               # pulls ghcr.io/extremeshok/poll-ci
```

### As a Docker service (systemd)

To have **systemd** start/stop the container — boot integration, `systemctl`
control, logs via `journalctl` — instead of relying on Docker's `--restart`, use
the bundled unit + installer in [`deploy/`](deploy):

```bash
# from a checkout on the host:
sudo deploy/install.sh --build     # build this checkout and disable registry updates
sudoedit /etc/poll-ci/poll-ci.env  # set GITHUB_TOKEN  (this file is 0600)
sudoedit /etc/poll-ci/repos.yml    # uncomment the example and choose trusted repos
sudo systemctl start poll-ci
journalctl -u poll-ci -f
```

`install.sh` writes config under `/etc/poll-ci/` (never overwriting an existing
env file), installs [`poll-ci.service`](deploy/systemd/poll-ci.service), and pins
the image with a drop-in. The unit runs the container in the **foreground**, so
`systemctl stop` is a graceful `docker stop` — poll-ci catches SIGTERM, the
in-flight check unwinds, and it simply re-runs that commit on the next start.
Manage it the usual way:

```bash
sudo systemctl status poll-ci
```

### As a plain binary (systemd)

poll-ci is a single binary; it shells out to `git` and `docker`, both of which
must be on `PATH` (and the user must be able to run `docker`). Install it
on a Linux host with Go 1.26 or later. From a verified source checkout, run
the following commands.

```bash
go build -trimpath -o poll-ci .
sudo install -m 0755 poll-ci /usr/local/bin/
```

Create a mode 0600 environment file containing the token. A minimal systemd
unit for one repository follows.

```ini
# /etc/systemd/system/poll-ci.service
[Unit]
Description=poll-ci
After=docker.service
Wants=docker.service

[Service]
EnvironmentFile=/etc/poll-ci/poll-ci.env
Environment=REPO=you/your-repo
Environment=BRANCH=main
Environment=WORK_DIR=/var/lib/poll-ci
ExecStart=/usr/local/bin/poll-ci
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl enable --now poll-ci
journalctl -u poll-ci -f
```

### Updating

```bash
docker compose pull && docker compose up -d   # pull the newest image and recreate
# not using compose?  docker pull ghcr.io/extremeshok/poll-ci && \
#   docker rm -f poll-ci && docker run …   (the run command from the quickstart)
```

State on the volume is preserved, so already-tested commits aren't re-run.

**Automatic updates (optional).** Two paths, depending on how you deployed:

- **systemd.** New installs enable daily updates with up to an hour of
  jitter. Reinstalling preserves the existing timer policy, image and
  container name. `--build` and `--noautoupdate` disable the timer. Use
  `--autoupdate` to enable it explicitly, including with `--build`.

  Only an active service with a matching container is eligible. Digest pins
  are skipped. The updater pulls the configured tag and restarts
  `poll-ci.service` only when the image ID changes. It waits up to 60 seconds
  for Docker health or stable running state on older images. On failure it
  restores the previous image tag and attempts rollback. Ordinary service
  starts use the local image when available.

  ```bash
  sudo systemctl start poll-ci-update.service
  journalctl -u poll-ci-update.service -n 50
  ```

- **docker compose.** The bundled compose file ships a profile that does the same
  via [watchtower]:

  ```bash
  docker compose --profile autoupdate up -d
  ```

  Watchtower polls the registry hourly and recreates poll-ci in place when its
  image digest changes (scoped by label to only touch poll-ci).

Either way, a new image landing mid-check is safe: poll-ci catches SIGTERM,
cancels the in-flight check, and re-runs that commit after the restart. If the
branch moved on while it was down, the interrupted commit's statuses are resolved
at startup (`interrupted by restart`) instead of lingering `pending`.

[watchtower]: https://containrrr.dev/watchtower/

---

## Token setup

Start with read access to contents and read/write access to commit statuses.

### Fine-grained PAT (recommended)

GitHub → *Settings → Developer settings → Fine-grained tokens → Generate new
token*:

1. **Repository access** → select the repos you want to watch.
2. **Permissions → Repository permissions**:
   - **Contents: Read-only**  (read the branch HEAD and clone) — bump to
     **Read and write** only if you use `promote:` (to fast-forward the deploy branch)
   - **Commit statuses: Read and write**  (post results)
   - **Pull requests: Read-only** when using `POLL_PRS=true`
3. Use `GITHUB_TOKEN` or mount a read-only secret and set `GITHUB_TOKEN_FILE`
   to its path inside the engine. Keep the token out of shell history.

### Classic PAT

A classic token with the **`repo`** scope also works (it's broader than
needed). Fine for private repos; use the fine-grained token to stay
least-privilege.

Git receives the authorization header through `GIT_CONFIG_*` environment
variables (Git 2.31 or later). The header stays out of command arguments and
the checkout's `.git/config`. Restrict access to the engine environment,
Docker API and logs. The runner scrubs the token and its Basic authentication
form from error summaries.

---

## Required status checks

Make poll-ci's results gate merges:

1. Repo → *Settings → Branches → Add branch protection rule*.
2. Enable **Require status checks to pass before merging**.
3. In the search box, pick `ci` (the rollup) and/or individual `ci/<name>`
   contexts.

> The contexts only appear in that list **after poll-ci has posted them at
> least once** — push a commit first, let poll-ci run, then add the rule.

---

## Operating poll-ci

### Watcher dashboard

These commands use the running container's local snapshot. They require no
GitHub requests, installed web server or inbound port. For a plain binary
run the same flags with the watcher's `WORK_DIR` or `STATE_FILE`.

```bash
docker exec poll-ci poll-ci --status
docker exec poll-ci poll-ci --status-json
docker exec poll-ci poll-ci --health
(umask 077 && docker exec poll-ci poll-ci --dashboard > poll-ci-report.html)
```

Open `poll-ci-report.html` in a browser. Search by repo, SHA or check name,
filter outcomes, and select a run to see its check timeline. Each export is
a snapshot. Export again after the next sweep for fresh data. The last 40
runs and any additional active runs are kept locally. The dashboard includes
promotion outcomes and separates interruptions from failures. GitHub's
`ci` rollup covers checks only. An outstanding delivery count means local
results may differ from GitHub.

The JSON and HTML contain repository, branch and check names, commit IDs,
timestamps in Unix milliseconds and outcomes. No check output, token or
commands are included. Keep exports private. Docker's `--health` probe
requires the exclusive watcher lock and a fresh activity file. It tests
local liveness. Inspect branch errors, status delivery and the promotion
heartbeat separately.

### Logs and state

**Watch logs** (engine logs go to stderr; live check output to stdout — both via
`docker logs`):

```bash
docker logs -f poll-ci
```

**Inspect state carefully.** `STATE_FILE` contains tested commits,
interrupted runs and any queued terminal status descriptions. Treat it as
sensitive. The adjacent `.lock` file identifies this deployment and
prevents a second writer. The `.status` file holds the dashboard snapshot.

**Re-run a commit** (e.g. after fixing a flaky check) — `--once` ignores state:

```bash
docker run --rm -e GITHUB_TOKEN -e REPO=you/your-repo \
  -v /var/run/docker.sock:/var/run/docker.sock \
  ghcr.io/extremeshok/poll-ci:v1.7.0 --once "$COMMIT_SHA"
```

For a targeted recovery or upgrade, follow the [operations plan](PRODUCTION.md).
Deleting the entire state file also loses any pending reports and forces
all current tips through CI again.

**Watch open pull requests too** — set `POLL_PRS=true`. poll-ci will also test
the head commit of each open PR **whose branch lives in the same repo**. PRs
from forks are skipped on purpose (see [Security](#security)).

**Startup housekeeping.** The watcher reclaims only check containers and
checkout directories associated with its persistent instance ID. Older
versions used different labels and directory names. Inspect any leftovers
individually before cleanup. Each sweep retries undelivered results and
reconciles interrupted statuses before polling branches.

---

## Security

poll-ci is small, but it runs commands from your repos in Docker. Read this.

- **The engine controls the host Docker daemon.** Give it a dedicated
  worker or VM. It streams the checkout to sibling containers. The normal
  check containers receive neither the socket nor the runner token.
  Limit Docker access to trusted operators.
- **Checks run arbitrary code from the repo.** Anyone who can push to a watched
  branch can run commands on your CI host. Only watch repos and branches you
  trust, and protect those branches.
- **PR polling runs contributor code.** With `POLL_PRS=true`, poll-ci tests open
  PRs — but **only those whose head branch is in the same repo**. Fork PRs are
  **skipped on purpose**, because running untrusted fork code next to the Docker
  socket is dangerous. Even so, enable it only where branch-push is restricted
  to people you trust.
- **Use a least-privilege token** — a fine-grained PAT scoped to just the
  watched repos, with only Contents:read + Commit statuses:write.
- **Keep secrets out of images, check files and command output.** A failure
  summary can be posted to GitHub or saved in the delivery queue. Use trusted
  images and pin digests where repeatability is required.
- The engine always needs Docker for checks, even when installed directly
  as a Go binary.

---

## Troubleshooting

**Statuses never appear on GitHub.**
Check `docker logs poll-ci`. Common causes: wrong/expired `GITHUB_TOKEN`, the
token lacks **Commit statuses: write**, or the token can't see a private repo.
A `403`/`404` in the logs on `set status` points at token permissions.

**Log says `no .poll-ci.yml at repo root`.**
The file must be at the repository root on the watched branch, named
`.poll-ci.yml` or `.poll-ci.yaml`. poll-ci posts a single red `ci` status saying
this, so it's visible on the commit too.

**A check fails with `exit 127: sh: <tool>: not found`.**
The command isn't available in the `image:` you chose. Pick an image that has
the tool (e.g. `golang:1.26`, `node:22`), or install it inside the `run`.

**`docker: command not found` or socket permission denied.**
The engine container needs the Docker socket mounted
(`-v /var/run/docker.sock:/var/run/docker.sock`). Running the binary directly?
The host user must be able to run `docker` (in the `docker` group).

**`branch "main" not found`.**
Wrong `BRANCH`, or the repo's default branch is `master`/something else. Set
`BRANCH` to match.

**Image pulls fail with Docker Hub rate limits.**
Unauthenticated Docker Hub pulls are rate-limited. `docker login` on the CI
host, or use images from a registry/mirror you control.

**It only tested the latest commit, skipping ones in between.**
By design — poll-ci tests the current **HEAD** of each branch per poll. If you
push 3 commits between polls, it tests the tip. Lower `POLL_INTERVAL` to catch
more, but it never tests every intermediate commit of a fast push. Set
`MARK_SKIPPED=true` to at least stamp the skipped commits with a terminal
status instead of leaving them blank.

**A commit is stuck on a yellow "pending" status.**
Inspect `--status` and the logs for reporting errors. Check GitHub token
permissions and rate limits. The watcher retries up to 20 queued terminal
results per sweep, subject to cooldown and a recovery time budget. Permanent
API errors are retried after at least an hour. A failed reconciliation lookup
leaves the run eligible for the next sweep.

**It re-ran a commit after I recreated the container.**
You didn't mount the state volume (`-v poll-ci-state:/var/lib/poll-ci`). Without
it, state is lost on recreate and the current HEAD is re-tested once.

**GitHub Enterprise Server.**
Set `GITHUB_API=https://ghe.example.com/api/v3` and `GIT_HOST=ghe.example.com`.

---

## Limitations

Stated plainly, so there are no surprises:

- **Polling latency.** Each sweep waits for the previous sweep to finish plus
  `POLL_INTERVAL`. Long runs can delay a busy watcher.
- **Tests HEAD only.** Each poll tests the branch tip; intermediate commits of a
  multi-commit push aren't individually tested (`MARK_SKIPPED` at least makes
  that visible on each skipped commit).
- **Parallel checks (default).** A repo's checks run up to `CHECK_CONCURRENCY`
  (default: the host CPU count) at a time, bounded by `CHECK_CPU_BUDGET`;
  `CHECK_CONCURRENCY=1` restores one-at-a-time. Repos are still swept one at a time
  by default — set `CONCURRENCY=N` to sweep several in parallel. Under parallelism
  each check's output is buffered into a labeled block (serial keeps live streaming).
- **Dependency caching (opt-in).** With `CACHE=true`, a clean, auto-detected
  dependency cache is copied into each check (`cache:` customizes). Off by default
  because the copy-in only pays off for download-heavy checks ([details](#caching-dependencies-cache)).
  Docker *image* layers are cached by the host daemon regardless.
- **One image per repo**, shared by all its checks.
- **No secrets management, no artifacts, no logs UI.** Output lives in
  `docker logs`; the status description is a one-line summary.
- **Same-repo PRs only** when `POLL_PRS` is on; forks are skipped for safety.

These are deliberate. If you've outgrown them, that's the signal to move to a
full CI (Woodpecker, Drone, Actions).

---

## FAQ

**Why polling instead of webhooks?**
So poll-ci needs **no inbound ports and no public endpoint** — only outbound
HTTPS to GitHub. That's what makes it work behind NAT, on a laptop, or inside a
locked-down network. The trade-off is polling latency.

**Why not Woodpecker / Drone / Jenkins?**
Choose poll-ci for a single outbound watcher and a flat list of Docker
checks. If you need a hosted build history, artifacts or complex pipelines,
consider a platform that provides those features.

**Does it survive restarts and reboots?**
Yes. The tested-SHA set is persisted to the state volume and `--restart always`
brings the container back after a reboot. Already-tested commits aren't re-run.

**Can I run checks in parallel / cache dependencies?**
As of v1.5, **parallel checks are on by default** (up to `CHECK_CONCURRENCY`, the
host CPU count) — `CHECK_CONCURRENCY=1` restores the old one-at-a-time behavior.
**Dependency caching is opt-in** (`CACHE=true`): it copies a clean, auto-detected
golden cache into each check, which helps **download-heavy** checks but not
compute-bound ones — so measure before enabling (see
[`cache:`](#caching-dependencies-cache)). (*Repos* are still swept one at a time by
default — `CONCURRENCY=N` sweeps several at once.)

**Does it work with private repos?**
Yes — give the token access to them.

**How do I run the engine outside Docker?**
Build the checkout with `go build -o poll-ci .` and run the binary on a host
with `git` and `docker` using the same environment variables.
See [Deploying](#deploying) for a systemd unit.

---

## Building from source

```bash
git clone https://github.com/extremeshok/poll-ci && cd poll-ci
go build -o poll-ci .          # local binary (needs git + docker on PATH to run)
go test -race ./...
go vet ./...
bash deploy/test.sh
docker build -t poll-ci .
```

See [the verification plan](PRODUCTION.md) for Docker integration tests and
upgrade checks. Start at [runner.go](runner.go) for execution,
[state.go](state.go) for recovery and [monitor.go](monitor.go) for activity
snapshots.

## License

[MIT](LICENSE)
