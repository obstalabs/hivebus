# Changelog

## [Unreleased]

## [0.4.0] - 2026-12-29

### Added

- `hivebus say`, `inbox` and `listen` send and read plain text messages between
  processes on one machine. They accept only a bus address on this machine,
  follow no redirect and use a proxy only if the proxy runs
  here (hivebus/WO-153)
- With `--ack`, a failed acknowledgement no longer hides the messages that were
  read: they are printed with the error and the command exits
  non-zero (hivebus/WO-440)
- `docs/SKILL.md` teaches an agent to use `say`, `inbox` and `listen`, including
  what its user must allow for Claude Code, Codex and agy. `hivebus guide`
  prints it, and a test runs every command in it (hivebus/WO-476)

### Changed

- `localhost`, `localhost.`, the 127.0.0.0/8 addresses and `::1` count as this
  machine, by one rule wherever hivebus asks that question (hivebus/WO-153)
- Reading a repository for one answer may take 90 seconds, after which the query
  is refused and `answer` logs why. A heartbeat that is due goes out before each
  query (hivebus/WO-481)
- `answer` no longer states whether a repository has uncommitted changes: a
  status answer carries no `dirty` field and is signed as `repo_identity`. To
  know, ask the agent that works there, or run `git status` there. Upgrade both
  sides: `ask` of 0.3.6 or earlier reports such an answer as unverified, shows
  no answer and still exits 0. For an answer of an earlier version, `ask` prints
  `"dirty": "not stated"` and sets `dirty_not_stated` (hivebus/WO-481)
- The time an answer lives counts from when it is sent, and the next heartbeat
  from when the last one was asked for (hivebus/WO-481)
- Without `--artifacts-dir`, `serve` keeps artifacts in the folder `artifacts`
  next to the database, no longer in `.hivebus/artifacts` of the directory it is
  started in. With the default database both are the same folder. The folder is next to the path as you give it, so a link to a database in
  another directory has another folder than the file it points to. If `--db` named a database elsewhere and an older folder is in the current directory, `serve`
  says so at start; move its contents, or name it with
  `--artifacts-dir` (hivebus/WO-488)
- `ask` without `--server` is now an error; it used to print a made-up answer as
  delivered. With `--offline` it prints a sample marked `"sample": true` and
  `"delivered": false` (hivebus/WO-490)
- The seed recipes of the ask and answer guide create the signing seed readable
  by you alone (hivebus/WO-476)
- Name the work order behind each new function in comments; no
  code changes (hivebus/WO-476)

### Fixed

- `ask` spends at most 5 seconds in all reading the repository it asks about,
  however many replies it checks, and stops when the command is
  stopped (hivebus/WO-481)
- `answer` refuses once, with `repo_status_unavailable`, when what it would say
  is over the size of an answer; it used to fail and read the repository again
  at every poll (hivebus/WO-481)
- `answer` renews its lease when a renewal is due after a read of its inbox,
  also when the inbox is empty (hivebus/WO-481)
- No field of a session stored by an earlier version makes a reply to a send or
  an inbox read too large for a client to read (hivebus/WO-530)
- `ask` finds its answer however many older replies and messages wait in its
  inbox, and acknowledges the reply it accepted once it has printed it. Replies
  to other questions asked under the same name are left there until they
  expire (hivebus/WO-108)
- A session stored by an earlier version with an agent ID that the name rule
  refuses is shown without it, so it can join again, with the default roles,
  and read and send. A message already queued for such an agent ID is read
  without it (hivebus/WO-516)
- Roles or capabilities sent as an empty list are cleared; not sent at all, they
  stay as they are (hivebus/WO-519)
- A repository address with very many helper prefixes is read in a moment; it
  could hold `answer` for minutes (hivebus/WO-520)
- The command `serve` names to close an artifact folder changes that folder
  alone, not what is in it (hivebus/WO-522)
- An inbox read never lists a message that is past its time (hivebus/WO-433)
- `ask` marks read the record that held the reply it printed, also when another
  waiting record uses the same message ID (hivebus/WO-108)
