# Security testing

What ForgeOps runs to find security problems, the exact command for each check, and what counts as a pass. The model is the layered testing production teams use: static analysis, dependencies, secrets, images, fuzzing, mutation, dynamic scans, and tests for the properties a multi-tenant platform must never lose.

Every finding gets its own page in the issue log (`JIT/security/`, kept out of git): what was wrong, how it was found, the failing test, the fix, and verification.

Status: **done** = built and run; **planned** = not built yet. Every command below was run as written on 2026-12-23 (Git Bash on Windows 11, Docker Desktop 29.3.1); they work the same on Linux.

---

## Summary

| # | Check | Tool | Status | Runs |
|---|---|---|---|---|
| 1 | Unit and integration tests | `go test` | done | every change |
| 2 | Race detector | `go test -race` (Linux) | done | every change |
| 3 | Static analysis | `go vet`, gofmt, staticcheck, gosec, actionlint | done | every change |
| 4 | Dependency vulnerabilities | govulncheck, `go mod verify` | done | every change, and at each phase boundary |
| 5 | Regression test seen red before each fix, and mutation checks | `go test` | done (mutation checks by hand) | every security fix and every new security test |
| 6 | Secret scan of the full git history | gitleaks | done (2026-12-23) | every push (CI `secrets`) |
| 7 | Container image scan | Trivy | done (2026-12-23) | every change to images or templates; weekly (CI `images`) |
| 8 | Fuzz tests on untrusted input | Go fuzzing | done (2026-12-23), 9 targets | seeds on every change; long runs per phase |
| 9 | Data-flow code scan | CodeQL | workflow written; first results after the first push | every pull request; weekly |
| 10 | Mutation testing, automated | gremlins | planned | after each phase |
| 11 | Dynamic scan of the running API | OWASP ZAP baseline | planned | after each phase |
| 12 | Tenant isolation matrix | Go tests | done (2026-12-23) | every change |
| 13 | Build network egress probe | Go test | done (2026-12-23); skips on the known gap until Phase 6 | every change to the builder or network |
| 14 | Supply chain | `go mod verify` (done, in CI), Syft, digest pinning (planned) | partly done | every change to dependencies or images |
| 15 | Run the checks in CI | GitHub Actions | done for 1-4, 6, 7, 9 (2026-12-23); first run on GitHub after the first push | every push to main and every pull request |

Deferred to their own phases: sandbox escape tests with a hostile repository (Phase 6), load and abuse tests (Phase 11), an outside penetration test (after Phase 13).

---

## When to run

Three schedules: a one-time catch-up, a gate after every phase, and extra tests tied to specific phases.

### Once (catch-up, done 2026-12-23)

Phases 0-4 were built and audited without these. Each was a one-time cost; after that they became permanent tests or CI jobs.

| Order | Check | Reason |
|---|---|---|
| 1 | Secret scan of the full history (6) | The repository is public, so a leaked secret is exposed already. Every day it stays undetected adds risk, and the fix (rotating the secret) can't wait for a phase boundary. |
| 2 | CI (15) | Without it, every "runs on every change" item depends on someone remembering. Setting it up early means the checks below are enforced from the moment they exist. |
| 3 | Container image scan (7) | Nine pinned images had never been scanned. govulncheck can't see their OS packages, so this was a blind spot. |
| 4 | Fuzz tests on untrusted input (8) | The parsers already handle input from tenants and GitHub. Fuzzing finds the inputs nobody writes by hand, which is the class of bug the Phase 3 audit found. Once written, they run forever. |
| 5 | Tenant isolation matrix (12) | Isolation is the property ForgeOps can never lose, and the earlier tests covered only some routes and write paths. The Phase 1 upsert bug got past tests that only tried inserts. |
| 6 | Build network egress probe (13) | The gap is known and accepted until Phase 6. Writing the test now, skipping with a pointer to the issue, keeps it visible in every test run, and Phase 6 gets its acceptance test ready-made. |

### After every phase (the gate before merging)

This works like a release checklist. A phase doesn't merge until every item is green or recorded with a reason, the same way the brief and the JIT docs are required.

