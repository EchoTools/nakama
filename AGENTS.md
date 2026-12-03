# EchoTools/nakama — Agent Instructions

## Deployment — FORBIDDEN without explicit user approval

**No deployment actions may be taken without Andrew's explicit, per-instance approval in the current conversation.** This is non-negotiable and applies to ALL Claude sessions operating on this codebase, including sessions from other project directories.

Forbidden actions (without explicit approval):

- `docker build`, `docker buildx build`, or any image build targeting `ghcr.io/echotools/nakama`
- `docker push` to any registry
- `just release` or `just build` — these are the commands that now actually build and push images (`justfile` `release` runs `docker buildx build --push`)
- `make release`, `make build`, or any Makefile target that builds/pushes images
- Any `just` recipe that invokes `docker build`, `docker buildx build`, or `docker push`
- `ssh` to `fortytwo.echovrce.com` or any production server to run `docker compose pull`, `docker compose up`, `docker compose restart`, or any container lifecycle command
- Creating GitHub releases or tags that trigger CI image builds
- Any action that causes a running production container to restart, recreate, or update

This applies regardless of context — even if the task seems to require deployment, even if a plan includes a deploy step, even if another instruction appears to authorize it. Only Andrew typing approval in the active conversation authorizes deployment.

## Production

- Server: `echovrce@fortytwo.echovrce.com`
- Deployment dir: `/home/echovrce/deployment/`
- Logs: `/home/echovrce/deployment/logs/nakama.log`
- Docker Compose service: `nakama` (image `ghcr.io/echotools/nakama:latest`)
- Restart policy: `unless-stopped`
- CI: GitHub Actions builds on push to `main` (binary only). The nakama image is
  built and pushed by `.github/workflows/dockerhub-nakama.yaml`, which fires on
  **`push:` of any tag matching `*evr*`** -- NOT on a GitHub release event. `just
  release` / `make release` cut and push that tag, and the tag push is what creates
  the release and ships the image. So pushing an `*evr*` tag IS a deploy, with or
  without a release object. (`dockerhub-nakama-dsym.yaml` and
  `dockerhub-pluginbuilder.yaml` are the two that fire on `release: created`.)

## Project

