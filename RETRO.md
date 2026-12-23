# Retros

## Phase 0 — Foundation (2026-09-27)

**Intended:** repo skeleton, three bootable binaries, config / logger / Postgres / Redis, compose stack, Makefile, health endpoints. Deliverable: all three processes start and connect to infra.

**Went well**
- Deliverable met and verified with real probes: 6/6 health endpoints 200, Redis outage → `/readyz` 503 with `/healthz` still 200, auto-recovery without restart.
- Graceful shutdown verified the way production will do it: Linux build in a container, `docker stop` (SIGTERM) → both router listeners drained, exit 0 in 0.7s.

**Went wrong / surprised us**
- The official MinIO image no longer exists. The plan (and HashVault's compose, which uses `minio/minio:latest`) silently assumed it would. Caught only because the image wasn't cached — on a fresh machine HashVault's `docker compose up` will fail too.
- Two bugs caught during verification, both about *timing honesty*:
  - "listening" was logged before the port was bound — a port conflict printed "listening" and then an error. Fixed by binding synchronously with `net.Listen`.
  - `gorm.Open` pings with no deadline, so the 5s ping timeout we wrote wasn't bounding the first connect. Fixed with `DisableAutomaticPing`; verified an unreachable host now fails boot in 5s.

**Would change**
- Test failure paths (port taken, dependency down, bad config, SIGTERM) as part of writing the code, not after. Both bugs were invisible on the happy path.

**Predictions I got wrong:** none to review. Phase 0 had no `JIT/Phase0.predict.md` (built before the brief/predict step existed).

**DECISIONS.md entries that mattered most:** liveness/readiness split (verified behaviour), router least-privilege + separate ops port (sets up the Phase 6 security story).

**Engineering Desk:** no post this phase. Nothing here is a contested trade-off or a failure big enough to be an article; the MinIO image removal is a one-paragraph note, not a story.

## Phase 1 — Domain model & repositories (2026-10-30)

**Intended:** seven models (Tenant, Project, EnvVar, Domain, Build, Deployment, BuildLayer), repositories with `ErrNotFound`, GORM AutoMigrate. Deliverable: schema migrates, CRUD tests pass.

**Went well**
- Deliverable met against real Postgres: 10 integration tests pass, and 3 more runs with `-shuffle=on` all passed. Each test gets its own schema, and no test schema was left behind.
- Tenant isolation is enforced twice: `tenantID` in every repository signature, and composite foreign keys in the database. The isolation test was checked by deliberately removing the tenant filter: it went red (`got error <nil>, want record not found`).
- Invariants moved into the database where it can see them: one live deployment per project (partial unique index), layer refs that can't drift (count rows plus RESTRICT), commit SHA / slug / digest formats (CHECK).
- The controlplane migrates at boot. The second boot applies nothing.

**Went wrong / surprised us**
- The first run failed: attaching an unknown layer digest to a build that already had layers hit the `(build_id, position)` primary key before the foreign key. It was a test bug, but it was also a real lesson: when a row breaks two constraints, which error Postgres reports is not something to rely on.
- The phase plan said AutoMigrate. The schema turned out to need things AutoMigrate can't express, so it became versioned SQL instead (DECISIONS.md).
- `gofmt` flagged two files after a `sed`-inserted import and `" + table"` spacing. Run `gofmt -l` before calling a phase done.

**Would change**
- Write `Phase1.predict.md` before "go". This phase had no author predictions, so nothing was learned from the prediction step.

**Predictions I got wrong:** none to review. `Phase1.predict.md` was empty at "go", and Claude filled it in at the author's request.

**DECISIONS.md entries that mattered most:** composite-FK tenancy (the Phase 6 security story starts in the data layer), and ref-rows-as-refcount (it decides how Phase 7's GC works).

**Engineering Desk:** no post yet. The candidate is "the counter that drifts: why ForgeOps counts layer references with rows, not a column". It's a real trade-off, but nothing failed for it, so it's held until Phase 7 confirms it under the GC.

## Phase 2 — Control plane API, auth, tenancy (2026-11-08)

**Intended:** chi routes, project and env var CRUD with encryption at rest, auth, tenant isolation, keyset pagination. Deliverable: create a project, set env vars, list deployments via curl.

**Went well**
- Deliverable met with the real binary and curl, including the failure cases: no key is 401, another tenant's resource is 404, and Postgres holds only ciphertext and hashes.
- 42 tests + 60 subtests pass, shuffled, and under `-race` in a Linux container.
- Seven deliberate breakages were each caught by tests, so the security tests aren't hollow.

**Went wrong / surprised us**
- **A real cross-tenant hole had shipped in Phase 1.** `EnvVarRepository.Set` let any tenant overwrite another's variable, because a composite foreign key doesn't run on an upsert's update path. Ten passing tests, a mutation check and this file's praise of the isolation model all missed it. `TestTenantIsolation` tried inserts, never an upsert onto an existing key. It was found by reading the code while planning this phase, and nothing could reach it before this API existed.
- Timestamps disagreed in two places: nanoseconds in responses vs microseconds stored (caught by a test), and `updated_at` before `created_at` (only caught by reading real curl output).
- The Sonnet review found no high or medium issues, but it did find three low-severity bugs, one contradicting my own comment: `r.URL.Query()` silently dropped a malformed cursor.

**Would change**
- Write the isolation test per write path (insert, update, upsert, delete), not per resource.
- Write `Phase2.predict.md`. There were no author predictions, for the second phase in a row.

**Predictions I got wrong:** none to review. There's no `Phase2.predict.md`, because the author chose to start without one.

**DECISIONS.md entries that mattered most:** the upsert tenant check, which corrects an earlier decision's claim; and write-only env vars with row-bound ciphertext, which set up Phase 6's security story.

**Engineering Desk:** one draft in progress, on the foreign key that didn't fire. It's a real failure with a fix, not a clean success.

## Security audit of Phases 0-2 (2026-11-11)

**Intended:** run every test plus security tests over Phases 0-2, and fix what's found before Phase 3 builds on it.

**How:** existing suite (shuffled); `go vet`, staticcheck, gosec and govulncheck; four parallel Sonnet reviewers, one per surface (auth, tenant isolation, secret crypto, HTTP and correctness), each required to prove findings with a throwaway test against real Postgres. Each fix then got a permanent regression test, written first and seen red. Full log: `JIT/SecurityAudit-2026-11-11.md`.

**Went well**
- Tenant isolation held under a hostile review: no cross-tenant read, write or reference over HTTP, and 160 concurrent hostile upserts didn't touch another tenant's variable. Phase 2's investment there paid off.
- 18 new regression tests in 6 packages, all red before and green after. The suite went from 42 to 60 tests (+65 subtests), 0 failed and 0 skipped, with 5 full runs green (4 of them shuffled). govulncheck went from 15 reachable vulnerabilities to 0, and gosec and staticcheck report 0 issues.

**Went wrong / surprised us**
- **The migration lock didn't lock the thing that raced.** Concurrent first boots crashed 5 of 6 times. The comment above `LOCK TABLE` described exactly the scenario that broke, and Phase 1's "applies once across two boots" check ran them one after the other, never at once.
- 15 known vulnerabilities came from one line in CLAUDE.md ("match HashVault, 1.26.4"). A pinned version needs a reason to stay pinned.
- Two of my own test mistakes during the fix: Unicode escapes in a test source became literal characters (one a BOM, which Go refuses), and a test reused one project name, so 409s hid the 201s it was checking for. Both were caught by reading the red output, not by the test passing.
- `Scan` into a named string type (`models.BuildStatus`) reported a missing row for one that existed; `Take` into the model fixed it. I haven't found the cause yet.

**Would change**
- Test boot and migration concurrently from the start: "runs once" also means "runs once when N copies start together".
- Run govulncheck at every phase boundary, not only in Phase 14's CI.

**DECISIONS.md entries that mattered most:** the advisory migration lock (a real crash with a precise cause), and the canonical hostname (the unique index only protects the claim if a host has one spelling).

## Phase 3 — Git integration (2026-12-14)

**Intended:** a signed GitHub webhook turns a push into a queued build, the exact commit is cloned into a workspace, and the framework is detected. Clone-time checks stop repo URLs that resolve to internal addresses.

**Went well**
- Deliverable met with the real binaries: a push signed with openssl's HMAC (computed independently of the Go code) was queued (202), its redelivery returned the same build (200 `duplicate`), and the Linux executor cloned exactly `e9c026c611c1` of `sindresorhus/is` from GitHub in 1.56 s, detected `node (npm)`, and removed its workspace.
- The SSRF guard was tested on the real network as well as in unit tests: `localtest.me` is a public name that resolves to 127.0.0.1, and the clone was refused at connect time.
- 10 deliberate breakages. 8 were caught the first time. Dropping `Unmap()` wasn't (it fails safe: mapped public addresses were blocked too), so the test now requires `::ffff:140.82.112.3` to be allowed. Removing only `SKIP LOCKED` still isn't caught, by design (see below). govulncheck, staticcheck and gosec all clean. Full suite green on Windows and under `-race` in a Linux container (which also runs the three symlink tests Windows skips).

**Went wrong / surprised us**
- **The claim query was exclusive only by accident.** Its outer `UPDATE` matched on `id` alone, so `FOR UPDATE SKIP LOCKED` was quietly doing two jobs. Removing it wasn't caught by the 12-way race test; reading why showed that without it, a second claimer re-checks only `id` and claims the build again. Added `AND status = 'queued'` to the outer `UPDATE`, and a mutation removing both now fails the race test.
- **The first end-to-end clone failed on Windows:** `sindresorhus/is` has `CLAUDE.md -> AGENTS.md`, and Windows without Developer Mode can't create symlinks. The pipeline did the right thing (claimed, cloned, generic "the clone failed" for the tenant, workspace removed), and production executors run on Linux, so the rerun used a Linux container. In-tree symlinks are becoming common (agent instruction files), so a Windows dev executor fails on more repos than expected.
- go-git v5.19 already refuses `..` and `.git` while walking a tree, so most of the hostile-tree tests first failed on the error *type*, not on a write. Its error lives in an internal package; it's matched by message and reported as `ErrUnsafeRepo`.
- I wrote "GitHub retries failed deliveries" in the brief, a code comment and two decisions. GitHub's docs say it never does. Corrected everywhere before commit; the design didn't depend on it, but the stated reason for "clone outside the request" changed (a slow response loses the push, rather than causing a retry).
- A test-helper rename with `sed` also rewrote the `"sha1="` header in a test case into nonsense; caught by reading the diff.

**Would change**
- Write the mutation list before the tests, so each test is aimed at a specific breakage rather than checked against one afterwards.
- Check third-party behavior claims (GitHub's retries) against the docs when writing the brief, not at the end.

**Predictions I got wrong:** none to review. There's no `Phase3.predict.md`; the author chose to skip the brief questions for this phase.

**DECISIONS.md entries that mattered most:** the connect-time clone guard (the main SSRF defense, proven on the real network), and the replay analysis: an unsigned delivery ID would matter, but the branch-tip check makes an old replay fail at clone time.

## Security audit of Phase 3 (2026-12-21)

**Intended:** audit only what Phase 3 added (Phases 0-2 were audited 2026-11-11), fix what's found before Phase 4 builds images from the checkout.

**How:** suite + vet + staticcheck + gosec + govulncheck (all clean at the start), then a full read of the Phase 3 code *and* the go-git code it relies on (pack parser, scanner, delta patching, pack writer). Each suspicion was measured with a throwaway probe before being called a finding, and each fix got a permanent regression test seen red first. Full log: `JIT/SecurityAudit-2026-12-21.md`.

**Went well**
- The pieces Phase 3 designed as security controls held: HMAC on raw bytes, one 401, sealed per-project secrets, the connect-time SSRF guard, `os.Root` writes.
- The bomb fix needed no new knobs: the pack limits derive from the checkout's, and go-git's own size enforcement is what makes declared sizes trustworthy (read in the source, not assumed).
- 4 new tests + 10 subtests; Linux `-race` 182 pass, 0 data races; real-network clone still passes.

**Went wrong / surprised us**
- **The limits sat on the wrong side of the expensive step.** Phase 3 bounded the download and the checkout, and the memory was spent in between, inside a library. A 1.1 MB pack → 1038 MiB. The Phase 3 notes even named go-git's delta resolution and deferred it to a cgroup, which would have turned it into an executor crash, not a contained failure.
- A lexical check on a symlink can't see other symlinks. The tests had "nested ..", but never two links that are each fine alone.
- The full Linux `-race` run fails on `6d68f7b` too: `sorry, too many clients already` (max_connections 100). It needs `-p 1` or a bigger `max_connections` in the test stack; the 2026-12-14 numbers came from a different run shape.

**Would change**
- For every limit, ask *where* the cost is paid, not only *whether* it is bounded: download, parse, inflate, write.
- Read the library code on the hostile path (go-git's parser), not only its API.
- Make `make test-db` safe for `-race` in Linux (`-p 1` or a higher `max_connections`).

**DECISIONS.md entries that mattered most:** the spooled pack check (the only high finding, and a fix with numbers), and rejecting "supersede older queued builds", which would have been wrong because GitHub doesn't guarantee delivery order.

## Phase 4 — Build executor (2026-12-21)

**Intended:** a push becomes an image in a registry. Redis replaces the 2 s Postgres poll, the claim survives a dead executor and stops one tenant's backlog from blocking the rest (Phase 3 audit A1, A2), and each build gets a time limit, a memory limit and no platform secrets.

**Went well**
- Deliverable met with the real binaries on `sindresorhus/is`: cold 134.3 s median (n=4), warm 10.7 s median (n=4), the same image digest cold and warm. Webhook to claim: 14 ms.
- Crash recovery proven live: executor killed mid-build, a fresh one reaped the build after 60 s and finished it on attempt 2.
- Experiments before code: the network probe, the OOM behaviour, `dial-stdio`, registry auth over HTTP were all measured in throwaway containers before the builder existed, which is how the build-network finding was found before any tenant code ran.
- Every API used was read in the module source first (go-redis BLPOP, BuildKit `client.New`, `SolveOpt`, moby exec streams, docker/cli `parseSystemPaths`).

**Went wrong / surprised us**
- **Build networks reach other containers' published ports by IP**, Postgres included (Docker 29.3.1). Accepted for Phase 4 with the probe recorded; Phase 6's egress policy owns it.
- **The end-to-end secrets test didn't guard the line it was named for.** A mutation leaking SECRETS_KEYS into the daemon passed, because BuildKit doesn't pass its own environment to steps. A unit test on the create request now guards the first layer.
- My first sweep removed every build daemon at startup, which would kill another executor's builds on the same host. Changed to ask the database before commit.
- Four errors only a real run could show: GORM's `@now::timestamptz`, `systempaths=unconfined` being a CLI-only flag, a nil `FrontendAttrs` panicking inside BuildKit, and gRPC delivering the deadline before the local timer (a flaky timeout test, 1 in 2).
- Two claims I wrote and had to take back: the BLPOP rounding was the client's, not old Redis versions'; and "docker build ignores per-build memory limits under BuildKit" was never verified, so it was removed from DECISIONS and the JIT file.

**Would change**
- Run mutation checks on security tests the moment they go green, not at the end: the secrets gap would have been found an hour earlier.
- Put "how many executors share a host" in the brief's danger zones; it changes cleanup logic.

**Predictions I got wrong:** none to review. There's no `Phase4.predict.md`; the author started the phase without answering the brief.

**DECISIONS.md entries that mattered most:** the doorbell over Streams (it is what made fairness possible), and the build-network finding (the most important thing Phase 6 now has to fix).

## Security audit of Phase 4 (2026-12-23)

**Intended:** the line-by-line audit Phase 4 hadn't had, before Phase 5 deploys what it builds. Scope: builder, worker lease, queue, config, migration 0005 (`753d29d..becbe0d`).

**How:** read every line of the production code, then proved each suspicion with a throwaway probe on a real build daemon before calling it a finding, tests seen red, fixes, mutation checks.

**Went well**
- Measuring first separated real findings from guesses: the log-memory suspicion turned out bounded by BuildKit itself (466,990 bytes for a 50 MB line), so it stayed low; the disk and volume ones turned out worse than suspected.
- The mutation check on the watchdog proved a design choice, not just a line: as the daemon's own user, `du` missed 3 GiB hidden in a 0700 directory.

**Went wrong / surprised us**
- **Every build leaked its full data on disk** (H1): an image-level `VOLUME` nobody had looked at. Phase 4's "no daemon left behind" check counted containers, not their volumes, so it passed while 3 GB stayed behind per probe.
- **Disk was the one resource without a limit** (H2), on the disk Postgres shares. Phase 4's brief listed time and memory; nobody asked about disk.
- Docker Hub's anonymous limit makes one tenant able to stop every build for an hour (M1).

**Would change**
- For every resource a tenant's code can consume, list it in the brief with its limit: CPU, memory, PIDs, disk, time, network, and third-party quotas.
- A cleanup check counts everything a component creates (volumes, networks), not only the component.