| Check | Reason to repeat it every phase |
|---|---|
| Full suite with `-p 1`, plus the Linux race detector (1, 2) | The baseline. New concurrency code (leases, heartbeats, streams) is where races appear. |
| govulncheck, staticcheck, gosec (3, 4) | Go and its libraries get patched often, and each phase adds dependencies and code. |
| Container image scan (7) | Phases add and bump images. |
| Mutation checks on the tests the phase added (5, later 10) | Proves the new tests guard what they claim. Phase 4's mutation checks found a security test that didn't guard the line it was named for. |
| Fuzz targets for every new untrusted-input parser, plus a long fuzz run (8) | Each phase adds input paths: payloads, headers, files from repositories. |
| Isolation matrix extended to the phase's new routes (12) | Multi-tenant bugs hide in new write paths. The route guard fails until a new route has its case. |
| Security audit of the phase's diff, every finding logged in `JIT/security/` | Tools miss design flaws. The Phase 3 pack bomb and symlink chains were found by reading code, not by a scanner. |
| Dynamic scan of the running API (11) | Once a phase changes the API. |

### Tied to specific phases

Some tests only make sense once the feature they protect exists.

| Phase | Extra tests | Reason |
|---|---|---|
| 5: deploy, router, TLS | Dynamic scan against the router; one tenant's app can't reach another's container; TLS settings checked with testssl.sh; rollback runs exactly the same image digest | Tenant apps start receiving real traffic, and the router is the new public surface. |
| 6: gVisor | Build network egress probe (13) must pass with `FORGEOPS_EGRESS_ENFORCED=1`; hostile-repository escape attempts: read the host filesystem, reach the control plane, fork bomb, exhaust memory | Isolation is the centrepiece of the project. These tests are the evidence for the "Security model" README section. |
| 7: blob storage | A tenant can't read another tenant's blob by knowing its digest; garbage collection stays correct under concurrent pushes | Cross-tenant deduplication is safe only with proof of possession, and GC races lose data. |
| 8: logs | A tenant can't open another tenant's log stream; a stream is cut off at a size limit | A new read path across tenants, and an unbounded one. |
| 9: quotas, domains, secrets | Domain squatting; the 409 looks the same for "yours" and "someone else's"; rate limits; key rotation | Abuse controls arrive here, and each one is its own attack surface. |
| 11: reliability | Load and abuse: webhook floods, huge bodies, 50 concurrent builds | Behavior under pressure is a security property: a platform that falls over is a denial of service for every tenant. |
| 13: packaging | SBOM for every image, images pinned by digest, signed release images (14) | This is when ForgeOps ships images to other people. |
| After 13 | Outside penetration test | A fresh attacker finds what the authors are blind to. It's worth paying for only once the platform is feature-complete. |

---

## Setup

Run from the repository root.
```bash
docker compose -f deploy/docker-compose.yml up -d        # postgres, redis, minio, registry + the forgeops-build network
export TEST_DATABASE_DSN="postgres://forgeops:forgeops@localhost:5433/forgeops?sslmode=disable"
export TEST_REDIS_ADDR=localhost:6380

# For the docker commands below. Git Bash on Windows would otherwise rewrite paths like
# /repo into C:/Program Files/Git/repo; on Linux these lines change nothing.
export MSYS_NO_PATHCONV=1
REPO="$(pwd -W 2>/dev/null || pwd)"                       # the repo path in a form Docker accepts
MODCACHE="$(go env GOMODCACHE | tr '\\' '/')"             # Go's module cache, for the Linux container
```

Tool versions. CI uses the same ones; using `@latest` locally can give different results (it did: gosec found S1 only at v2.31.0).

| Tool | Version |
|---|---|
| Go (and the `golang` image) | 1.26.12 |
| staticcheck | `honnef.co/go/tools` v0.8.2 |
| gosec | `github.com/securego/gosec/v2` v2.31.0 |
| govulncheck | `golang.org/x/vuln` v1.11.0 |
| gitleaks | `ghcr.io/gitleaks/gitleaks:v8.30.1` |
| Trivy | `aquasec/trivy:0.77.0` |
| actionlint | `rhysd/actionlint:1.7.12` |

