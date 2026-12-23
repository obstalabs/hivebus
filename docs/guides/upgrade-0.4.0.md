# Upgrading to 0.4.0

0.4.0 makes the server's token file say who each worker is and what it may do. A setup where several agents
share one worker token, or where workers use signed keys, stops working until you give each agent its own
token.

## Before you upgrade

1. Stop every server that uses the database. Run one server per database.
2. Write the token file (below). The server can be given it before the first 0.4.0 start.
3. Check that the disk holding the database has room for a second copy of it.

## The first start

On a database written by an older version the server first writes a copy beside it, named
`<database>.before-0.4.0` (with a number if that name is taken), and prints the path and a report. Then, in one
transaction:

| What | What happens | What you do |
|---|---|---|
| Active leases | expired | the task can be claimed again; work in progress is handed out again |
| Agent sessions | replaced | agents register again |
| Capability approvals | lowered to unapproved | approve them again, or grant them in the token file |
| Queued messages | expired | send again what still matters |
| Unanswered clarification questions | closed by an event the server writes | the next holder of the task asks again |

The report also lists messages and tasks addressed to a name that 0.4.0 no longer accepts.

A database that ran with `--auth-disabled` is reset the same way when it is first served with auth on.

If the reset fails, the server does not start, the database is unchanged and the copy made for that start is
removed; the database is as it was, so the previous version runs on it as before. If saving the reset itself
fails, the outcome is not certain, so the copy is kept and named.

## Going back

Stop the server and run the previous version on the copy, with the same `--artifacts-dir` as before (or from the
same directory, if you do not pass one):

```bash
hivebus serve --db /path/to/hivebus.db.before-0.4.0 --tokens-file /path/to/old-tokens.json
```

Keep your old token file for this. The copy holds everything the database held. It is readable only by the
account that ran the upgrade (mode `0600`), whatever the database's own mode was; if the previous version runs
as another account, give the copy to that account first. Delete it once you trust the upgrade; no later start
removes it. A database that was upgraded, then written by
an older version, is not reset again.

## One token per agent

Make a token, and put its hash in the token file:

```bash
TOKEN="$(openssl rand -hex 32)"
printf %s "$TOKEN" | shasum -a 256 | cut -d' ' -f1
```

On Linux use `sha256sum` in place of `shasum -a 256`. Give the token to the agent in a file only the agent's
account can read, or through a secret manager; only the hash goes in the file.

```json
[
  {"id": "operator", "key_hash": "<hash of the operator token>", "role": "operator"},
  {"id": "architect/hivebus", "key_hash": "<hash>", "role": "worker",
   "handles": [{"handle": "architect", "repository": "hivebus"}],
   "channel_roles": ["reviewers"],
   "capabilities": ["incident.diagnose"]},
  {"id": "codex/hivebus", "key_hash": "<hash>", "role": "worker"}
]
```

```bash
hivebus serve --listen 127.0.0.1:7081 --db /path/to/hivebus.db --tokens-file tokens.json
```

| Field | Meaning |
|---|---|
| `id` | the agent's participant ID and worker ID; every request from this token must use it |
| `key_hash` | SHA-256 of the token, in hex |
| `role` | `operator` or `worker` |
| `handles` | stable names a sender can address; `repository` is optional |
| `channel_roles` | roles that admit this worker to restricted channels |
| `capabilities` | what this worker may be given tasks for |

The server does not start on an unknown field, a repeated `key_hash`, one `id` with two roles or with two
different sets of grants, or one handle in one repository on two IDs. Two keys for one `id` with the same
grants are allowed, for rotation. `HIVEBUS_TOKENS_JSON` takes the same list in place of the file.

## What changes for workers

- **Own name only.** A worker token registers, heartbeats, reads its inbox, polls and claims only as its own
  `id`; another name is answered `403`. A session, message, lease or file that is another participant's is
  answered `404`, like one that does not exist.
- **Names.** IDs hold ASCII letters, digits and `.` `_` `:` `@` `/` `-`, start with a letter or digit and are
  at most 128 characters. Session IDs are the same without `/`. A value outside this form is refused.