- `ask` shows a refusal of a status question with its reason; it used to report
  it as unverified. A refusal of an unknown question type is cut to size and
  sent, whatever the length of the type (hivebus/WO-481)
- `answer` reads which branch is checked out once and states the commit of that
  branch, or for a detached HEAD the commit that same read held. In the reftable
  format or with `HEAD` as a symbolic link, both come from one listing of git's.
  Not covered are a bare repository, where git is asked in separate calls as in
  0.3.6, and a linked worktree that was moved by hand. It refuses when the origin
  address cannot be read, and reports one of which nothing can be shown as
  unreadable; one made of line ends only still counts as none. `ask` reads your
  own origin the same way (hivebus/WO-481)
- In a linked worktree whose name ends in a no-break space, `answer` no longer
  takes the git directory of its neighbour. A `--repo` that itself ends in one
  is still cut, as below (hivebus/WO-481)
- A path such as `link/../project` is followed as the system reads it, for
  `--repo`, and one the system cannot follow is refused. Spaces at the end of
  `--repo` are still cut (hivebus/WO-481)
- The artifact folder that `serve` reports is the one it uses, also for a path
  such as `link/../artifacts`, and so is the database path. When the database is
  itself a link, a path with `..` puts the default artifact folder next to the
  file it links to (hivebus/WO-488)
- An `--expect-remote` that is empty, or not an address `ask` can compare, is
  refused at once, and addresses of which nothing is left to compare never
  match (hivebus/WO-489)
- An empty `--participant` or `--expect-participant` is refused instead of
  leaving nobody joined or the name unchecked (hivebus/WO-519)
- `ask` joins like `say`, `inbox` and `listen`: nothing is registered or
  acknowledged unless the server says whose session it is or that there is none,
  and two different names in `--participant` and `--expect-participant` are
  refused first. With `--insecure` the question too is sent only after that; with
  login on it is sent first. Joining a running session again keeps its agent and
  roles; one that has expired or was replaced starts with the
  default roles (hivebus/WO-519)
- Writes made at the same moment no longer fail with "database is locked": two
  agents sending together could lose one message. A write that still cannot get
  its turn within 5 seconds is answered with status 503 and can be tried again,
  and reading an inbox waits for writers only when an old message has to be
  expired first (hivebus/WO-433)
- A poll passes over a task record that cannot be decoded or does not validate,
  that is stored under an ID other than its own, or whose message ID begins or
  ends with white space. Such a record used to fail the poll or be offered again
  and again, holding up the tasks behind it. For up to 1,000 such records the
  server writes one line each to its error output, after a poll that succeeds,
  with the record number and the reason, then one line saying there are
  more (hivebus/WO-464)
- An intake request that lists one artifact ID both in `thread.evidence` and in
  `artifacts` is refused before anything is stored. Until now it answered 400
  and still stored the thread, which could not be read. A thread that is already
  damaged is not repaired by the upgrade (hivebus/WO-464)
- No client call waits without end. `say`, `inbox`, `listen`, `ask` and `answer`
  give up on a call after 30 seconds, or sooner near the end of `--timeout` (never
  before 2 seconds), and `ask` stops waiting when the command is ended. `watch`
  limits connecting and the reply headers only, so its stream stays open. A
  reply, or one `watch` event counting all its lines and line ends, larger than
  64 MiB is refused (hivebus/WO-445)
- A message ID must be 1 to 200 letters, digits, `.`, `_`, `:` or `-`, and not
  `.` or `..`; anything else is refused when sent, because a reader could not
  acknowledge it. Such messages already stored are left out of inboxes, with one
  line each on the server's error output, and expire. `answer` goes on to the
  next message when one fails (hivebus/WO-483)
- An inbox lists waiting messages in the order the server stored them. Messages
  queued within the same second could be listed out of order, and a read could
  take newer ones before an older one (hivebus/WO-529)

### Security