---

## 1. Unit and integration tests (done)

```bash
go test ./... -count=1 -shuffle=on -p 1
FORGEOPS_DOCKER_TESTS=1 go test ./internal/builder/ -count=1 -p 1 -v -timeout 30m   # real BuildKit daemons, about 8 minutes
FORGEOPS_NETWORK_TESTS=1 go test ./internal/git/ -count=1 -run TestCloneFromGitHub     # clones from github.com
```
- **Pass:** every package `ok`.
- **Why `-p 1`:** run in parallel, the packages open more connections than Postgres's default limit of 100 (`FATAL: sorry, too many clients already`).
- **Skipped without the env vars:** the queue tests (`TEST_REDIS_ADDR`), the builder tests (`FORGEOPS_DOCKER_TESTS`, which also need the registry from the compose file) and the GitHub clone test (`FORGEOPS_NETWORK_TESTS`).
- **What the builder tests cover:** a build pushes an image by digest and platform secrets stay out (`TestBuildPushesAnImageAndKeepsSecretsOut`), the tenant sees its own failing output, the memory limit and the time limit are reported as such, the disk limit stops a build and can't be dodged with a 0700 directory, a daemon's volume goes with it, the sweep keeps live daemons, every template builds (`TestEveryTemplateBuilds`), and the egress probe (13). No build daemon, and none of their volumes, may be left afterwards (counting containers alone missed audit finding H1, a volume per build):
```bash
docker ps -a --filter label=forgeops.role=build-daemon --format '{{.Names}}' | wc -l    # 0
docker volume ls -q -f dangling=true | wc -l          # the same number before and after the run
```

## 2. Race detector (done)

Windows needs cgo and gcc for `-race`, so it runs in a Linux container on the dev stack's network:
```bash
docker run --rm --network forgeops_default -v "$REPO:/src:ro" -v "$MODCACHE:/go/pkg/mod:ro" -w /src \
  -e GOFLAGS=-mod=mod -e GOTOOLCHAIN=local \
  -e TEST_DATABASE_DSN="postgres://forgeops:forgeops@forgeops-postgres-1:5432/forgeops?sslmode=disable" \
  -e TEST_REDIS_ADDR=forgeops-redis-1:6379 \
  golang:1.26.12 go test -race -p 1 -count=1 -shuffle=on ./...
```
- **Pass:** every package `ok`, and no `WARNING: DATA RACE`.
- `GOTOOLCHAIN=local`: use the container's Go instead of downloading one. The module cache is mounted read-only, so nothing is downloaded at all.

## 3. Static analysis (done)

```bash
go vet ./...
gofmt -l .                                                                   # must print nothing
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run github.com/securego/gosec/v2/cmd/gosec@v2.31.0 -quiet -exclude-dir=tmp ./...
docker run --rm -v "$REPO:/repo:ro" -w /repo rhysd/actionlint:1.7.12 -color=false   # the CI workflow files
```
- **Pass:** no output and exit 0 from each.
- **Suppressions:** a `#nosec` needs a comment saying why. The one today is in `internal/git/clone.go` (G301): checkout directories are 0755 because their modes travel into the image, where non-root runtime users must traverse them, and the workspace above them is 0700.

## 4. Dependency vulnerabilities (done)

```bash
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
go mod verify
```
- **Pass:** `No vulnerabilities found.` and `all modules verified`.
- **What govulncheck reports:** only vulnerabilities the code actually calls. Anything it reports is fixed by upgrading, never by waiting.
- **When:** at each phase boundary as well, because the standard library gets patched often.

## 5. Regression tests and mutation checks (done)

The rule for every security fix:
1. Write a test that shows the bug.
2. Run it against the unchanged code and copy the failing output into the issue page.
3. Fix the code.
4. Run the test again and see it pass.

Every test also includes a control case, so a fix can't pass by refusing everything.

