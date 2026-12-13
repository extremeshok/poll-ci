# Contributing to poll-ci

A useful first contribution can be as small as fixing a command you tried,
adding a working [example](examples/), or turning a bug into a failing test.
For larger changes, [describe the use case](https://github.com/extremeshok/poll-ci/issues/new?template=feature.yml)
so we can discuss how it fits a single, outbound-only watcher.

## Try a change locally

From the repository root, use Go 1.26 or newer to validate an example.
This checks the file without starting Docker, running its commands, or using a
GitHub token.

```sh
go run . --validate examples/go/.poll-ci.yml
```

To contribute an example, put a `.poll-ci.yml` in a new directory under
`examples/`. Each check gets a fresh container, so include any dependency
setup it needs. Validate the file and mention any prerequisites, such as a
lockfile or test script.

For a bug fix, add a regression test near the code you changed. For instance,
[config_test.go](config_test.go) covers invalid YAML and
[runner_test.go](runner_test.go) covers interrupted checks and retries.
Run these checks for Go changes. The race detector needs a C compiler.

```sh
go mod verify
gofmt -l *.go
go vet ./...
go test -race -count=1 ./...
```

Format any files listed by `gofmt`. For deployment changes, run
`bash deploy/test.sh` with jq or Python 3 available. It uses a temporary
directory and stand-ins for Docker and systemd. See [PRODUCTION.md](PRODUCTION.md)
for the optional Docker integration tests.

## Preview the website

GitHub Pages serves [docs/](docs/) directly from `main`. From the repository
root, run `python3 -m http.server 8000 --bind 127.0.0.1 --directory docs` and
open [localhost:8000](http://localhost:8000/). There is no build step.
Try the replay, copy and download buttons on both narrow and wide screens.
Validate changed YAML examples with `go run . --validate path/to/file.yml`.
Keep the image tag and listed tools in sync with the published GHCR image.

## Share your work

Fork the repo, make a branch and open a pull request against `main`. Explain
what changed, how you tested it and any setup users need to change. Include
local results because poll-ci skips pull requests from forks.

If something breaks, [report a bug](https://github.com/extremeshok/poll-ci/issues/new?template=bug.yml)
with the smallest example that reproduces it. Remove tokens, private repository
names and sensitive output from reports and screenshots.