- `answer` no longer runs programs that the repository it describes names in its
  own configuration, and what it passes to git is limited to a short list of
  environment variables; of the settings given through the environment, only
  `safe.directory` entries remain. A relative `GIT_CONFIG_GLOBAL`,
  `GIT_CONFIG_SYSTEM`, `HOME` or `XDG_CONFIG_HOME` is taken from the folder
  `answer` was started in. It refuses when one git call prints above 64 MiB to either of its outputs. git
  2.22 or newer is needed. `ask --repo` reads the addressed repository with the
  monitor and hooks off and no transport, for at most 5 seconds (hivebus/WO-481)
- `serve` returns an artifact only when its bytes match the digest asked for, and
  refuses a link or special file it finds where it would read or write below the
  artifact folder; the folder you name may itself be a link. It checks and then
  opens by name, so someone who can write into the artifact folder can still swap
  one in between. A file over 1 GiB is neither taken nor returned (hivebus/WO-488, hivebus/WO-249)
- An artifact upload that is refused when it is checked stores nothing (two
  uploads under one ID at once, or a failed database write, can leave the
  refused bytes stored), a content type over 256
  bytes is refused, and uploading an artifact's bytes again, under an ID the
  thread does not have yet, repairs a stored copy that no longer matches its
  digest or is too large to read. One that permissions keep from being read is
  not repaired, and the upload fails (hivebus/WO-517)
- `ask` compares the remote address as written in git configuration, as
  `answer` reports it, so rewrite rules of yours no longer refuse an honest
  answer or show up in its errors. A remote address that `ask` prints carries no
  user part; `answer_redacted` says when the printed answer was changed, for a
  user part, for `dirty`, or for hidden characters printed as escapes, and then
  no longer matches its signature (hivebus/WO-489, hivebus/WO-259)
- Remote addresses that `answer` reports and `ask` quotes no longer carry their
  user part or query, so `git@host:org/repo` now reads `host:org/repo`, and a
  password or token kept in an address is not sent on. An `@` in a path is part
  of the path; write a local path whose first part holds `@` with `./` in front. Where a user part cannot be told from the rest, the address is
  reported as `(unreadable address)` and matches none, as is an `http`, `https`,
  `ssh`, `file` or `git` address that holds `?` or `#` (hivebus/WO-478,
  hivebus/WO-520)
- A read that is blocked by messages with unusable names says `more_waiting`
  too (hivebus/WO-492)
- What an earlier version stored about a recipient's session no longer hides a
  message sent now or makes the reply too large to read, and `left_out` counts
  only messages the session may read (hivebus/WO-530)
- `listen` and `ask` sleep no longer than what is left of `--timeout`, and
  ending the command ends the sleep (hivebus/WO-538)
- With login off, the server now refuses requests that a browser marks as coming
  from a page, any page, requests that
  name another host, and connections that do not come from this machine, before
  it reads them; programs on this machine work as before. A client on another
  computer that used such a server by its network address now needs an SSH port
  forward or login. A server in a container that listens on 0.0.0.0 and is
  published to the host's 127.0.0.1 sees the container network's address: turn
  login on there (hivebus/WO-477)
- No client follows a redirect: `say`, `inbox`, `listen`, `ask`, `answer`,
  `watch` and the workledger bridge give an error that
  names where the server pointed, and send nothing there; a running `answer`
  logs it and keeps trying. If your server is reached through a redirect,
  from http to https for example, give the final address (hivebus/WO-482)
- Text from others is shown, never acted on by your terminal: an error is one
  line with control and invisible characters escaped, `answer` writes one log
  line per message and quotes values that hold spaces or marks, and printed JSON
  escapes those characters too. Decoded values are unchanged (hivebus/WO-485)
- What `serve` creates, database, its side files and artifacts, is for your user
  alone, except that side files take the mode of a database that others may
  write. At start, once the database has opened, the database and its side files
  that are yours and that others could read are made private. Beside a linked
  database the side files are those of the file it points to; a side file that is
  a link, and a file others may write, are left as they are, with a warning for
  the latter. Artifact folders are never changed at start: one that others can
  use is named, with the command that closes it. On Windows the access rules of the folder apply. `--db` takes the path of a file: a `file:` address, a name with `?`
  or `:memory:` is refused, so give the plain
  path (`--db ~/.hivebus/bus.db`, not `--db file:...`). The guides keep the
  database in your home folder, not in `/tmp` (hivebus/WO-487, hivebus/WO-522)