**Mutation check**, for every new security test: put the bug back on purpose and check that the test fails, then restore the code. Example, the one that proved the symlink fuzzer works:
```bash
cp internal/git/clone.go /tmp/clone.go.bak
sed -i 's|	if resolved == ".." \|\| strings.HasPrefix(resolved, "../") {|	if resolved == ".." {|' internal/git/clone.go
grep -c 'if resolved == ".." {' internal/git/clone.go          # 1: the mutation is in place
go test ./internal/git/ -run '^$' -fuzz '^FuzzCheckPathAndSymlink$' -fuzztime 60s   # must FAIL
cp /tmp/clone.go.bak internal/git/clone.go
git diff --stat                                                # must not list internal/git/clone.go: the code is back
```
- **Check the mutation applied** (the `grep` line). A `sed` that matches nothing leaves the code unchanged and the test passes for the wrong reason; this happened once in Phase 4.
- **A mutation must fail for the right reason.** One Phase 4 mutation failed because the daemon couldn't start at all; it didn't count.
- **The fuzzer saves the failing input** in `testdata/fuzz/<Target>/`. Keep it (it is a good seed) or delete it.

Mutation checks run so far, each with the test that must fail:

| Mutation | Test that caught it |
|---|---|
| claim ordered plain FIFO (no tenant fairness) | `TestClaimServesTenantsInTurn` |
| daemon sweep ignores liveness | `TestSweepKeepsLiveAttempts` |
| platform secret leaked into the build daemon's environment | `TestDaemonIsCreatedWithNoEnvironmentAndItsLimits` (the end-to-end test did NOT catch it: DEV-5) |
| Node template without the patch step | `TestEveryAlpineStageIsPatchedFirst` |
| `checkSymlink` misses one escape form | `FuzzCheckPathAndSymlink`, in 2 s: `"0" -> "../00"` |
| one route removed from the isolation table | `TestIsolationMatrixCoversEveryRoute` |
| tenant filter dropped from `ProjectRepository.FindByID` | `TestTenantIsolationMatrix` (3 reads; the writes still 404: they filter by tenant themselves) |
| disk watchdog runs `du` as the daemon's own user, not root | `TestBuildCannotHideDiskUseFromTheWatchdog` (3 GiB in a 0700 directory went unseen) |
| Phase 4 audit fixes reverted (volume removal, disk watchdog, tail bounds, digest check, host network) | `TestDaemonVolumeIsRemovedWithIt`, `TestBuildOverTheDiskLimitIsKilled`, `TestTailKeepsTheEndAndCapsLines`, `TestImageRefNeedsAFullDigest`, `TestBuildNetworkCannotBeHostOrNone` (each red before its fix) |

Earlier phases: `JIT/Phase3.md` section 6.7 and `JIT/Phase4.md` section 6.7.

---

## 6. Secret scan of the full git history (done)

The repository is public. Anything ever committed, even if deleted later, can still be read.

Run it from the main checkout, not from a git worktree: in a worktree `.git` is only a file pointing at the main checkout, which isn't inside the container, and gitleaks then reports `0 commits scanned` and "no leaks found". That run checked nothing.
```bash
docker run --rm -v "$REPO:/repo:ro" ghcr.io/gitleaks/gitleaks:v8.30.1 \
  git /repo --log-opts="--all" -i /repo/.gitleaksignore --redact --no-banner
```
- **Pass:** `N commits scanned` with N greater than 0, `no leaks found`, exit 0.
- **Scope:** `--log-opts="--all"` scans every commit on every branch, not just the current one.
- **Result on 2026-12-23:** 24 commits scanned, 2 findings, both the same false positive: `internal/secrets/secrets_test.go:102` is `base64("secret-key-material")`, a fake key a test needs. No real secret.
- **To ignore a false positive:** get its fingerprint (commit:file:rule:line) from a JSON report, and add it to `.gitleaksignore` with a comment saying why. The same string anywhere else still fails.
```bash
mkdir -p /tmp/gl && docker run --rm -v "$REPO:/repo:ro" -v "$(cd /tmp/gl && (pwd -W 2>/dev/null || pwd)):/out" \
  ghcr.io/gitleaks/gitleaks:v8.30.1 git /repo --log-opts="--all" --redact --no-banner \
  --report-format json --report-path /out/gitleaks.json
grep -o '"Fingerprint": *"[^"]*"' /tmp/gl/gitleaks.json
```
- **If a real secret turns up:** rotate it first, then remove it from history. Rotation is the actual fix, because a public repository may already have been cloned.

