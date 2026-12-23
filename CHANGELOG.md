# Changelog

## [Unreleased]

### Changed

- Read [Upgrading to 0.4.0](docs/guides/upgrade-0.4.0.md) before the first start: workers that share a token
  or use a signed key stop working until each has its own token (hivebus/WO-426)
- A worker token acts only as the participant with its ID: it registers, heartbeats, reads and delivers only
  its own sessions and messages, and polls, claims, renews, completes, streams and asks only under its own ID.
  Another participant's session, message or lease answers like an unknown one (hivebus/WO-415, hivebus/WO-416,
  hivebus/WO-433)
- A heartbeat keeps a session and no longer creates or revives one, and registering a session replaces every
  earlier session of that participant (hivebus/WO-415, hivebus/WO-428)
- Workers authenticate with a token file; signed worker keys are refused, and the reply says what to use
  instead. Signed operator keys work as before and can be set beside a token file (hivebus/WO-424)
- IDs have one stated form and are refused, never trimmed, outside it. A token file with an unknown field, a
  repeated key hash or one ID with two roles stops the server (hivebus/WO-414)
- A token file entry may grant `handles`, `channel_roles` and `capabilities`; two keys for one ID must grant
  the same, and a handle in a repository belongs to one ID. `HIVEBUS_TOKENS_JSON` takes the same
  list (hivebus/WO-418)
- A restricted channel admits a worker by its token's ID or its `channel_roles`, not by what its session
  states; operators and servers without authentication read every channel (hivebus/WO-419)
- A task goes to a worker only when its `recipient`, `to` and `capability` all admit that worker, at poll and
  at claim. With authentication, capabilities come from the token file or an operator's approval, an operator
  acting for a worker is held to what that worker holds, and a task with no selector goes to
  nobody (hivebus/WO-420)
- A worker adds files only to the task it holds a lease on, and reads only that task's files, the operator's
  and those the task names; a digest alone opens nothing. A read whose lease ends while the file is being read
  returns nothing. Files uploaded before this release stay readable to a worker only if they were attached
  when the thread was created (hivebus/WO-423)
- What a worker submits on a claimed task records `trace.verified` as false and no promotion status, and a
  clarification carries an authorization the server writes, with approval pending. A signed envelope that
  states otherwise, or a clarification payload with unknown, repeated or null fields or text that is not valid
  Unicode, is refused (hivebus/WO-422)
- `ask` registers its session under its own `--from` ID, with a token too, and `answer` registers again when
  its session is gone, so it keeps running across an upgrade or a replacement (hivebus/WO-417)
- `serve --auth-disabled` listens only on a loopback address (hivebus/WO-417)
- The first start on an older database copies it and says where, then expires active leases and queued
  messages, has every session register again, lowers capability approvals and closes unanswered questions. It
  happens again when a database run with auth disabled is served with auth on. A start that fails before the
  reset is saved leaves no copy behind (hivebus/WO-425)
- `hivebus version` reports `version`, `binary_sha` and `binary_built_at`; release builds set the full commit
  and build time (hivebus/WO-173)
- Worker routes go through one router that applies authentication itself and accepts one
  registration (hivebus/WO-413)
- Source comments name the work orders behind the embedding, conformance, boardroom, handle, version, ask and
  serve code (hivebus/WO-218)
- A file read reports the content type of the record that admits it, not of another upload of the same
  bytes (hivebus/WO-435)
- The copy the upgrade makes is readable only by the account that ran it, and a start that fails says how to go back
  to the previous version (hivebus/WO-437)
- An open clarification holds up its own task only. A worker's question needs text, a round and a deadline in the
  future, and a payload that does not say one thing exactly is refused (hivebus/WO-438)
- An approval that has lapsed does not come back through the worker's own results, and a new approval counts from
  the moment it is given (hivebus/WO-439)
- Files added under a task are read by whoever holds its lease next; the conformance samples give one agent the same
  agent and participant ID; and the guides and `ask` help describe what is shown, what a signed operator key lacks
  and what an older client will do (hivebus/WO-441)

### Added

- `embed.ServeLocal` serves Hivebus over a caller-provided local listener, so another program can host the bus
  in-process; `LocalConfig.TokensFile` lets it authenticate workers (hivebus/WO-150, hivebus/WO-424)
- A public `conformance` package with golden JSON fixtures for the `/v0/agents/*` wire contract, which
  consumers can run in their own CI. The protocol version goes from 0.2.0 to 0.4.0 (hivebus/WO-151,
  hivebus/WO-178, hivebus/WO-179, hivebus/WO-161, hivebus/WO-162, hivebus/WO-426)
- Directed sends by `target_handle`, with an optional `repository`: the server resolves the handle to the
  participant the token file grants it, online or not, and records how it resolved (hivebus/WO-174,
  hivebus/WO-175, hivebus/WO-421)
- `hivebus say`, `hivebus inbox` and `hivebus listen` send, read and acknowledge local
  messages (hivebus/WO-153)