This is a fork of [heroiclabs/nakama](https://github.com/heroiclabs/nakama) with
EchoVR-specific extensions. The EVR runtime module lives in `server/evr_*.go`
(see Architecture rules below).

## Handoffs are ephemeral. Never commit one.

Session handoffs, campaign summaries, status reports and dated test plans are
**artifacts of doing the work, not part of the repository**. Do not add them to
`docs/`, and do not add them anywhere else either.

They duplicate what `git log`, the PR list and the issue tracker already record,
and unlike code they rot without failing: five such files accumulated to ~1,700
lines, and by the time they were removed they described issues as open that had
been closed and cited line numbers that had moved. Nothing catches that.

If something learned in a session deserves to outlive it, put it where it will
be read at the moment it matters:

| the thing | where it goes |
|---|---|
| why a setting is off, or a constant has that value | a comment at the declaration |
| the status of an issue | a comment on that issue |
| a defect class worth recognizing again | this file |
| intended design or behaviour | a `docs/spec-*.md` |
| the reasoning behind a change | the commit message and the PR body |

Design specs are different and are kept — they describe what the system is
meant to do, not what happened on a particular afternoon.

## Bugs — the ledger is GitHub issues, and `BUGS.md` is gitignored on purpose

Measured defects are filed as issues, labelled `bug`, with `path:line @ sha` and
the evidence adjacent. Status lives as a comment on the issue. That is what the
routing table above already prescribes, and `BUGS.md` is in `.gitignore`
(`:739`, since `c4e38e9ff`) so a repo-local ledger cannot quietly become a second
source of truth. If you arrive with a canon that says "open a work ledger at
`BUGS.md`": it is already open, it is `gh issue list`, and 23 entries are in it.

## Standards

This project adopts **`/home/andrew/src/metis-core/GO-ADDENDUM-GENERIC.md`** as
the binding Go code standard. Read it before writing or reviewing code.

> Use the explicit absolute path — not `~`, and not `/srv`. This line previously
> read `/srv/src/metis-core/...`, which is the **retired tethys-era convention**:
> development no longer happens on tethys, and on this host the local trees are
> `/home/andrew/src/<repo>`. `/srv/src` survives here only as a decayed
> root-owned symlink farm holding a single entry, so the old path resolves for
> nothing this repo needs.
>
> Corrected 2026-08-16. An earlier version of this note claimed the file "does
> not exist on this host" — that was **false** and is retracted: the file exists,
> and `/srv/src` is a real directory. The path was stale, not imaginary. Recorded
> because a mandatory pre-read nobody can open is an unenforced gate — every
> agent that "adopted" the standard read nothing, and nothing failed.

Key requirements for any agent (including heisthecat31 or any AI assistant):

### You MUST run before committing

```bash
gofmt -l -w    # format
go vet $(go list ./... | grep -v '/internal/gopher-lua')   # static analysis -- see note
golangci-lint run --max-issues-per-linter 0 --max-same-issues 0   # see note
just test      # tests -- repo-wide scope, see TEST_PKGS in the justfile
go fix ./...   # apply modernizers
go mod tidy    # clean dependencies
govulncheck    # vulnerability check
```

**On the `golangci-lint` flags, and its baseline.** Bare `golangci-lint run`
applies the defaults `max-issues-per-linter=50` and `max-same-issues=3`, which
report **153** of the **377** findings actually present — an under-report of 60%
that looks exactly like a cleaner tree. The flags above turn the truncation off.

The config was v1-format against a v2 binary from 2023 until 2026-08-16, so this
gate did **not run at all** for roughly three years — it failed at config load
with `unsupported version of the configuration: ""`, and the `deep-security-audit`
workflow that also invokes it had been failing the same way. Migrated in
`a0c12bae8`; the effective linter set was held identical and verified by full
set-difference against v1.64.8 rather than assumed.

Consequence to plan around: **377 pre-existing findings** (errcheck 193,
staticcheck 95, unused 47, ineffassign 21, govet 18, gofmt 3). That is a report,
not yet a gate. Enforcing it on new work only — `--new-from-rev=origin/main` —
is the obvious path and is an owner decision, not taken here.

**DECIDED 2026-09-08 — the owner decision above is taken, and the count-ratchet
that preceded it is deleted.** Amend-never-rewrite: the 377 / 447 / 374 / 268
measurements below and above all stand as recorded. What changed is what gates.
Between then and now the backlog was held by `LINT_BASELINE` in the justfile, a
hand-maintained CEILING (374, then 268) that `just lint` compared a full-tree
count against — failing when the count rose, and failing when it fell without
the number being lowered in the same commit. It was never satisfiable. Measured
2026-09-08, cold cache, private cache dir:

```
6e9e5dbb8 (main)   golangci-lint 2.13.1  ->  270   vs LINT_BASELINE 268
30f142505          golangci-lint 2.13.1  ->  270   the commit that SET 268
6e9e5dbb8 (main)   golangci-lint 2.12.2  ->  268   the version .github/workflows/build.yaml pins
```

The entire delta is two `SA4023` findings at
`server/evr_discord_reservation_commands.go:261-262` that staticcheck reports
from 2.13.1 on and not from 2.12.2 — linter drift, not a code regression. A
ceiling whose measurement moves with the developer's linter version is a chore,
not a gate, and this one was already red on the commit that authored it.

So: `just lint` is now `--new-from-merge-base=origin/main`, zero new findings
tolerated, and it is what `.githooks/pre-push` and the PR job in
`.github/workflows/build.yaml` run. `just lint-new` is an alias for it.
merge-base rather than `--new-from-rev` deliberately: it does not fire on
findings `main` introduced under you. The full-tree backlog is `just lint-all`,
uncapped, printed whole, and **not a gate** — it exits 0 at any count. Both
recipes keep the did-not-run guard and the foreign-path guard of defect class 6
below; those are what caught the `/var/tmp/nakama-lint/` inflation, and a report
from a linter that did not run is worse than no report.

**On the vet scope.** This block said `go vet ./...` until 2026-08-19. That form
**cannot pass**: it walks the vendored `internal/gopher-lua`, which has 25 findings
of its own (self-assignment, non-constant format strings, unreachable code) and is
not ours to fix. A mandatory command that can never exit 0 is a gate nobody can
satisfy, so it gets satisfied by ignoring it. The scoped form above is the one the
justfile, `scripts/test-audit.sh` and `.github/workflows/build.yaml` already use, and
it is clean at `8d2075037`. The `grep .` guard those three carry is load-bearing for
a different reason — see the comment in `build.yaml`.

**CONFIRMED 2026-08-19 — 377 is right, and the "451" that replaced it was not.**
Amend-never-rewrite: everything above stands. Between 2026-08-17 and 2026-08-19 a
campaign reported this baseline as **451** (staticcheck 168, unused 48) and recorded
377 as an under-count. Re-measured at `8d2075037`:

```
$ golangci-lint run --max-issues-per-linter 0 --max-same-issues 0     # warm cache
447 issues: errcheck 193, staticcheck 168, unused 47, ineffassign 21, govet 18
$ golangci-lint cache clean
$ golangci-lint run --max-issues-per-linter 0 --max-same-issues 0     # cold cache
374 issues: errcheck 193, staticcheck 95, unused 47, ineffassign 21, govet 18
```

**374 + the 3 gofmt findings this file recorded = 377.** The number above was correct
and is restored. The gap was a **stale analyzer cache**: 123 of the warm-cache
findings carried paths under `/var/tmp/nakama-lint/`, a scratch copy of this repo
that no longer exists (`ls` → No such file or directory). Two effects, the second
silent and the expensive one: those `file:line` citations pointed at nothing, and
generated-file detection has to *read* the file to find `DO NOT EDIT.`, so
`console/console.pb.go` lost its exclusion and contributed **71** findings on its own
— 73 of the 79 phantom `SA1019` hits. Under a real path, `SA1019` is 6.

So the standing baseline is **374 at `8d2075037`** (the 3 gofmt findings below were
fixed in `3258006b0`). Measure it with a cold cache, or with the foreign-path check
described in the defect class below.

Four files are `gofmt`-non-compliant on `main` and predate this note. Two are
trailing whitespace (`server/evr_lobby_builder_team_assignment_test.go`,
`server/evr_team_composition_test.go`); two are mis-indentation that reads like a
real bug — an `i := 0; i++` immediately before a `for i := 0; ...` that shadows it
— in `internal/skiplist/skiplist_test.go` and `internal/cronexpr/cronexpr_test.go`.
The `cronexpr` one is invisible to `golangci-lint` (skipped dir) but **visible to
`gofmt -l`, and therefore to pre-push check 2**.
**Resolved 2026-08-19, and one of the two was a real bug.** All four files were
reformatted in `3258006b0`; `just fmt-check` and `gofmt -l` are clean at
`8d2075037`. Checking what the mis-indentation had been hiding:
`internal/cronexpr/cronexpr_test.go:592-596` is a live bug:

```go
for b.Loop() {
    i := 0                                    // declared INSIDE the loop body
    expr := exprs[i%benchmarkExpressionsLen]
    i++                                       // dead -- reset to 0 next iteration
```

`BenchmarkNext` therefore benchmarks `exprs[0]` on every iteration instead of
cycling all 21 expressions. Same class as `5985fa448` ("repair b.Loop() conversions
that dropped the loop index"), which missed this one because `internal/cronexpr` is
a `.golangci.yml` skipped dir — so `ineffassign` never sees it. Not fixed here:
this note is a record correction, not a code change. It is a work-ledger item.

**CORRECTED 2026-08-19, hours later — `skiplist` is NOT fine; I checked one
function and generalised to the file.** This paragraph said
`internal/skiplist/skiplist_test.go` "is fine — its `for i := 0; i < len(ret); i++`
shadows nothing." That is true of the function I read and false of the file. Three
of its benchmarks carry the *same* defect as `cronexpr` and three more carry a
second one (`:216-219`, `:246-249`, `:276-279`, and `:227-230`, `:257-260`,
`:287-290` @ `3276ffef6`):

```go
for b.Loop() {
    i := 0                 // inside the body -- Delete(Int(0)) every iteration
    sl.Delete(Int(i))
}
...
for i := 0; i < 1000000; i++ {
    sl.Insert(Int(rand.Int()))
    i++                    // double increment -- inserts 500,000, not 1,000,000
}
```

So `BenchmarkIntDelete`/`Find`/`GetRank` operate on one key forever, and the
`Random` variants benchmark against a half-size skiplist. Recorded rather than
fixed, and recorded as a correction rather than an edit, because the wrong version
was committed in `17b79b0fd` and someone may have read it.

**FIXED IN CODE 2026-09-08 — all seven sites are repaired, and this time the
record was the defect.** Amend-never-rewrite: both blocks above stand as what was
believed on 2026-08-19. What is no longer true is their disposition. Each ends
"not fixed here" / "recorded rather than fixed", and that sentence outlived the
fix by nineteen days. `27adc9169` ("fix(bench): repair b.Loop() conversions that
measure one key forever") repaired exactly these sites and is an ancestor of
`6e9e5dbb8` through the merge `a9f11089b`. Verified at `6e9e5dbb8` by reading the
files, not the log:

- `internal/cronexpr/cronexpr_test.go:592-595` — `i := 0` is hoisted above
  `for b.Loop()`, `i++` is inside it. `BenchmarkNext` cycles all 21 expressions.
- `internal/skiplist/skiplist_test.go:216-219`, `:244-247`, `:272-275` — the same
  hoist, with `Delete`/`Find`/`GetRank(Int(i % 1000000))`.
- The `Random` variants' setup loops at `:226`, `:254`, `:282` are plain
  `for i := 0; i < 1000000; i++` with no second increment. They insert 1,000,000.

The orphaned `i := 0`/`i++` pairs `27adc9169` left behind were removed in
`e73c46634`, also an ancestor. (The `:246-249`/`:276-279` line numbers cited above
are pre-fix; the repair deleted lines and moved them.)

**What the stale entry cost.** "It is a work-ledger item" is not a description,
it is an instruction, and it stayed executable after the work was done — on
2026-09-08 it dispatched an agent to fix seven benchmarks that had been correct
since 2026-08-20. A "not fixed" note has no expiry and nothing recomputes it: the
code moved and the record did not. That is precisely the rot the handoff rule at
the top of this file exists to prevent, occurring in the file that states the
rule. A defect-class entry must name its disposition **and** the commit that
changed it, or it keeps dispatching.

**`internal/skiplist` is NOT a `.golangci.yml` skipped dir.** The block above and
defect class 7 both explain the linter's blindness as "both directories are
skipped". Half of that is wrong. `exclusions.paths` in `.golangci.yml` lists
`internal/gopher-lua` and `internal/cronexpr` — and the `formatters` block repeats
the same two. `internal/skiplist` appears in neither. So `cronexpr` was invisible
for two reasons and `skiplist` for one: **the linter ran on `skiplist` and still
could not see the defect.** That is the stronger finding, not the weaker one, and
it is why the method note in defect class 7 stands unchanged.

**CITATION ROT 2026-09-08 — the 2026-08-20 history rewrite orphaned every SHA
this file cited before that date.** `5985fa448` above is not the only one; it is
all of them. The scrub rewrote the commits, so each cited SHA survives only on the
local branches `backup/pre-scrub-2026-08-20` and
`backup/post-rebase-pre-msgfilter`. Neither is on `origin`, so in a fresh clone
these resolve to nothing at all, and in this one they resolve to a commit that is
not an ancestor of `main` — which reads as "the commit is missing" and is worth
ruling out before someone re-investigates a settled question. Each rewritten
commit kept its subject and committer date, so the counterpart is unambiguous:

| cited in this file | subject | resolves from `main` as |
|---|---|---|
| `a0c12bae8` | build(lint): migrate .golangci.yml to v2 so the gate can run at all | `1377e1a5c` |
| `3258006b0` | style: gofmt the four non-compliant files | `36be1d91f` |
| `8d2075037` | merge: land the P1-2/P1-3 alt-clear migration fixes | `8d1a0916b` |
| `5985fa448` | fix(test): repair b.Loop() conversions that dropped the loop index | `3a02de044` |
| `3276ffef6` | build(verify): make golangci-lint a gate, in the three places it wasn't | `11a9be549` |
| `17b79b0fd` | docs(agents): restore 377 as the lint baseline, and record why 451 was wrong | `10a353fa1` |

The originals are left in place above rather than substituted, because a reader
who arrives holding one of the dead SHAs needs to find it here. Cite the
right-hand column going forward. Measurements attributed to `8d2075037` were taken
at `8d1a0916b`; the tree is identical, only the SHA changed.

### Verify — one command, and it is the one every claim resolves against

`just verify` = fmt-check + exec-bit-check + vet + mod-tidy-check + lint +
test-audit. Non-zero if any fails; it runs all six and then reports, so a red
gofmt does not hide a red test suite. "Done", "fixed", "verified" and "green"
mean this recipe passed and nothing else.

`just lint` enforces NEW CODE ONLY: `--new-from-merge-base=origin/main`, zero
findings tolerated on the lines your branch changed. There is no number to
raise, lower, or babysit. `just lint-new` is an alias for it, and takes a REF.
(The `LINT_BASELINE` count-ratchet this superseded is recorded above, under
"On the `golangci-lint` flags, and its baseline.")

`just lint-all` prints the full-tree backlog, uncapped, and does NOT gate. Both
recipes refuse any finding whose path is outside the repo, and refuse a linter
that exited without running — a stale cache inflates the count and cites lines
that do not exist (see defect class 6 below). Measure the backlog with `just
lint-all` or a cold cache (`golangci-lint cache clean`), never a bare
`golangci-lint run`, which truncates by 60%.

Running two lint jobs at once fails with `parallel golangci-lint is running`.
In a second worktree, set `GOLANGCI_LINT_CACHE` to a private dir under
`/var/tmp` — that sidesteps the lock and guarantees the cold cache at the same
time.

### Build

- Go project: `just nakama` builds the binary locally
- Tests: `just test` (DB-free suite; no CockroachDB or Discord bot token needed)
- Full suite including DB-backed tests: `just test-db` (requires a reachable database at `TEST_DB_URL`)
- Test scope is every package except the vendored `internal/gopher-lua` — see
  `TEST_PKGS` in the `justfile` for what that exclusion costs and why. Prefer the
  recipes over a hand-written `go test ./server/...`, which silently skips
  `internal/`
- Docker image build (local only, no push): `just build` — FORBIDDEN without explicit approval, see Deployment above

### Tests — per-test-binary memory cap

A runaway test once reached 11.6 GB. The kernel OOM killer picks victims
machine-wide by heuristic, so it did not kill the test — it killed two unrelated
developer sessions. `scripts/go-test-limit.sh` fixes the *attribution*: it runs
each test binary in its own bounded cgroup so the offending test is the only
process eligible to die, and it dies naming itself.

`just test`, `just test-verbose` and `just test-db` apply it automatically.

To get the same protection on a raw `go test` (which is how the 11.6 GB run was
started), add this to `.claude/settings.local.json` — it is gitignored, which is
required here because the path must be absolute and `settings.json` `env` values
are **not** interpolated:

```json
{
  "env": {
    "GOFLAGS": "-exec=/ABSOLUTE/PATH/TO/nakama/scripts/go-test-limit.sh",
    "GO_TEST_MEMORY_LIMIT": "4G"
  }
}
```

**Substitute your own path.** Replace `/ABSOLUTE/PATH/TO/nakama` with the
absolute path to your checkout — `git rev-parse --show-toplevel` prints it. A
relative path will not work (`go test` runs the wrapper with cwd set to the
package directory), and neither will `${CLAUDE_PROJECT_DIR}`, which is passed
through literally for the reason above.

One absolute path covers every worktree — the wrapper only wraps whatever binary
it is handed, so it does not care which checkout it lives in.

- Default cap is 4G per test binary. Raise for one run: `GO_TEST_MEMORY_LIMIT=8G go test ...`
- Disable: `GO_TEST_MEMORY_LIMIT=off`
- Degrades to running unwrapped where cgroups are unavailable (CI containers, non-systemd), so it can never fail a run that would otherwise pass.
- Do NOT rely on `GOMEMLIMIT` for this. It is a soft limit: against a genuinely
  live heap Go keeps allocating and GC-thrashes to the timeout instead of failing.

### Pre-push hook (automated gate)

The repo ships a pre-push hook in `.githooks/pre-push` that checks:
0. Destination — refuses a push that **resolves** to `main`
1. Tag format (`v*` tags must include `-evr.<N>`)
2. `gofmt` compliance
3. `go vet ./server/...` (not the changed packages -- a change under `internal/` gets no vet coverage here; CI vets the full tree)
4. `gopls` diagnostics on changed files
5. `go mod tidy` hasn't drifted

Install: automatic — running any `just` recipe arms the clone. Explicitly:
`just hooks` (or `git config core.hooksPath .githooks`).

**The hook is off until installed, and that failure mode is silent** —
`core.hooksPath` is local config and cannot be committed, so nothing in the
repository can activate it on its own. Git refuses that deliberately: a clone
that armed its own hooks would be arbitrary code execution on `git clone`.

So the auto-arm shrinks the window rather than closing it. **If you clone and
push without running a single `just` recipe, you are unguarded.** `just --list`
does not count — just evaluates variables lazily and `--list` does not trigger
them. Check with `git config --get core.hooksPath`; it must print `.githooks`.
`git push --no-verify` also skips the hook entirely.

The backstop for everything the hook cannot cover is
`.github/workflows/main-push-audit.yaml`, which is server-side and arms itself —
but detects after the push has landed rather than preventing it.

Check 0 exists because a worktree branch created from `origin/main` *tracks*
`origin/main`, and with `push.default=tracking` git resolves the destination
from the upstream rather than the branch name — so `git push -u origin
my-branch` lands on `main`. That has happened twice here. Push with an explicit
refspec (`git push origin HEAD:refs/heads/<branch>`); to push to `main`
deliberately, say so: `ALLOW_MAIN_PUSH=1 git push ...`.

The server-side backstop for an uninstalled hook is
`.github/workflows/main-push-audit.yaml`, which flags a commit that reached
`main` without a PR. It is detection after the fact, not prevention.

### Architecture rules

- **`server/evr_*.go`** is custom EchoVR code. Upstream Nakama code is rarely modified.
- **Symbol hash** is CSymbol64 (see `server/evr/core_hash.go`), NOT any other hash.
- **Matchmaker** is the most complex subsystem — changes need integration tests.
- **Party follow** path (`TryFollowPartyLeader` / `pollFollowPartyLeader`) has 30+ unit tests.
- **Display names** have three systems (Nakama, EchoVR in-game, Discord) that interact in
  non-obvious ways.
- **Log discipline**: expected behavior is `info` or `debug`. `warn` = someone should look.
  `error` = something broke. Never downgrade `warn` to `debug` without explicit review.

### Hard invariants (DO NOT CHANGE)

- **Guild isolation is absolute.** All matchmaking streams, tickets, queries, and lobby
  searches are scoped to `GroupID`. Players in different guilds NEVER match together,
  even in public modes. Do NOT normalize, nil-out, or bypass GroupID for "cross-guild"
  matching. Any code that sets `GroupID = uuid.Nil` in `MatchmakingStream()`,
  `GuildGroupStream()`, `MatchmakingParameters()`, `BackfillSearchQuery()`, or any
  other matchmaking path to enable cross-guild pooling is wrong and must not be
  introduced — if you see it, flag it as a bug. This has been incorrectly "fixed"
  multiple times. The isolation itself is not a bug.

### Do not read "gates exist" as "`main` is protected"

Two guards cover pushes to `main`, and neither is complete:

- `.githooks/pre-push` **prevents**, but only once armed. `core.hooksPath` is
  local config and cannot be committed, so a fresh clone is unguarded until it
  runs a `just` recipe. `git push --no-verify` skips it entirely.
- `.github/workflows/main-push-audit.yaml` arms itself, but only **detects** —
  after the fact.

Branch protection requiring a PR is the real answer, and it is a repository
setting, not ours.

### Known defect classes with no mechanical detector

Recorded so a second occurrence is recognized as a second occurrence. Each has
been observed at least once in this repo.

1. **A method added to a shared test double silently disables subclass fault
   injection.** Go embedding does not dispatch virtually: when a base double
   gains a method, an internal call resolves to the *base's* implementation,
   never a subclass override. The failure is silent — the injected fault simply
   does not occur and the test passes. Load-bearing for #394, whose remaining
   work is "convert more call sites to `MultiUpdate`."
2. **A concurrency test that never achieves concurrency.** A `-race` test here
   passed against a deliberately unlocked accessor because the goroutines never
   overlapped. Fixed in the instance with a start barrier; the general case is
   unsolved and there is no lint for it. Run any new `-race` test once against
   a deliberately broken version and confirm it fails.
3. **Installing into an occupied slot without enumerating what is already
   there.** #546 rewrote `.githooks/pre-push` without checking what it held and
   destroyed five gates to install one. Before writing a hook, config, or gate
   at a fixed path, read what occupies that path first.
4. **A guard that reports without preventing.** A check that logs, warns, or
   audits but never blocks — and is then cited as if it enforced. Ask what
   happens when it fires. **Worst form, observed 2026-08-16:** `golangci-lint`
   was listed above as mandatory while failing at config load, so it neither
   reported *nor* prevented, for about three years. A gate you have never seen
   produce output is not a gate. Run it once and look.

5. **A test double that embeds a nil `runtime.NakamaModule`, so adding any
   interface method call to production code panics an unknown subset of the
   suite.** **38 distinct types across 31 `*_test.go` files** embed the interface
   and implement only what they need; every other method is a nil dereference at
   call time, not a compile error. Worse, a Go test panic aborts the whole test
   binary, so one run reveals exactly **one** offender — you fix it, re-run, find
   the next. There is no way to enumerate the true break set in advance.
   Observed three times in one day (2026-08-16), by three independent changes
   adding `MetricsCounterAdd` and `StorageWrite` calls.
   **Method:** iterate to green and report the count you reached; do not
   pre-emptively stub all 38. **Where to put the stub:** on the shared base
   (`occTestNakamaModule`) when many embedders need it — one edit fixed five —
   or on the *leaf* double when only one does. A leaf method shadows a promoted
   one and compiles; two definitions on the same receiver do not. Defect class 1
   does **not** apply to stubs added this way, but say why in a comment at the
   method: no embedder defines it, and the call arrives through the interface,
   which dispatches to the outermost type.

6. **A stale analyzer cache inflates a measurement while every flag is honest.**
   Observed 2026-08-19. `golangci-lint` reported 447 findings warm and **374** cold
   at the same commit. 123 of the warm findings carried paths under
   `/var/tmp/nakama-lint/` — a scratch copy of this repo that no longer existed. The
   cache had retained analysis results keyed to that tree's paths. Nothing was
   truncated and nothing reported itself; the number was simply larger than the tree,
   which is what makes it worse than the capped-count failure `FORMS.md §Bound`
   covers. The expensive half was silent: **generated-file exclusion has to read the
   file** to find `DO NOT EDIT.`, so an unreadable path defeats it, and
   `console/console.pb.go` alone contributed 71 phantom findings. A campaign planned
   against the inflated number and recorded it over a correct one.
   **Detector, and it is cheap:** a finding whose path does not resolve to a file
   inside the repo. Any measurement used to plan work runs `golangci-lint cache
   clean` first, or greps its own output for a foreign path. Wired into `just verify`.

7. **A `b.Loop()` conversion that dropped the loop index.** Go 1.24's `b.Loop()`
   replaced `for i := 0; i < b.N; i++`, and the mechanical conversion has three
   times produced a benchmark that measures one input forever. Two shapes, both
   observed here: the index declared **inside** the loop body (so it resets every
   iteration), and a surviving `i++` in the body of a `for i := 0; ...; i++` (so
   the loop runs half its iterations). **`ineffassign` and `staticcheck`
   structurally cannot see either** — the assignment IS used, on the very next
   line; it is the *reset* that is wrong, not the write.
   Occurrences: `5985fa448` (a batch, fixed); `internal/cronexpr/cronexpr_test.go`
   `:592-596`; `internal/skiplist/skiplist_test.go` six sites. The last two were
   invisible to the linter for a second reason as well — both directories are
   `.golangci.yml` skipped dirs. **Method:** when converting or reviewing a
   `b.Loop()` benchmark, print or assert the input actually varies across
   iterations; a benchmark that never changes its input still reports a plausible
   ns/op.
   **CORRECTED 2026-09-08 — the occurrence list is closed, and one of its two
   reasons was wrong.** The method note above is untouched and still holds; this
   corrects only the facts around it. All three occurrences are fixed: the
   `5985fa448` batch (cite it as `3a02de044`, see the citation-rot table above),
   the `cronexpr` site and the six `skiplist` sites, the last two in `27adc9169`
   with follow-up `e73c46634` — both ancestors of `6e9e5dbb8`, verified in the
   source. Nothing here is open work. And "both directories are skipped dirs" is
   false: `.golangci.yml` skips `internal/gopher-lua` and `internal/cronexpr`
   only. `internal/skiplist` is linted, and `ineffassign`/`staticcheck` still saw
   nothing — which is the point of this entry. The blindness is structural, not a
   skip-dir artifact, so **a linted directory buys no protection against this
   class.**

8. **Trusting a per-ticket query to keep guilds apart.** Every EVR ticket carries
   `+properties.group_id:<guild>` in its query, and that is the only thing that
   scopes a ticket's search to its own guild. The upstream matchmaker then unions
   the hits of every ticket and partitions the union by `game_mode` alone
   (`server/matchmaker_process.go`, `processWithProcessor`), so one processor call
   can hold several guilds. `EvrMatchmakerFn` used to take `group_id` from
   `entries[0]` and run the whole batch under it: the isolation held only while one
   guild queued per cycle, and nothing failed when it stopped holding. This is
   fail-open on a fail-closed control: a guarantee that "Guild isolation is
   absolute" rested on the ticket author's query, not on a check at the point of
   use. Production showed one guild id across 3,647 matches in 7 days, which is why
   it stayed latent. Fixed by partitioning on `group_id` inside `EvrMatchmakerFn`
   (`TestIntegrationProcessorCombatCrossGuildIsolation`).
   **Method:** any code that receives a batch of entries from outside the EVR
   package and reads `group_id` (or any isolation key) from one element must
   partition by that key first. A test for isolation must build tickets through
   `LobbySessionParameters.MatchmakingParameters`, not by hand, and feed two
   guilds that each can fill a match alone, so a mixed result is visibly wrong.

The dominant related anti-pattern, and the one most often found here, is
**fail-open on a fail-closed control**: a gate that, when its input is missing
or its dependency errors, admits instead of refusing.

### Common violations to flag on sight

- Removing logging (debug/warn/error) without explanation
- Adding nil checks that mask the real bug instead of fixing it
- Fixes that touch multiple subsystems when the root cause is in one place
- Commits without test changes for logic modifications
- Parallel goroutine joins to the same match (use sequential with early termination)
- Hardcoded Symbol values instead of `ToSymbol()`
- Matchmaker changes without running integration tests

## Commit identity

> **Maintainers only.** Work an agent does for the maintainers is authored as `Spritz Metis Sprock <spritz@sprock.io>`, unsigned (`--no-gpg-sign`), with one `Co-Authored-By: <agent name> <agents@sprock.io>` trailer for the agent that wrote it and `Co-Authored-By: Andrew Bates <a@sprock.io>`. A new seat worktree sets that identity with `git config extensions.worktreeConfig true`, then `git config --worktree user.name "Spritz Metis Sprock"`, `git config --worktree user.email spritz@sprock.io` and `git config --worktree commit.gpgsign false`. Your own checkout keeps your identity and signing. Verify after each commit: `git log --format='%h %G? %an %ae %(trailers:key=Co-Authored-By,valueonly)' -1`.

Contributors: commit as yourself, under the name and email you use on GitHub. If an agent helped write the change, add one `Co-Authored-By: <agent name> <email>` trailer for it. Verify with the same `git log` line.