## 7. Container image scan (done)

govulncheck only covers Go code. The images ForgeOps builds from and runs carry their own operating system packages and libraries.

**Result on 2026-12-23:** 8 of 9 pinned images had fixable HIGH vulnerabilities (the static-site nginx image 76 HIGH and 1 CRITICAL); only distroless was clean, and the newest tags were still affected. Fix (issue T1): every Alpine stage in the generated Dockerfiles runs `apk upgrade`, re-run weekly through a `FORGEOPS_PATCH_WEEK` build-arg (checked: same week `CACHED`, new week re-runs). Upstream-only findings are accepted in `.trivyignore.yaml` (issue T2).

**7a. The images ForgeOps ships, scanned the way CI does.** Alpine bases get the templates' patch step first; distroless and the build daemon are scanned as published.
```bash
scan() {
  docker run --rm -v //var/run/docker.sock:/var/run/docker.sock -v "$REPO:/src:ro" -v trivy-cache:/root/.cache/trivy \
    aquasec/trivy:0.77.0 image --severity HIGH,CRITICAL --ignore-unfixed \
    --ignorefile /src/.trivyignore.yaml --exit-code 1 --no-progress --quiet "$1"
  echo "exit=$?"
}
while read -r img user; do
  printf 'FROM %s\nUSER root\nRUN apk upgrade --no-cache\nUSER %s\n' "$img" "$user" | docker build -q -t scan-target - >/dev/null
  echo "== $img (patched)"; scan scan-target
done <<'LIST'
node:24-alpine root
oven/bun:1.3-alpine root
golang:1.26.12-alpine root
nginxinc/nginx-unprivileged:1.29-alpine nginx
LIST
for img in gcr.io/distroless/static-debian12:nonroot moby/buildkit:v0.35.2-rootless; do
  echo "== $img"; scan "$img"
done
```
- **Pass:** `exit=0` for every image.
- The Docker socket lets Trivy read the locally built `scan-target`. `trivy-cache` is a Docker volume that keeps the vulnerability database between runs.

**7b. The images the builder actually produced** (what a tenant would deploy), scanned from the registry over the build network:
```bash
FORGEOPS_DOCKER_TESTS=1 go test ./internal/builder/ -count=1 -run TestEveryTemplateBuilds -v | grep "built:"
docker run --rm --network forgeops-build -v trivy-cache:/root/.cache/trivy \
  -e TRIVY_USERNAME=forgeops -e TRIVY_PASSWORD=forgeops-registry-dev -e TRIVY_INSECURE=true \
  aquasec/trivy:0.77.0 image --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 --no-progress --quiet \
  "registry:5000/<tenant>/<project>@sha256:<digest>"            # one "built:" reference at a time
```
- **Result on 2026-12-23, without the ignore file:** Go, static and bun 0; npm, pnpm and yarn 22 each, all in npm's bundled `tar`.

**7b-check. The ignore file does its job and expires.** Each line must print the exit code shown:
```bash
printf 'FROM node:24-alpine\nRUN apk upgrade --no-cache\n' | docker build -q -t scan-node - >/dev/null
sed 's/expired_at: 2027-01-31/expired_at: 2026-12-01/' .trivyignore.yaml > expired.trivyignore.yaml
t() { docker run --rm -v //var/run/docker.sock:/var/run/docker.sock -v "$REPO:/src:ro" -v trivy-cache:/root/.cache/trivy \
  aquasec/trivy:0.77.0 image --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 --no-progress --quiet "$@" >/dev/null 2>&1; echo $?; }
t --ignorefile /src/.trivyignore.yaml scan-node                  # 0: accepted findings ignored
t scan-node                                                      # 1: they are real without the file
t --ignorefile /src/expired.trivyignore.yaml scan-node           # 1: after expired_at they fail again
rm expired.trivyignore.yaml
```

