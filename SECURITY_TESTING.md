# Security testing

What ForgeOps runs to find security problems, how to run each check, and what counts as a pass. The model is the layered testing production teams use: static analysis, dependencies, secrets, images, fuzzing, mutation, dynamic scans, and tests for the properties a multi-tenant platform must never lose.

Every finding gets its own page in the issue log (`JIT/security/`, kept out of git): what was wrong, how it was found, the failing test, the fix, and verification.

Status: **done** = runs today; **planned** = not built yet.

---

## Summary

| # | Check | Tool | Status | Runs |
|---|---|---|---|---|
| 1 | Unit and integration tests | `go test` | done | every change |
| 2 | Race detector | `go test -race` (Linux) | done | every change |
| 3 | Static analysis | gosec, staticcheck, `go vet` | done | every change |
| 4 | Dependency vulnerabilities | govulncheck | done | every change, and at each phase boundary |
| 5 | Regression test seen red before each fix | `go test` | done | every security fix |
| 6 | Secret scan of the full git history | gitleaks | done (2026-12-23) | every push (CI `secrets`) |
| 7 | Container image scan | Trivy | done (2026-12-23) | every change to images or templates; weekly (CI `images`) |
| 8 | Fuzz tests on untrusted input | Go fuzzing | done (2026-12-23), 9 targets | seeds on every change; long runs per phase |
| 9 | Data-flow code scan | CodeQL | workflow written (2026-12-23); first results after the first push | every pull request; weekly |
| 10 | Mutation testing | gremlins | planned | weekly, and after each phase |
| 11 | Dynamic scan of the running API | OWASP ZAP baseline | planned | after each phase |
| 12 | Tenant isolation matrix | Go tests | done (2026-12-23) | every change |
| 13 | Build network egress probe | Go test | done (2026-12-23); skips on the known gap until Phase 6 | every change to the builder or network |
| 14 | Supply chain | `go mod verify`, Syft, digest pinning | planned | every change to dependencies or images |
| 15 | Run all of the above in CI | GitHub Actions | done for 1-4, 6, 7, 9 (2026-12-23) | every pull request |

Deferred to their own phases: sandbox escape tests with a hostile repository (Phase 6), load and abuse tests (Phase 11), an outside penetration test (after Phase 13).

---

## When to run

Three schedules: a one-time catch-up now, a gate after every phase, and extra tests tied to specific phases.

### Now, once (catch-up)

Phases 0-4 were built and audited without these. Each is a one-time cost; after that most of them become permanent tests or CI jobs.

| Order | Check | Reason |
|---|---|---|
| 1 | Secret scan of the full history (6) | The repository is public, so a leaked secret is exposed already. Every day it stays undetected adds risk, and the fix (rotating the secret) can't wait for a phase boundary. |
| 2 | CI (15) | Without it, every "runs on every change" item depends on someone remembering. Setting it up early means the checks below are enforced from the moment they exist. |
| 3 | Container image and config scan (7) | Nine pinned images have never been scanned. govulncheck can't see their OS packages, so this is a blind spot today. |
| 4 | Fuzz tests on untrusted input (8) | The parsers already handle input from tenants and GitHub. Fuzzing finds the inputs nobody writes by hand, which is the class of bug the Phase 3 audit found. Once written, they run forever. |
| 5 | Tenant isolation matrix (12) | Isolation is the property ForgeOps can never lose, and the current tests cover only some routes and write paths. The Phase 1 upsert bug got past tests that only tried inserts. |
| 6 | Build network egress probe (13) | The gap is known and accepted until Phase 6. Writing the test now, skipped with a pointer to the issue, keeps it visible in every test run, and Phase 6 gets its acceptance test ready-made. |

### After every phase (the gate before merging)

This works like a release checklist. A phase doesn't merge until every item is green or recorded with a reason, the same way the brief and the JIT docs are required.

| Check | Reason to repeat it every phase |
|---|---|
| Full suite with `-p 1`, plus the Linux race detector (1, 2) | The baseline. New concurrency code (leases, heartbeats, streams) is where races appear. |
| govulncheck, staticcheck, gosec (3, 4) | Go and its libraries get patched often, and each phase adds dependencies and code. |
| Container image and config scan (7) | Phases add and bump images. |
| Mutation testing on the packages the phase touched (10) | Proves the new tests guard what they claim. Phase 4's mutation checks found a security test that didn't guard the line it was named for. |
| Fuzz targets for every new untrusted-input parser, plus a long fuzz run (8) | Each phase adds input paths: payloads, headers, files from repositories. |
| Isolation matrix extended to the phase's new routes (12) | Multi-tenant bugs hide in new write paths. |
| Security audit of the phase's diff, every finding logged in `JIT/security/` | Tools miss design flaws. The Phase 3 pack bomb and symlink chains were found by reading code, not by a scanner. |
| Dynamic scan of the running API (11) | Once a phase changes the API. |

