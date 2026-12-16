# Project rules

## Validate with the linter before pushing
`go build`, `go vet`, `gofmt` and `go test` do not catch linter-only issues — for example the `misspell` spellchecker (see `.golangci.yml`), which runs with a US dictionary plus an Australian-English exclusion list. Before pushing, and as part of any validation pass, run the linter exactly as CI does:

```
golangci-lint run --timeout 5m
```

A lint failure caught this way is fixed in seconds instead of after a CI round-trip. When adding Australian spellings to comments, remember the exclusion list matches whole words — each inflection (e.g. `labelled` vs `labelling`) needs its own entry.

## Test in a Linux container (Windows development)
This project is developed on Windows, but some of its tests assume Linux — `internal/resource`'s tests exec `#!/bin/sh` scripts and fail natively with "executable file not found in %PATH%". Run the suite in a Linux environment instead of concluding the tests are broken:

```
podman machine start   # if not already running
scripts/test-linux.ps1                                    # full suite
scripts/test-linux.ps1 -Race                              # race-enabled full suite
scripts/test-linux.ps1 -Run TestE2ERetarget ./internal/router
```

The script streams the working tree into the container as a tar archive and runs `go test` there — the tree is never bind-mounted. That matters for two reasons:
- On a bind mount, every file operation pays 9p/virtiofs latency and the suite slows to multiple minutes. With the tar-streamed tree the whole suite runs in about a minute.
- The Go build and module caches live in named podman volumes (`linguine-gocache`, `linguine-gomodcache`), so repeated runs are incremental and never touch the Windows module cache. The image matches the Go version in `go.mod` (1.25).

Untracked files are included in the archive — the script tests the working tree as it stands, not the committed state. If a container run ever hangs anyway, the script's 5-minute `-timeout` bounds the damage; verify with a fresh native run (`go test ./internal/router/ -count=1`) before treating it as a regression.

When an integration test asserts ordering between nodes (e.g. first-inserted wins a tie), it must pin that ordering itself: start the server, register the first node and wait for it, then start the next. Heartbeat processing races otherwise, and a blocking stub must honour the request context's cancellation so a failed test's cleanup cannot hang the run.