- An upgrade guide, token setup and a boardroom and embedding guide, and a plain statement in `answer --help`
  and `SECURITY.md` of what an operator token admits (hivebus/WO-426, hivebus/WO-153)
- Windows release artifacts for amd64 and arm64, and install instructions for Go, release archives and the
  optional Homebrew tap (hivebus/WO-173)
- CI runs on pull requests to release branches (hivebus/WO-206), and a check on pull requests and on main
  fails when private tooling names or personal signing identifiers are tracked, or when its search
  fails (hivebus/WO-364)
- `--worker-token-file`, `--operator-token-file` and `--signing-key-file` read a token or key from a file only you
  can read, so it need not be a program argument; the guides use them and set the mode of the signing seed before
  writing it (hivebus/WO-436)

### Fixed

- `answer` no longer marks messages it does not handle as read; `ask` uses a live session of its own instead
  of registering over it, so an agent can answer and ask under one ID, and marks as delivered only the queued
  message that is the reply it verified (hivebus/WO-429)
- The first registrations on a new database no longer refuse one of the callers when they arrive
  together (hivebus/WO-434)
- A message ID that needs escaping can be marked delivered; inbox and listen print what they read when marking
  fails; say, inbox and listen leave a live session and its answer key as they are; and one failed query no longer
  holds back the answers behind it (hivebus/WO-440)
- Half a surrogate pair is refused wherever a worker payload escapes it, and a worker's own field may hold any JSON
  number (hivebus/WO-438)
- `watch` reads its token from `--token-file` too; the guides write secret files only once their mode is set, and
  say that say, inbox and listen do not renew a live session (hivebus/WO-436)
- An upgrade that fails before the database is opened also says how to go back (hivebus/WO-437)
- The token-file tests no longer expect one system's error text (hivebus/WO-436)

## [0.3.5] - 2026-12-23

### Fixed

- Concurrent writes of the same artifact no longer share a temp file, so none of
  them can fail or expose a short file because of another (hivebus/WO-365)
- A thread that already has a work order for a project refuses a different
  promotion to it with 409, and the tracker's idempotency key now follows the
  diagnosis. An attempt whose answer was lost before the upgrade can create a
  second work order when retried after it (hivebus/WO-73)
- Thread watch delivers every stored event kind and never a promotion record's
  content. A failure ends the stream with an `error` event carrying a fixed
  code. A script that runs `hivebus watch` now gets a non-zero exit when the
  stream ends early, without a valid closing event for the watched
  thread (hivebus/WO-407)

## [0.3.4] - 2026-12-22

### Changed

- Cite the work order behind every changelog entry (hivebus/WO-215)
- Check the changelog format in the test suite, and publish a release only after
  tests, vet and lint pass, with its changelog section as the notes (hivebus/WO-216)
- Pin the Trivy scan action to the commit of release v0.36.0 (hivebus/WO-221)
- Take the Go version for release builds from `go.mod` (hivebus/WO-222)
- Name the work order behind each declaration in comments; no code changes (hivebus/WO-218)

### Fixed

- Isolate git-backed CLI tests and resolver git subprocesses from host global, system, and environment git configuration (including `GIT_CONFIG`) and hooks so local test runs do not depend on machine git settings. (hivebus/WO-201)

## [0.3.3] - 2026-12-22

### Security

- `GET /v0/threads/{threadID}/watch` and `hivebus watch` now require an operator token. Worker tokens could previously read thread history through watch. Affected versions: v0.2.0 to v0.3.2. Anyone tailing threads with a worker token must switch to an operator token. (hivebus/WO-206)

## [0.3.2] - 2026-06-17

### Added

- Prebuilt binaries for macOS and Linux (amd64/arm64) published on each tagged release, plus a Homebrew formula in `obstalabs/homebrew-tap`. Install without a Go toolchain. (hivebus/WO-146)

## [0.3.1] - 2026-06-17

### Fixed

- `go install github.com/obstalabs/hivebus/cmd/hivebus@latest` now resolves to a valid release. The `v0.1.1` and `v0.2.0` tags predate the module-path migration and declare the old path; they are now `retract`ed in `go.mod` so the toolchain skips them. (hivebus/WO-142)
- `hivebus version` now reports the real module version for `go install`-built binaries (via embedded build info) instead of the `dev` placeholder; `make build` still injects the exact version/commit/date. (hivebus/WO-142)

## [0.3.0] - 2026-06-17

### Added