### Tied to specific phases

Some tests only make sense once the feature they protect exists.

| Phase | Extra tests | Reason |
|---|---|---|
| 5: deploy, router, TLS | Dynamic scan against the router; one tenant's app can't reach another's container; TLS settings checked with testssl.sh; rollback runs exactly the same image digest | Tenant apps start receiving real traffic, and the router is the new public surface. |
| 6: gVisor | Build network egress probe (13) must pass; hostile-repository escape attempts: read the host filesystem, reach the control plane, fork bomb, exhaust memory | Isolation is the centrepiece of the project. These tests are the evidence for the "Security model" README section. |
| 7: blob storage | A tenant can't read another tenant's blob by knowing its digest; garbage collection stays correct under concurrent pushes | Cross-tenant deduplication is safe only with proof of possession, and GC races lose data. |
| 8: logs | A tenant can't open another tenant's log stream; a stream is cut off at a size limit | A new read path across tenants, and an unbounded one. |
| 9: quotas, domains, secrets | Domain squatting; the 409 looks the same for "yours" and "someone else's"; rate limits; key rotation | Abuse controls arrive here, and each one is its own attack surface. |
| 11: reliability | Load and abuse: webhook floods, huge bodies, 50 concurrent builds | Behavior under pressure is a security property: a platform that falls over is a denial of service for every tenant. |
| 13: packaging | SBOM for every image, images pinned by digest, signed release images (14) | This is when ForgeOps ships images to other people. |
| After 13 | Outside penetration test | A fresh attacker finds what the authors are blind to. It's worth paying for only once the platform is feature-complete. |

---

## Setup

```bash
docker compose -f deploy/docker-compose.yml up -d     # postgres, redis, minio, registry
export TEST_DATABASE_DSN="postgres://forgeops:forgeops@localhost:5433/forgeops?sslmode=disable"
export TEST_REDIS_ADDR=localhost:6380
```

---

## 1. Unit and integration tests (done)

```bash
go test ./... -count=1 -shuffle=on -p 1
FORGEOPS_DOCKER_TESTS=1 go test ./internal/builder/ -count=1 -p 1   # starts real BuildKit daemons
FORGEOPS_NETWORK_TESTS=1 go test ./internal/git/ -run TestCloneFromGitHub
```
- **Pass:** every package `ok`.
- **Why `-p 1`:** run in parallel, the packages open more connections than Postgres's default limit of 100.
- **Skipped without the env vars:** the queue tests (`TEST_REDIS_ADDR`), the builder tests (`FORGEOPS_DOCKER_TESTS`) and the GitHub clone test (`FORGEOPS_NETWORK_TESTS`).

## 2. Race detector (done)

Windows needs cgo and gcc for `-race`, so it runs in a Linux container:
```bash
docker run --rm --network forgeops_default -v "$PWD:/src:ro" -v "$(go env GOMODCACHE):/go/pkg/mod:ro" -w /src \
  -e TEST_DATABASE_DSN="postgres://forgeops:forgeops@forgeops-postgres-1:5432/forgeops?sslmode=disable" \
  -e TEST_REDIS_ADDR=forgeops-redis-1:6379 golang:1.26.12 go test -race -p 1 -count=1 ./...
```
- **Pass:** every package `ok`, and no `WARNING: DATA RACE`.

## 3. Static analysis (done)

```bash
go vet ./...
gofmt -l .                                                   # must print nothing
go run honnef.co/go/tools/cmd/staticcheck@latest ./...
go run github.com/securego/gosec/v2/cmd/gosec@latest -quiet -exclude-dir=tmp ./...
```
- **Pass:** no output and exit 0 from each.
- **Suppressions:** a `#nosec` needs a comment saying why. The one today is in `internal/git/clone.go` (G301): checkout directories are 0755 because their modes travel into the image, where non-root runtime users must traverse them, and the workspace above them is 0700.

## 4. Dependency vulnerabilities (done)

```bash
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```
- **Pass:** `No vulnerabilities found.`
- **What it reports:** only vulnerabilities the code actually calls. Anything it reports is fixed by upgrading, never by waiting.
- **When:** at each phase boundary as well, because the standard library gets patched often.

## 5. Regression test seen red before each fix (done)

The rule for every security fix:
1. Write a test that shows the bug.
2. Run it against the unchanged code and copy the failing output into the issue page.
3. Fix the code.
4. Run the test again and see it pass.

Every test also includes a control case, so a fix can't pass by refusing everything.

---

## 6. Secret scan of the full git history (done)

Result on 2026-12-23: 24 commits scanned, 2 findings, both the same false positive (a base64 fake key in `internal/secrets/secrets_test.go`, `base64("secret-key-material")`). They are listed by fingerprint in `.gitleaksignore`, so the same string anywhere else still fails. No real secret in the history.

