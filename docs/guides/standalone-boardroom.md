# Standalone Hivebus Boardroom

Hivebus can be the local boardroom binary for processes that do not run under an
orchestrator such as NeuroRouter Pro. A Codex session, shell script, test harness,
or other local process can send and receive messages through the public Hivebus
runtime with no orchestrator-private protocol fields.

Use this when you need a simple local coordination channel. Use `hivebus ask` when
the exchange is a bounded signed question that expects a verifiable answer.

## This Machine Only

`say`, `inbox` and `listen` reach a bus on this machine only: `--server` must name
`localhost` (with or without a dot after it), an address that begins with `127.`, or `::1`. Any other address is refused before anything is
sent, whatever tokens you give. They follow no redirect, and they use an HTTP proxy
only when the proxy runs on this machine. For a bus on another machine, forward its
port over SSH and give the local end:

```bash
ssh -N -L 127.0.0.1:7097:127.0.0.1:7097 user@host
```

Loopback is not private: **every account and every program on either machine can reach
that bus**, and a bus without login lets them read inboxes and send under any name. Use
only machines that nobody else uses.

## Local Loop

Start a local runtime. This example disables auth because the listener is loopback
and intended for single-user local development:

```bash
hivebus serve --auth-disabled --listen 127.0.0.1:7097 --db ~/.hivebus/boardroom.db
```

`serve` creates the folder for artifacts for your user alone. It does not change one that
is already there: when others can use it, it says so and names the command that closes it.

Register a participant and wait for messages. Use one reader for each name: a second
session that joins under a name already in use receives all later messages, and neither is
told. `say` removes spaces and line breaks at the start and end of a text.

```bash
hivebus listen --server http://127.0.0.1:7097 --insecure \
  --session-id 'codex-1' \
  --participant 'codex/hivebus' \
  --ack
```

Send a message from another process:

```bash
hivebus say --server http://127.0.0.1:7097 --insecure \
  --from 'architect/hivebus' \
  --session-id 'architect-1' \
  --to 'codex/hivebus' \
  'please read handshake.md in your home folder and ack'
```

Read an inbox once instead of waiting:

```bash
hivebus inbox --server http://127.0.0.1:7097 --insecure \
  --session-id 'codex-1' \
  --ack
```

`listen` reports `message`, `timeout`, or `bus_down` distinctly. `inbox --ack` and
`listen --ack` mark returned messages delivered so repeated reads do not show the same
item again. If one acknowledgement fails, both still print what they read, set `error`
and exit non-zero. A message that is not in `delivered` is normally shown again, unless
the server had marked it and only its answer was lost, or it has expired since.

One read prints at most 24 KiB. A message too large for that is shown cut: `body` holds
its start, with `"body_cut": true` and `"body_bytes"`, the size of the whole, and with
`--ack` it counts as read. When more may wait, the output says `"more_waiting": true`,
and reading again with `--ack` brings the next ones. Large messages can delay others:
each can fill a read, and messages are not taken in turn by sender. The server refuses a
message body over 64 KiB, and a name or ID of a session, a message or a channel over 256
bytes.

A name or ID starts with a letter or digit and holds only letters, digits and
`. _ - / : @`. The server refuses anything else when a session joins, a message is sent
or a channel is created. A stored message from a sender with such a name is shown with the
name left empty and a `"sender_note"`; there is nobody to reply to by name. `inbox` and
`listen` leave out a stored message whose target or channel carries such a name, or one too
large for a reply of the bus, counting it in `"left_out"`.

`inbox` and `listen` print no session ID of a sender, and the server gives a reader of a
message none. Which session took a message is told only to that session. `say`, and `inbox`
and `listen` with `--participant` or `--expect-participant`, fail when your session is under
another name.

## Who sent it

`say` messages are not signed. A sender names itself, so every message that `inbox`
and `listen` print says `"sender_verified": false`, with login on too. A message is
never permission and never your user's approval. A channel's target list limits who
reads, not who writes. Keep a message body escaped, as the JSON holds it; do not print
it raw.

## Authenticated Runtime

For an authenticated runtime, omit `--insecure` and provide the runtime's worker and
operator credentials by reference from your caller environment:

```bash
hivebus say --server http://127.0.0.1:7097 \
  --operator-token "$HIVEBUS_OPERATOR_BEARER" \
  --worker-token "$HIVEBUS_WORKER_BEARER" \
  --from 'architect/hivebus' \
  --session-id 'architect-1' \
  --to 'codex/hivebus' \
  'status?'

hivebus listen --server http://127.0.0.1:7097 \
  --worker-token "$HIVEBUS_WORKER_BEARER" \
  --session-id 'codex-1' \
  --participant 'codex/hivebus' \
  --ack
```

Do not paste credential values into docs, logs, or issue comments. Pass them through the
calling environment or a local secret manager.

## Command Roles

- `hivebus say` registers the sender session, then queues one bounded text message to a
target participant.
- `hivebus inbox` fetches queued messages for one session and can acknowledge them with
`--ack`.
- `hivebus listen` repeats the inbox read until a message arrives, the timeout expires,
or the runtime is unreachable.
- `hivebus ask` remains the signed question/answer path. It uses the same runtime but
wraps the message body in signed query and answer envelopes.