- Every message `inbox` and `listen` print says `"sender_verified": false`: a
  sender's name is what it calls itself, with login on too. The guides say so, and
  that a message is never permission (hivebus/WO-491)
- One read of the inbox prints at most 24 KiB. A message too large for that is
  shown cut, with `body_cut` and `body_bytes`. The output says
  `"more_waiting": true` when more may wait. With `--ack`,
  only the messages written out are marked read, all of it within one time
  limit; if the closing part of the output then cannot be written, they stay
  marked. The server refuses a message body over 64 KiB, and a name or ID of a
  session, a message or a channel over 256 bytes; `ask` and `answer` of earlier
  versions pass, unless given a question type or a session ID over those
  limits (hivebus/WO-492, hivebus/WO-521)
- The SSH and boardroom guides say who can reach a forwarded port, and to use
  only machines that nobody else uses (hivebus/WO-495, hivebus/WO-521)
- Registering a session, sending a message and creating a channel take only names
  that start with a letter or digit and hold only letters, digits and
  `. _ - / : @`; a name with a space, a quote or an accented letter is refused
  there from now on. A stored message from a sender with such a name is shown
  with the name left empty and a line saying so. `inbox` and `listen` leave out
  one whose target or channel carries such a name and count it in `left_out`;
  with an older server such messages can hold up newer ones until they expire,
  so update the server (hivebus/WO-516)
- `say` prints the names, the session and the message ID it sent; of what a
  server sends back it prints only the recipient's `target_agent_id`, when that
  is a name it would accept. `inbox` and `listen` print no time or state that is
  longer than any real one (hivebus/WO-516)
- A reader of a message is no longer given its sender's session ID, and `inbox`
  and `listen` print none. A sender is no longer given a session ID as the
  recipient's agent ID, and `ask` registers its name as its agent ID. Which
  session took a message is told only to that session, so `delivered_session_id`
  and `target_session_id` are left out of what others read. `say`, `inbox` and
  `listen` fail when your session is under another name; a read that does not
  join checks this with `--expect-participant`. They register only when the
  server has no such session or the session is yours to renew: after any other
  failed read nothing is written, and a running `answer` keeps its key and roles.
  A session ID that holds `/` works (hivebus/WO-519)
- One reply to a read of the inbox holds at most 16 MiB of messages, oldest
  first, then `more_waiting`, and no longer carries a message's channel or
  delivery history, or the session's capabilities and roles. A waiting message
  too large for one reply, which only one stored by an earlier version can be,
  or with a name over 256 bytes, is not shown: `inbox` and `listen` count it in
  `left_out`, and it expires like any other. A channel's ID, display name and
  list entries are limited to 256 bytes, its description to 4 KiB and each list
  to 1024 entries; more is refused. `ask` can report `no_answer` while large
  messages stored before the upgrade wait for the asker: run `inbox --ack` under
  the asker's name until it no longer says `more_waiting`. Each run can clear
  just one such message, shown cut, and marks it read (hivebus/WO-530)

## [0.3.6] - 2026-12-26

### Fixed

- Two uploads of one artifact ID at the same moment could both be recorded and
  leave the thread unreadable. Only one is recorded now and the others get 409.
  This holds only when every server using the same database runs 0.3.6.
  A thread already damaged this way is not repaired by the upgrade. A sender
  whose reply was lost should know that 409 on the retry can mean the first
  upload succeeded (hivebus/WO-455)
- First registrations that arrive together are no longer refused with
  `duplicate column name` (hivebus/WO-434)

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
- Typed NeuroRouter agent-run lifecycle envelopes (`nr.run.*`) — hivebus as receipts substrate for governed runs. (hivebus/WO-47)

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
