## What and why

<!-- What changes, and what problem it solves. -->

## Linked issue

<!-- Fixes #123, or the issue this serves. -->

## Checklist

- [ ] The proof command from `AGENTS.md` passes: `go build ./... && test -z "$(gofmt -l .)" && go vet ./... && go test ./...`
- [ ] The Windows cross-build passes: `GOOS=windows go build ./... && GOOS=windows go vet ./...`
- [ ] Lint passes: `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run ./...`
- [ ] `CHANGELOG.md` has a line under `## [Unreleased]`
- [ ] A behavior change is called out here and in the CHANGELOG line