- `hivebus ask` read-only query/answer primitive for signed direct agent questions. (hivebus/WO-84)
- `hivebus ask --server` live delivery for signed localhost ask/answer dogfood loops. (hivebus/WO-94)
- `hivebus ask --insecure` for tokenless live ask against a `serve --auth-disabled` server. (hivebus/WO-104)
- Local ask/answer dogfood conveniences: insecure ask self-registration, answer public-key files, and auth-disabled serve env skipping. (hivebus/WO-108)
- `hivebus answer` conservative repo_status answerer loop for local signed ask/answer round trips. (hivebus/WO-95)
- Answerer key discovery with ask-side `known_answerers` pinning for live ask verification. (hivebus/WO-122)
- Signed repo_status observation context with repo ID, absolute git dir, and git-dir inode binding. (hivebus/WO-119)
- Named observation binding levels (`git_dir_inode` / `git_dir_path` / `repo_id_only`) reported on every verify — no silent downgrade — plus `--expect-remote` and local-clone-derived remote-fingerprint binding for cross-machine asks. (hivebus/WO-123)
- `docs/specs/observation-context-v0.md`: the dated, code-true specification of the observation-context binding and verification algorithm. (hivebus/WO-137)
- `docs/guides/remote-ask-over-ssh.md`: runbook for running the ask/answer loop across two machines over an SSH reverse tunnel, with a verified transcript. (hivebus/WO-128)
- README documents the cross-machine dispatch → remote-agent report-back flow, verified at the remote binding tier. (hivebus/WO-136)
- `SECURITY.md`: disclosure policy and the honest envelope-signature verification state. (hivebus/WO-145)
- Orthogonal envelope routing fields for visibility, scope, reply policy, redirects, and collection. (hivebus/WO-82)
- Signed envelope schema primitives for query, answer, request, and authority directive messages. (hivebus/WO-87)
- Typed NeuroRouter agent-run lifecycle envelopes (`nr.run.*`) for preserving governed-run receipts. (hivebus/WO-47)

### Changed

- Quick Start rewritten as the "ride a second agent" loop: `go install`, then serve/answer/ask across terminals — no environment-variable ceremony. (hivebus/WO-140)
- README explains the wider product stack (`workledger` is the CLI for [Hiveram](https://hiveram.com); NeuroRouter is the live-session bridge) so the open-core-vs-paid line is explicit. (hivebus/WO-144)
- `hivebus ask --server` now exits 0 for delivered queries with no trusted answer and reports `delivered=true`, `answers=0`; delivery failures still exit non-zero. (hivebus/WO-109)
- `hivebus ask --server` now prefers a later valid signed answer over an earlier unverified candidate in the same inbox batch. (hivebus/WO-110)
- `hivebus answer --print-public-key` now requires `--signing-key` instead of printing a throwaway random key. (hivebus/WO-112)
- Module path migrated to `github.com/obstalabs/hivebus`; LICENSE copyright is `Obsta Labs LLC`. (hivebus/WO-129, hivebus/WO-134)
- Contributions now require a Developer Certificate of Origin sign-off (`git commit -s`); CI rejects unsigned-off pull request commits. (hivebus/WO-129)

## [0.2.0] - 2026-04-20

- Add worker leases, runtime auth, dispatch, context snapshots, and resume capsules for the v0 HTTP runtime. (hivebus/WO-23, hivebus/WO-27, hivebus/WO-29, hivebus/WO-32, hivebus/WO-41)
- Add artifact manifests, thread artifact storage, SSE thread watching, partial result streaming, and clarification request flow. (hivebus/WO-24, hivebus/WO-25, hivebus/WO-26)
- Define capability lifecycle, artifact trust, edge routing, authorization, clarification lifecycle, participant type, and channel access schemas. (hivebus/WO-7, hivebus/WO-8, hivebus/WO-9, hivebus/WO-10, hivebus/WO-11, hivebus/WO-12, hivebus/WO-21)
- Add nullbot intake, work-order bridge promotion, agent messaging queues, channel access control, and inferred worker capabilities. (hivebus/WO-2, hivebus/WO-20, hivebus/WO-21, hivebus/WO-35)
- Add unified Obstalabs `ol_` license verification for billing v2 entitlements and document the shared billing contract. (hivebus/WO-42, hivebus/WO-43)
- Clarify that deployment location is not the edition boundary: Free stays self-hostable, Pro is single-tenant on any deployment target, Teams adds shared coordination, and Enterprise adds corporate controls. (hivebus/WO-28)

## [0.1.1] - 2026-04-15

- Add `hivebus serve` as the first runnable v0 HTTP runtime. (hivebus/WO-22)
- Persist thread events in an append-only SQLite log with deterministic replay. (hivebus/WO-3, hivebus/WO-22)
- Expose thread create, append, replay, and health endpoints for local smoke use. (hivebus/WO-22)
- Document the new runtime surface and update wording around optional Hiveram execution integration. (hivebus/WO-22)

## [0.1.0] - 2026-03-31

- Scaffold Hivebus as a Go project with CLI, CI, release config, and documentation. (hivebus/WO-1)
- Add typed protocol models for envelopes, threads, diagnoses, and artifacts. (hivebus/WO-1)
- Add edition policy limits and deterministic work-order drafting rules. (hivebus/WO-1)
- Add a sample nullbot-to-workledger case bundle for the v0 protocol. (hivebus/WO-1)
- Clarify the repo split: free stays in `hivebus`, while non-free tiers live in `hivebus-pro`. (hivebus/WO-4)
- Define the community vs paid feature boundary and formalize the canonical workledger integration contract. (hivebus/WO-5)
- Name the paid-side background guidance layer `Adaptive Optimization`. (hivebus/WO-6)
