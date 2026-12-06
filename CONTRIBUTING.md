# Contributing to Berth

Thanks for helping. Berth is small and one person maintains it, so a focused
change with tests is easier to accept than a large one.

## Build and test

Copy these from `AGENTS.md`. Run them from the repository root.

    # the one command that proves the tree is sound: build, format, vet, all tests
    go build ./... && test -z "$(gofmt -l .)" && go vet ./... && go test ./...

    # the Windows node must keep cross-building (CI runs this too)
    GOOS=windows go build ./... && GOOS=windows go vet ./...

    # lint: the exact CI command; only `go` is needed on PATH
    go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run ./...

The proof command and lint must pass before you open a pull request, and CI must
be green before merge.

## Commits

One change per branch. Deliver it through a pull request against `main`. Do not
force-push a shared branch.

Commit subjects follow `<type>(<scope>): <summary>`, with type in `feat`, `fix`,
`refactor`, `test`, `docs`, `chore`, `ci` or `build`, for example
`fix(engines): read vLLM's window`.

## CHANGELOG

`CHANGELOG.md` follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Every notable change gets one line under `## [Unreleased]`, in the right
heading (`Added`, `Changed`, `Fixed`, `Removed`). The release notes and the
GitHub release body come from that section.

## Rules the project will not break

Read the invariants in [`AGENTS.md`](AGENTS.md). They include never killing a
process Berth did not start, granting a card only after the driver shows the
memory free, and the loopback default with the API key. A change that violates
one is not merged.

The repository also has no package managers and no Node or JavaScript build
step. The Go toolchain is the only harness.

## Drain and swap failures

If a drain, swap or lease never completes, use the Drain report issue form
(`.github/ISSUE_TEMPLATE/drain-report.yml`) and include the scenario number
from `contrib/chaos/README.md`, the GPU, the driver, `berth version` and
`berth events --format json` around the failure. Strip API keys, tokens and
private paths first.

For other bugs, use the Bug report form. For questions, use Discussions.

## Code of conduct

Participation is covered by [`CODE_OF_CONDUCT.md`](CODE_OF_CONDUCT.md).
