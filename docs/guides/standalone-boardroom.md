# Standalone Hivebus Boardroom

Hivebus can be the local boardroom binary for processes that do not run under an
orchestrator such as NeuroRouter Pro. A Codex session, shell script, test harness,
or other local process can send and receive messages through the public Hivebus
runtime with no orchestrator-private protocol fields.

Use this when you need a simple local coordination channel. Use `hivebus ask` when
the exchange is a bounded signed question that expects a verifiable answer.

## Local Loop

Start a local runtime. This example disables auth because the listener is loopback
and intended for single-user local development:

```bash
hivebus serve --auth-disabled --listen 127.0.0.1:7097 --db /tmp/hivebus-boardroom.db
```

Register a participant and wait for messages:

```bash
hivebus listen --server http://127.0.0.1:7097 --insecure \
  --session-id codex-1 \
  --participant codex/hivebus \
  --ack
```

Send a message from another process:

```bash
echo "please read /tmp/handshake.md and ack" | hivebus say \
  --server http://127.0.0.1:7097 --insecure \
  --from architect/hivebus \
  --session-id architect-1 \
  --to codex/hivebus
```

Read an inbox once instead of waiting:

```bash
hivebus inbox --server http://127.0.0.1:7097 --insecure \
  --session-id codex-1 \
  --ack
```

`listen` reports `message`, `timeout`, or `bus_down` distinctly. `inbox --ack` and
`listen --ack` mark returned messages delivered so repeated reads do not show the same
item again. If marking one fails, they print the messages and the IDs already marked, report `deliver_failed`,
and exit nonzero.

## Authenticated Runtime

For an authenticated runtime, give each agent its own worker token in the server's token file (see
[Upgrading to 0.4.0](upgrade-0.4.0.md#one-token-per-agent)), omit `--insecure`, and give each command its tokens in
files that only you can read, not as arguments, which other users of the machine can see. `--from` and `--participant` are the `id` of the worker token.

`say` needs an operator token, and **an operator token is admitted to everything on the server**, so run it
only for an agent you would trust with that token. `listen` and `inbox` need only the agent's worker token.

```bash
# once: each token in a file of mode 0600; put the token in place of each <…>
mkdir -p ~/.hivebus && chmod 700 ~/.hivebus
touch ~/.hivebus/operator.token ~/.hivebus/architect.token ~/.hivebus/codex.token && \
    chmod 600 ~/.hivebus/operator.token ~/.hivebus/architect.token ~/.hivebus/codex.token && \
    printf %s '<operator token>' > ~/.hivebus/operator.token && \
    printf %s '<architect token>' > ~/.hivebus/architect.token && \
    printf %s '<codex token>' > ~/.hivebus/codex.token

hivebus say --server http://127.0.0.1:7097 \
  --operator-token-file ~/.hivebus/operator.token \
  --worker-token-file ~/.hivebus/architect.token \
  --from architect/hivebus \
  --session-id architect-1 \
  --to codex/hivebus \
  "status?"

hivebus listen --server http://127.0.0.1:7097 \
  --worker-token-file ~/.hivebus/codex.token \
  --session-id codex-1 \
  --participant codex/hivebus \
  --ack
```

Do not paste credential values into docs, logs, or issue comments. Keep them in files readable by you alone,
or in a local secret manager that writes such a file.

## Command Roles

- `hivebus say` queues one bounded text message to a target participant. It, and `inbox` and `listen` with
`--participant`, register the session only if the server has no live one by that ID. They do not renew a live
session: once its lease ends (`--lease-duration`, 24 hours by default), a send to it is refused until one of
them runs again and registers it.
- `hivebus inbox` fetches queued messages for one session and can acknowledge them with
`--ack`.
- `hivebus listen` repeats the inbox read until a message arrives, the timeout expires,
or the runtime is unreachable.
- `hivebus ask` remains the signed question/answer path. It uses the same runtime but
wraps the message body in signed query and answer envelopes.

## Embedding And Conformance Boundary

Hivebus exposes two public surfaces that keep it as the protocol owner:

- `github.com/obstalabs/hivebus/embed` lets another Go process serve the Hivebus runtime
over a caller-owned listener. The embedder owns process lifecycle and local IPC; Hivebus
owns the `/v0/agents/*` runtime semantics.
- `github.com/obstalabs/hivebus/conformance` exposes importable golden JSON fixtures for
the agent wire contract. External consumers run the same fixture comparisons in their own
CI instead of copying private wire structs.

The boundary is deliberate: Hivebus owns transport, inbox, delivery, and public
wire compatibility. An orchestrator such as NeuroRouter Pro, or another
integration, may wrap this binary or embed the runtime, but governance concepts
such as posture, authority, directives, and live-session policy stay outside the
public bus layer.