**7c. The dev stack** (reported, not a pass/fail: these never ship; production uses managed services, Phase 14):
```bash
for img in registry:3 postgres:17-alpine redis:7-alpine; do
  docker run --rm -v trivy-cache:/root/.cache/trivy aquasec/trivy:0.77.0 image \
    --severity HIGH,CRITICAL --ignore-unfixed --exit-code 0 --no-progress --quiet "$img"
done
```

**When a new finding appears:**
- In a template base image: bump the pinned version in `internal/builder/dockerfile.go`, or check that the patch step reaches it.
- Only upstream can fix it: add an entry to `.trivyignore.yaml` with `id`, `paths` (from `--format json`: `PkgPath`, or the result's `Target` for a Go binary), a `statement` saying why, and an `expired_at` no more than a few weeks out.
- No config scan: Trivy has no docker-compose scanner (it reports `deploy/` as "Not scanned"), so config scanning starts with the Dockerfiles (Phase 13) and Terraform (Phase 14).

## 8. Fuzz tests on untrusted input (done)

Fuzzing feeds generated inputs to a function to find the cases nobody thinks to write by hand. The Phase 3 pack bomb was that kind of bug. Each property is stronger than "doesn't panic", and where possible it is differential: a second, separately written check that the real code must agree with.

| Package | Target | Untrusted input | Property that must hold | Executions on 2026-12-23 (60 s) |
|---|---|---|---|---|
| `internal/git` | `FuzzParsePush` | webhook body | accepted means a non-empty ref, and a full 40-hex commit unless the ref was deleted | 2,575,997 |
| `internal/git` | `FuzzVerifySignature` | secret, body, signature header | `Sign`'s own signature always passes; nothing else does | 2,375,748 |
| `internal/git` | `FuzzCheckPathAndSymlink` | tree paths, symlink targets | agrees with a separately written escape walker: never accepts a target that leaves the tree | 2,414,304 |
| `internal/git` | `FuzzCheckPack` | packfile bytes | ends within 5 s, no panic | 1,279,331 |
| `internal/hostnames` | `FuzzCanonical` | hostname | output passes the database's own CHECK regex (migration 0003), is lowercase ASCII, idempotent, and upper-casing the input gives no second spelling | 14,164,777 |
| `internal/services` | `FuzzDecodeTimeCursor` | `?cursor=` | a decoded time is in Postgres's range, and the cursor round-trips unchanged | 1,546,952 |
| `internal/services` | `FuzzCheckRepoURL` | `repo_url` | accepted means https, no credentials, query or fragment, no hidden characters, a public hostname | 4,039,257 |
| `internal/services` | `FuzzCheckBranch` | `branch` | accepted means never an option (`-`), never `HEAD`, no `..`, no component starting with `.` or ending in `.lock` | 4,765,586 |
| `internal/handlers` | `FuzzDecodeJSON` | request body, Content-Type | always a `requestError` on failure, and its message stays short (never echoes the input) | 1,407,676 |

Total: about 34.6 million executions, no failure.

```bash
# The seeds, as ordinary tests (CI runs these on every push):
go test ./internal/git/ ./internal/hostnames/ ./internal/services/ ./internal/handlers/ -run Fuzz -count=1

# Real fuzzing, all nine targets, 60 s each (Go fuzzes one target per run; about 9 minutes):
for t in git:FuzzParsePush git:FuzzVerifySignature git:FuzzCheckPathAndSymlink git:FuzzCheckPack \
         hostnames:FuzzCanonical services:FuzzDecodeTimeCursor services:FuzzCheckRepoURL \
         services:FuzzCheckBranch handlers:FuzzDecodeJSON; do
  go test "./internal/${t%%:*}/" -run '^$' -fuzz "^${t##*:}\$" -fuzztime 60s || break
done

# Replay one saved input, e.g. the one the mutation check found:
go test ./internal/git/ -run 'FuzzCheckPathAndSymlink/b823667b6a673f08' -v
```
- **Pass:** every run ends with `ok`.
- **A failure** prints the input and saves it under `testdata/fuzz/<Target>/`. Fix the code, keep the file: it is a regression test from then on.

## 9. Data-flow code scan (workflow written)

A different engine from gosec: it follows untrusted data from where it enters (the HTTP body, the webhook, the repository) to where it's used (SQL, the filesystem, processes, outgoing requests).
- **CodeQL** runs only in GitHub Actions (`.github/workflows/codeql.yml`, query suite `security-extended`), on every push to main, every pull request and weekly. There is no local command.
- **Results:** the repository's Security tab, "Code scanning". None yet: the workflow first runs after it is pushed.
- **Pass:** no open high-severity alert. A false positive is dismissed with a written reason.
- **Local alternative, not run yet:** `docker run --rm -v "$REPO:/src" semgrep/semgrep semgrep --config p/golang --config p/secrets /src`

## 10. Mutation testing, automated (planned)

The tool breaks the code in many small ways and reports every break no test catches. It would automate the manual mutation checks in section 5.
```bash
go install github.com/go-gremlins/gremlins/cmd/gremlins@latest
gremlins unleash ./internal/git ./internal/repositories ./internal/services ./internal/handlers ./internal/worker
```
- **Pass:** every surviving mutant in security code is either killed by a new test or recorded as harmless, with the reason.
- **Security code means:** auth, tenant filters, signature checks, limits, path checks and the claim or lease conditions.

## 11. Dynamic scan of the running API (planned)

Not run yet. The plan:
```bash
go build -o bin/controlplane.exe ./cmd/controlplane && ./bin/controlplane.exe &      # API on :8080
docker run --rm -t ghcr.io/zaproxy/zaproxy:stable zap-baseline.py -t http://host.docker.internal:8080 -I
```
- **What it checks:** response headers, error bodies that leak internals, cookie and cache settings, and reflected input.
- **Pass:** no FAIL. Each WARN is fixed or recorded with a reason.
- **Authenticated routes:** a second run with an API key header.

## 12. Tenant isolation matrix (done)

The property a multi-tenant platform must never lose: tenant B can't read, change or detect tenant A's resources.

```bash
go test ./internal/handlers/ -count=1 -v -run \
  'TestIsolationMatrixCoversEveryRoute|TestTenantIsolationMatrix|TestWebhookOfAnotherTenantsProject|TestCursorIntoAnotherTenantsRowsShowsNothingOfTheirs|TestAnotherTenantsResourcesLookLikeTheyDoNotExist'
go test ./internal/repositories/ -count=1 -v -run \
  'TestTenantIsolation|TestEnvVarSetCannotOverwriteAnotherTenantsVariable|TestLeaseIsFencedByAttempt'
```
- **`TestIsolationMatrixCoversEveryRoute`** walks the real router and fails when a route with an ID in its path has no case in `isolationCases` (`internal/handlers/isolation_test.go`). Adding a route means adding its case: the pattern as the router names it, and the body B's attack sends.
- **`TestTenantIsolationMatrix`:** tenant B, with its own valid key and every one of A's IDs, calls every such route (reads, updates, deletes, upserts, webhook-secret rotation). Each answer must be 404 and byte-identical to a request for an ID that doesn't exist, so B can't even learn that A's resource exists. Afterwards A's project, env vars, keys and webhook secret must be unchanged.
- **`TestWebhookOfAnotherTenantsProject`:** a push signed with B's own webhook secret, sent to A's project: 401 like a missing project, and no build queued.
- **`TestCursorIntoAnotherTenantsRowsShowsNothingOfTheirs`:** B pages with cursors positioned among A's project names and sees none of them.
- **The repository tests** check the same property one layer down, for callers that skip the HTTP layer: every tenant-scoped write, the env var upsert (the Phase 1 bug), and the build lease.
- **Pass:** every test `PASS`. Result on 2026-12-23: no cross-tenant path.

## 13. Build network egress probe (done; the gap stays open until Phase 6)

A build step must reach the internet and the registry, and nothing else the platform runs. The test starts a real build daemon on the build network and runs a step that tries Postgres and Redis by name and by every IP they have, the host's published ports (`host.docker.internal` 5433, 6380, 8080), and the registry without a password (by IP: inside a step the name `registry` doesn't resolve, because BuildKit gives steps public DNS).

