# Runs the test suite in a Linux container without bind-mounting the working
# tree. The tree is streamed in as a tar archive and unpacked on the
# container's own filesystem (container-native I/O), while the Go build and
# module caches live in named podman volumes so repeated runs stay
# incremental.
#
#   scripts/test-linux.ps1                       # full suite
#   scripts/test-linux.ps1 -Race                 # race-enabled full suite
#   scripts/test-linux.ps1 -Run TestE2ERetarget -Count 8 ./internal/router
param(
    # Optional -run filter passed to go test.
    [string]$Run,
    # -count value passed to go test (1 by default; 0 disables caching).
    [int]$Count = 1,
    # Enable the race detector.
    [switch]$Race,
    # Package patterns to test. Defaults to the whole module.
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$Packages = @('./...')
)

$ErrorActionPreference = 'Stop'

# Resolve the repo root (the script lives in scripts/).
$root = git rev-parse --show-toplevel
if ($LASTEXITCODE -ne 0 -or -not $root) {
    throw 'not inside the linguine git checkout'
}
Push-Location $root
try {
    podman info *> $null
    if ($LASTEXITCODE -ne 0) {
        throw "podman is not reachable — run 'podman machine start' first"
    }

    $goArgs = @('-count', $Count, '-timeout', '5m')
    if ($Run) {
        $goArgs += @('-run', $Run)
    }
    if ($Race) {
        $goArgs += '-race'
    }
    $goArgs += $Packages

    # Cache volumes persist between runs; a first run pays the module
    # downloads, later ones are incremental. The env vars point Go's caches
    # at the volumes (the image's defaults live elsewhere).
    $volumes = @(
        '-v', 'linguine-gocache:/tmp/gocache',
        '-v', 'linguine-gomodcache:/tmp/gomodcache',
        '-e', 'GOCACHE=/tmp/gocache',
        '-e', 'GOMODCACHE=/tmp/gomodcache'
    )

    # The image matches the Go version in go.mod. No bind mount: on a
    # Windows-mounted volume every file operation pays 9p/virtiofs latency,
    # which multi-minutes the suite.
    # The tar excludes .git — not needed for testing, and the bulk of the
    # tree. Untracked files are included: this tests the working tree as it
    # stands, not the committed state.
    $image = 'docker.io/library/golang:1.25'
    # Arguments travel as argv ("$@"), never spliced into the shell string,
    # so regexes with pipes and other metacharacters stay intact.
    tar.exe -cf - --exclude=.git . |
        podman run -i --rm @volumes $image sh -c 'mkdir -p /app && tar -xf - -C /app && cd /app && exec go test "$@"' sh @goArgs

    exit $LASTEXITCODE
}
finally {
    Pop-Location
}