The repository is public. Anything ever committed, even if deleted later, can still be read.
```bash
docker run --rm -v "$PWD:/repo" zricethezav/gitleaks:latest git /repo --verbose
```
- **Scope:** every commit on every branch.
- **Pass:** no leaks.
- **Allowed:** the documented dev-only credentials (compose passwords, the dev registry password) go in a `.gitleaks.toml` allowlist, each entry with a reason.
- **If a real secret turns up:** rotate it first, then remove it from history. Rotation is the actual fix, because a public repository may already have been cloned.

## 7. Container image scan (done)

Result on 2026-12-23: 8 of 9 pinned images had fixable HIGH vulnerabilities (the nginx image 76 HIGH and 1 CRITICAL); only distroless was clean, and the newest tags were still affected. Fix: every Alpine stage in the generated Dockerfiles runs `apk upgrade`, re-run weekly through a `FORGEOPS_PATCH_WEEK` build-arg (verified: same week `CACHED`, new week re-runs). Built images after the fix: Go, static and bun 0; npm, pnpm and yarn only npm's bundled `tar` (no npm release fixes it yet). Upstream-only findings (npm's `tar`, binaries inside BuildKit v0.35.2, the newest release) are accepted in `.trivyignore.yaml`, each with a reason and an expiry (2027-01-31), after which CI fails on them again. Trivy has no docker-compose scanner (it reports `deploy/` as "Not scanned"), so config scanning starts with the Dockerfiles (Phase 13) and Terraform (Phase 14). In CI, dev-stack images (registry, Postgres, Redis) report without failing: production uses managed services.

govulncheck only covers Go code. The images ForgeOps pins carry their own operating system packages and libraries.
```bash
for img in node:24-alpine oven/bun:1.3-alpine golang:1.26.12-alpine gcr.io/distroless/static-debian12:nonroot \
           nginxinc/nginx-unprivileged:1.29-alpine moby/buildkit:v0.35.2-rootless registry:3 \
           postgres:17-alpine redis:7-alpine; do
  docker run --rm aquasec/trivy:latest image --severity HIGH,CRITICAL --ignore-unfixed "$img"
done
docker run --rm -v "$PWD:/src" aquasec/trivy:latest config /src/deploy
```
- **Pass:** no HIGH or CRITICAL vulnerability that has a fix available.
- **Config findings:** fixed, or recorded with a reason. For example, the dev compose file's public passwords are intended and documented.
- **If a template base image has a fixable vulnerability:** bump the pinned version in `internal/builder/dockerfile.go`.

## 8. Fuzz tests on untrusted input (done)

Result on 2026-12-23: 9 targets, 60 s each, about 38 million executions, no failure. Where possible the property is differential: symlink targets are checked against a separately written escape walker, hostnames against the database's own CHECK regex. Mutation check: with `checkSymlink` weakened, the fuzzer found an escaping target (`"0" -> "../00"`) in 2 s; that input is kept in `testdata/fuzz/` as a seed.

Fuzzing feeds generated inputs to a function to find the cases nobody thinks to write by hand. The Phase 3 pack bomb was that kind of bug. Targets, each a `FuzzXxx` next to the code:

| Target | Input that is untrusted | Property that must hold |
|---|---|---|
| `git.ParsePush` | webhook body | no panic; a non-empty ref, or an error |
| `git.VerifySignature` | signature header, body | no panic; only the exact HMAC passes |
| `hostnames.Canonical` | hostname | no panic; output is ASCII, lowercase, and passes the 0003 CHECK regex; idempotent |
| `git.checkPath` / `checkSymlink` | tree paths, link targets | never accepts a path that leaves the tree |
| `git.checkPack` | packfile bytes | no panic; never allows more than the declared limits |
| `handlers.decodeJSON` | request body | no panic; error bodies stay short |
| pagination cursor decoding | `?cursor=` | no panic; bad input gives 400, never 500 |
| `services` repo URL and branch checks | `repo_url`, `branch` | nothing the hostname rules refuse gets through |

```bash
go test ./internal/git -run '^$' -fuzz FuzzParsePush -fuzztime 60s       # one target at a time
go test ./... -run 'Fuzz'                                                  # seed corpus only, on every change
```
- **Pass:** no failure during the time budget.
- **Corpus:** each crash Go saves under `testdata/fuzz/` is committed, so it stays a regression test.

## 9. Data-flow code scan (planned)

A different engine from gosec: it follows untrusted data from where it enters (the HTTP body, the webhook, the repository) to where it's used (SQL, the filesystem, processes, outgoing requests).
- **CodeQL:** free for public repositories. It's the GitHub Actions workflow `github/codeql-action` with the language set to `go`.
- **Local alternative:** `docker run --rm -v "$PWD:/src" semgrep/semgrep semgrep --config p/golang --config p/secrets /src`
- **Pass:** no open high-severity alert. A false positive is dismissed with a written reason.