```bash
# needs the dev stack: postgres, redis and the registry
FORGEOPS_DOCKER_TESTS=1 go test ./internal/builder/ -count=1 -v -run TestBuildStepReachesOnlyTheInternetAndTheRegistry
# Phase 6, once its egress policy exists: this must PASS
FORGEOPS_EGRESS_ENFORCED=1 FORGEOPS_DOCKER_TESTS=1 go test ./internal/builder/ -count=1 -v -run TestBuildStepReachesOnlyTheInternetAndTheRegistry
```
- **Today (2026-12-23) the first command skips**, naming what is reachable: `known gap DEV-4 (owned by Phase 6): a build step can reach 172.21.0.2:5432 172.21.0.3:6379` (Postgres and Redis by IP). The second command fails with the same list. By name and through the host's ports everything is closed.
- **It fails in any mode** if the registry answers a step without a password with anything but 401.
- **Pass:** today, SKIP with only known targets listed. From Phase 6, PASS with `FORGEOPS_EGRESS_ENFORCED=1`.

## 14. Supply chain (partly done)

```bash
go mod verify                                          # done: runs in CI (test.yml); "all modules verified"
docker run --rm anchore/syft:latest moby/buildkit:v0.35.2-rootless -o spdx-json > sbom-buildkit.json   # planned, not run yet
```
- **Planned:** pin base images by digest (`node:24-alpine@sha256:...`) with a scheduled job that proposes upgrades (Renovate or Dependabot); an SBOM (a list of everything inside an image) for every image ForgeOps ships; signed release images (cosign) verified before deploying.

