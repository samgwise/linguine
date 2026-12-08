# Project rules

## Validate with the linter before pushing
`go build`, `go vet`, `gofmt` and `go test` do not catch linter-only issues — for example the `misspell` spellchecker (see `.golangci.yml`), which runs with a US dictionary plus an Australian-English exclusion list. Before pushing, and as part of any validation pass, run the linter exactly as CI does:

```
golangci-lint run --timeout 5m
```

A lint failure caught this way is fixed in seconds instead of after a CI round-trip. When adding Australian spellings to comments, remember the exclusion list matches whole words — each inflection (e.g. `labelled` vs `labelling`) needs its own entry.

## Use podman or WSL for testing on Windows
This project is developed on Windows, but some of its tests assume Linux — `internal/resource`'s tests exec `#!/bin/sh` scripts and fail natively with "executable file not found in %PATH%". Run the suite in a Linux environment instead of concluding the tests are broken:

```
podman machine start   # if not already running
podman run --rm -v "C:\Users\samgw\projects\linguine:/app" -w /app -e GOCACHE=/tmp/gocache -e GOMODCACHE=/tmp/gomodcache docker.io/library/golang:1.25 go test ./...
```

Notes:
- Set `GOCACHE`/`GOMODCACHE` inside the container; do not reuse the Windows module cache. The image matches the Go version in `go.mod` (1.25).
- Integration tests with tight timing assumptions (`internal/router`'s `TestPhase1aIntegration`: mesh heartbeats + SQLite) can hang on the slow Windows-mounted volume even though they pass natively. Verify with a fresh native run (`go test ./internal/router/ -count=1`) before treating a container hang as a regression.