## 10. Mutation testing (planned)

The tool breaks the code in many small ways, such as flipping a condition or removing a check, and reports every break no test catches. It automates the manual mutation checks recorded in `JIT/Phase3.md` and `JIT/Phase4.md`.
```bash
go install github.com/go-gremlins/gremlins/cmd/gremlins@latest
gremlins unleash ./internal/git ./internal/repositories ./internal/services ./internal/handlers ./internal/worker
```
- **Pass:** every surviving mutant in security code is either killed by a new test or recorded as harmless, with the reason.
- **Security code means:** auth, tenant filters, signature checks, limits, path checks and the claim or lease conditions.
- **Track:** the mutation score per package over time.

## 11. Dynamic scan of the running API (planned)

```bash
./bin/controlplane.exe &                               # on :8080
docker run --rm -t ghcr.io/zaproxy/zaproxy:stable zap-baseline.py -t http://host.docker.internal:8080 -I
```
- **What it checks:** response headers, error bodies that leak internals, cookie and cache settings, and reflected input.
- **Pass:** no FAIL. Each WARN is fixed or recorded with a reason.
- **Authenticated routes:** a second run with an API key header scans these.

## 12. Tenant isolation matrix (done)

In `internal/handlers/isolation_test.go`. A coverage guard walks the real router and fails when a route with an ID has no case, so a new endpoint can't ship without one. Result on 2026-12-23: no cross-tenant path. Mutation checks: removing a case fails the guard; dropping the tenant filter from `ProjectRepository.FindByID` fails the matrix on the three reads, while the writes stay 404 because each filters by tenant itself (defence in depth, confirmed).

The property a multi-tenant platform must never lose: tenant B can't read, change or detect tenant A's resources. A table-driven test runs tenant B against every route, with each of tenant A's resource IDs:
- **Every write path:** create, update, upsert, delete. The Phase 1 upsert bug passed tests that only tried inserts.
- **Every read:** get, list, pagination cursors.
- **Every response looks like "not found":** the same status and body as an ID that doesn't exist, so B can't learn that A's resource exists.
- **Also checked directly:** the repository layer, without the HTTP layer, so a future caller that skips the handler is still covered.

**Pass:** every case gives 404 (or the same 401 on the webhook route), and A's rows are unchanged afterwards.

## 13. Build network egress probe (done; the gap stays open until Phase 6)

In `internal/builder/egress_test.go`. Result on 2026-12-23: by name and through the host's published ports, closed; the registry answers 401 without a password; Postgres and Redis are reachable by IP from a build step. The test skips naming them; `FORGEOPS_EGRESS_ENFORCED=1` (Phase 6) makes it fail.

A build step must reach the internet and the registry, and nothing else the platform runs. The test starts a real build daemon on the build network and runs a step that tries:
- the platform's databases and caches, by name and by IP;
- other services' published ports;
- the registry without a password, which must get 401;
- the host.

Today this test is expected to **fail**. Phase 6's egress policy is the fix, and this test becomes its acceptance check. Until then it runs with `t.Skip` and a pointer to the open issue, so the gap stays visible in the test output.

## 14. Supply chain (planned)

```bash
go mod verify                                          # downloaded modules match go.sum
docker run --rm anchore/syft:latest moby/buildkit:v0.35.2-rootless -o spdx-json > sbom-buildkit.json
```
- **Pin base images by digest** (`node:24-alpine@sha256:...`), not by tag, with a scheduled job that proposes upgrades (Renovate or Dependabot).
- **Produce an SBOM** (a list of everything inside each image) for every image ForgeOps ships.
- **Later:** sign release images (cosign) and verify the signature before deploying.

**Pass:** `all modules verified`, every image pinned by digest, an SBOM for each shipped image.

## 15. Continuous integration (planned)

One audit isn't enough. These checks run on every pull request, so a regression can't merge.

| Workflow | Runs |
|---|---|
| `test.yml` | checks 1-4 (tests, race detector, static analysis, govulncheck), and the seed corpus from 8 |
| `secrets.yml` | check 6 (gitleaks) |
| `codeql.yml` | check 9 (CodeQL) |
| `images.yml` | checks 7 and 14 (Trivy, supply chain), when images or compose change, and weekly |
| `nightly.yml` | the long fuzz runs from 8, and check 10 (mutation testing) |

A pull request merges only when every required job is green.

---

## When a check finds something

1. Prove it with a failing test (rule 5).
2. Write the issue page in `JIT/security/`: what was wrong, how it was found, proof, fix, verification, what's left.
3. Fix it, or accept it with a named owner phase and a reason. Nothing is dropped silently.
4. Record the decision in DECISIONS.md with a `[security]` tag.