## 15. Continuous integration (done)

One audit isn't enough. These run on GitHub on every push to main and every pull request, so a regression can't merge unnoticed.

| Workflow | Checks | When |
|---|---|---|
| `.github/workflows/test.yml` | 1-4: `go mod verify`, gofmt, `go vet`, staticcheck, gosec, govulncheck, the full suite with `-race -p 1` against Postgres and Redis service containers (fuzz seeds included) | every push to main, every pull request |
| `.github/workflows/secrets.yml` | 6: gitleaks over the full history | every push to main, every pull request |
| `.github/workflows/codeql.yml` | 9: CodeQL, `security-extended` | every push to main, every pull request, weekly |
| `.github/workflows/images.yml` | 7a: shipped images (blocking) and 7c: dev stack (report only) | changes to `deploy/`, `internal/builder/`, `internal/config/` or `.trivyignore.yaml`; weekly |

- **Not in CI:** the builder tests (they need Docker and the registry), the long fuzz runs and the mutation checks. Run them by hand at each phase gate until a nightly workflow exists.
- **Every action is pinned to a commit SHA**, with the version in a comment (`actions/checkout@3d3c42e5... # v7.0.1`). A tag can be moved to other code; a commit can't. To update a pin, look the new tag up. If the output has a line ending in `^{}` (an annotated tag, like `github/codeql-action`'s), that line's hash is the commit; the other line is the tag object and doesn't work as a pin. A lightweight tag (like `actions/checkout`'s) prints one line, and that hash is the commit:
```bash
git ls-remote --tags https://github.com/actions/checkout 'refs/tags/v7.0.1' 'refs/tags/v7.0.1^{}'
```
- **Lint the workflows** with actionlint (section 3) after every change to them.
- **Expected:** the weekly image scan turns red by itself when new CVEs are published for an image, and on 2027-01-31 when the accepted findings expire. That is the reminder to bump or re-check, not a broken build.

---

## When a check finds something

1. Prove it with a failing test (section 5).
2. Write the issue page in `JIT/security/`: what was wrong, how it was found, proof, fix, verification, what's left.
3. Fix it, or accept it with a named owner phase and a reason. Nothing is dropped silently.
4. Record the decision in DECISIONS.md with a `[security]` tag.