- **Sessions.** A heartbeat keeps a session and no longer creates one; after a `404`, register again.
  Registering a session replaces every earlier session of that participant.
- **Handles**, new in this release, come from the token file. What a session registers as its handle routes
  nothing. A send by handle reaches the ID that holds it, online or not.
- **Channels and capabilities** are granted by the token file, or for capabilities by an operator's approval.
  What a session states is ignored. An existing worker gets no capability work until it is granted or approved.
- **Tasks** go to a worker only if every selector admits it: `recipient`, `to` and `capability`. A task that
  names a worker and a capability needs both. A task with no selector is offered to nobody, and can no longer
  be claimed directly either.
- **Results.** What a worker submits is stored with `trace.verified` false and no promotion status, so recovery
  takes no rejected or superseded facts from it. A clarification payload with unknown, repeated or null
  fields, or text that is not valid Unicode, is answered `400`.
- **Questions.** A clarification request needs a `question`, a `round` of 1 or more and a deadline in the
  future. An open question holds up its own task only, not the other tasks of the thread.
- **Payloads.** A claim, partial or final result whose payload gives a field twice or is not valid Unicode is
  answered `400`; so is a final result that writes `status`, `summary` or `tools_used` under another case or
  type. Other fields are yours.
- **Files.** A worker adds files only to the task it holds a lease on. It reads that task's files, the
  operator's, and those the task names. Files stay with their task: whoever holds its lease next reads what
  earlier holders added. Files uploaded before 0.4.0 stay readable to a worker only if they
  were attached when the thread was created; operators read them all.

For dispatched work: make each task's `to` the worker's `id`, add `capabilities` to each worker that is chosen
by capability, and give every task you post to intake a selector.

An operator can approve again only a capability the server has recorded from that worker's completed tasks.
List them, then approve by ID; grant any other in the token file.

```bash
# the operator token from its file (mode 0600), not as an argument
auth() { printf 'Authorization: Bearer %s' "$(cat ~/.hivebus/operator.token)"; }

auth | curl -H @- http://127.0.0.1:7081/v0/workers/codex%2Fhivebus/capabilities

auth | curl -X POST -H @- -d '{"approved_by": "operator"}' \
  "http://127.0.0.1:7081/v0/workers/codex%2Fhivebus/capabilities/$CAPABILITY_ID/approve"
```

## Signed keys

Signed worker keys are refused, and the reply says to use the token file. Signed operator keys work as before,
and may be used beside a token file. Know their limits: a signed operator key names no server and no purpose,
can be used again until it expires, and cannot be revoked on its own.

## Running without authentication

`hivebus serve --auth-disabled` now listens only on a loopback address. To reach such a server from another
machine, use an SSH tunnel.

## `ask`, `answer` and the boardroom commands

Pass the token's `id` as `--from`, `--agent` or `--participant`. `ask` registers its session under `--from`,
and `answer` registers again when its session is gone.

These commands also read `--operator-token-file`, `--worker-token-file` and, for `answer`, `--signing-key-file`,
and `watch` reads `--token-file`: a file only you can read, so that the value is not among the program's arguments,
which other users of the machine can see.

`ask`, `answer` and `say` send messages, and sending needs an operator token. **An operator token is admitted
to everything on the server:** it sends as any participant, reads every inbox and file, creates and dispatches
tasks and approves capabilities. So run `answer` only for an agent you would trust with that token. A way for
a worker to reply with its own token is not part of 0.4.0.

## Embedding

`embed.LocalConfig` takes `TokensFile` beside `APIVerifyKey`, and `Log` for the upgrade report (standard error
if unset). `embed.ServeLocal` upgrades the database the same way before it listens.

## For consumers of the wire contract

The protocol version goes from 0.2.0 to 0.4.0, and the `conformance` package, with `conformance.Version`, is
new. No field is removed or retyped. The watch stream has a new event kind, `clarification.closed`, with the
field `clarification_closed`, and thread snapshots have `closed_clarifications`.

The `conformance` package asks a consumer to refuse a peer whose version is more than one minor away from its
own. A client that checks this and is built for 0.2.0 will refuse a 0.4.0 server: update it with the server.
