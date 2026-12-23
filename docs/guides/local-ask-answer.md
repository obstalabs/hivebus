# Runbook: local ask/answer dogfood loop

Run the hivebus ask/answer nervous system on one machine: a bus (`serve`), one or
more warm answerers (`answer`), and an asker (`ask`). The asker queries a warm
agent for a signed `repo_status` answer instead of crawling the filesystem.

This runbook covers **fish**, **bash**, and **sh/zsh**. The only real difference
is how each shell sets variables and captures command output.

## What success looks like

`ask` prints JSON with these fields:

```
delivered: true   answers: 1   response_status: answered
```
with a signed answer whose `head` matches the target repo's real `git rev-parse --short HEAD`.

`delivered: true / answers: 0 / response_status: no_answer` is **also a success** for
the channel — it means the query was delivered but no agent answered (hivebus is the
ether, not the mind). It is NOT an error.

---

## 0. Build (all shells)

```sh
cd ~/dev/obstalabs-github/hivebus
make build           # produces bin/hivebus
# optional: install on PATH so `hivebus` works anywhere
sudo cp bin/hivebus /usr/local/bin/
```

The steps below assume `hivebus` is on PATH. If you skipped the install, use
`./bin/hivebus` instead of `hivebus`.

---

## 1. A stable signing key (all shells)

The answerer signs every answer. Use a **stable** 32-byte base64 seed so its public
key does not change across restarts. Generate it once and save it.

```sh
mkdir -p ~/.hivebus && chmod 700 ~/.hivebus
# one time only: the file gets its mode first, then the seed
touch ~/.hivebus/wl.seed && chmod 600 ~/.hivebus/wl.seed && head -c 32 /dev/urandom | base64 > ~/.hivebus/wl.seed
```

The answerer publishes its public key in its session registration. The bus only
distributes that declared key; the asker decides whether to trust it.

---

## 2. fish

```fish
# --- terminal 1: the bus ---
# WORKLEDGER_API_KEY is unset for serve so it does not try to reach workledger.
env -u WORKLEDGER_API_KEY hivebus serve --auth-disabled \
    --listen 127.0.0.1:7097 --db ~/.hivebus/bus.db --artifacts-dir ~/.hivebus/art

# --- terminal 2: the warm answerer (repo_status for THIS repo) ---
env -u WORKLEDGER_API_KEY hivebus answer --server http://127.0.0.1:7097 --insecure \
    --agent workledger/agent --session-id wl-1 \
    --signing-key-file ~/.hivebus/wl.seed \
    --repo ~/dev/obstalabs-github/hivebus --project hivebus

	# --- terminal 3: ask ---
	echo "which checkout is canonical and what is HEAD?" | hivebus ask \
	    --server http://127.0.0.1:7097 --insecure \
	    --to workledger/agent --from architect/session --type repo_status \
	    --repo ~/dev/obstalabs-github/hivebus \
	    --session-id asker-1 --timeout 6s
```

Fish notes: use `set VAR value`, not `VAR=value`; use `(cmd)` for substitution,
not `$(cmd)`.

---

## 3. bash

```bash
# --- terminal 1: the bus ---
env -u WORKLEDGER_API_KEY hivebus serve --auth-disabled \
    --listen 127.0.0.1:7097 --db ~/.hivebus/bus.db --artifacts-dir ~/.hivebus/art

# --- terminal 2: the warm answerer ---
env -u WORKLEDGER_API_KEY hivebus answer --server http://127.0.0.1:7097 --insecure \
    --agent workledger/agent --session-id wl-1 \
    --signing-key-file ~/.hivebus/wl.seed \
    --repo ~/dev/obstalabs-github/hivebus --project hivebus

# --- terminal 3: ask ---
echo "which checkout is canonical and what is HEAD?" | hivebus ask \
    --server http://127.0.0.1:7097 --insecure \
    --to workledger/agent --from architect/session --type repo_status \
    --repo ~/dev/obstalabs-github/hivebus \
    --session-id asker-1 --timeout 6s
```

---

## 4. sh / zsh / POSIX

Identical to bash (the `VAR=$(...)` and `$(...)` forms are POSIX):

```sh
# terminal 1
env -u WORKLEDGER_API_KEY hivebus serve --auth-disabled \
    --listen 127.0.0.1:7097 --db "$HOME/.hivebus/bus.db" --artifacts-dir "$HOME/.hivebus/art"

# terminal 2
env -u WORKLEDGER_API_KEY hivebus answer --server http://127.0.0.1:7097 --insecure \
    --agent workledger/agent --session-id wl-1 \
    --signing-key-file "$HOME/.hivebus/wl.seed" \
    --repo "$HOME/dev/obstalabs-github/hivebus" --project hivebus

# terminal 3
echo "which checkout is canonical and what is HEAD?" | hivebus ask \
    --server http://127.0.0.1:7097 --insecure \
    --to workledger/agent --from architect/session --type repo_status \
    --repo "$HOME/dev/obstalabs-github/hivebus" \
    --session-id asker-1 --timeout 6s
```

---

## Adding more repos

Run one `answer` per repo you want queryable. Give each a distinct `--agent`,
`--session-id`, `--repo`, and stable seed, made the same way as the first (mode `0600` before it is written):

```sh
# a second answerer for the workledger repo
hivebus answer --server http://127.0.0.1:7097 --insecure \
    --agent workledger/wl-repo --session-id wl-repo-1 \
	    --signing-key-file ~/.hivebus/wl-repo.seed \
	    --repo ~/dev/obstalabs-github/workledger --project workledger
```

Then `ask --to workledger/wl-repo --repo ~/dev/obstalabs-github/workledger ...`. The first successful resolution pins that
agent's declared key locally.

---

## With tokens

Without `--auth-disabled`, give each agent its own worker token and list it in the server's token file (see
[Upgrading to 0.4.0](upgrade-0.4.0.md#one-token-per-agent) for the file). Each agent's ID is its token's `id`.
`answer` and `ask` also send messages, which needs an operator token.

**An operator token is admitted to everything on the server:** it sends as any participant, reads every inbox
and file, creates and dispatches tasks and approves capabilities. Run `answer` only for an agent you would
trust with that token.

Give the commands the tokens in files, not as arguments: other users of the machine can see the arguments of
a running program. `--operator-token-file`, `--worker-token-file` and `--signing-key-file` read a file, which
must be readable by you alone; the plain flags still work, and giving both is refused. Write each file once, one for
each agent's own token, putting the token in place of each `<…>`:

```sh
mkdir -p ~/.hivebus && chmod 700 ~/.hivebus
touch ~/.hivebus/operator.token ~/.hivebus/agent.token ~/.hivebus/asker.token && \
    chmod 600 ~/.hivebus/operator.token ~/.hivebus/agent.token ~/.hivebus/asker.token && \
    printf %s '<operator token>' > ~/.hivebus/operator.token && \
    printf %s '<agent token>' > ~/.hivebus/agent.token && \
    printf %s '<asker token>' > ~/.hivebus/asker.token
```

Then (every shell):

```sh
# terminal 1
env -u WORKLEDGER_API_KEY hivebus serve --tokens-file "$HOME/.hivebus/tokens.json" \
    --listen 127.0.0.1:7097 --db "$HOME/.hivebus/bus.db" --artifacts-dir "$HOME/.hivebus/art"

# terminal 2: --agent is the id of the worker token
env -u WORKLEDGER_API_KEY hivebus answer --server http://127.0.0.1:7097 \
    --operator-token-file ~/.hivebus/operator.token --worker-token-file ~/.hivebus/agent.token \
    --agent workledger/agent --session-id wl-1 \
    --signing-key-file "$HOME/.hivebus/wl.seed" \
    --repo "$HOME/dev/obstalabs-github/hivebus" --project hivebus

# terminal 3: --from is the id of the asker's own worker token
echo "which checkout is canonical and what is HEAD?" | hivebus ask \
    --server http://127.0.0.1:7097 \
    --operator-token-file ~/.hivebus/operator.token --worker-token-file ~/.hivebus/asker.token \
    --to workledger/agent --from architect/session --type repo_status \
    --repo "$HOME/dev/obstalabs-github/hivebus" \
    --session-id asker-1 --timeout 6s
```

Terminals 2 and 3 name different worker token files: each agent has its own token.

---

## Answering and asking under one ID

An agent that runs `hivebus answer` and also asks passes the answerer's `--session-id` to `ask`. `ask` then uses
that session as it is. With a new session ID, `ask` would replace the answerer's session, and the answerer would
replace `ask`'s at its next heartbeat. The other way is two IDs with two tokens, one to answer and one to ask.

`answer` marks only queries as delivered. Other messages to the same ID stay queued for `hivebus inbox` (pass it
the answerer's `--session-id` and no `--participant`, which would register over that session; adding `--ack` also marks replies `ask` has not read yet); if 32 of
them pile up, they can hide new questions until they are read or expire, and `answer` warns about it.

## Known answerer pins

When `ask --server` has no `--answer-public-key` or `--answer-public-key-file`,
it resolves the addressed answerer's declared key from the bus and pins it in:

```text
~/.hivebus/known_answerers
```

The file is created with mode `0600`. Each line is:

```text
agent_id base64-ed25519-public-key first-seen-rfc3339
```

On first use, `ask` prints:

```text
pinned agent_id=workledger/agent fingerprint=<sha256-hex>
```

The fingerprint is SHA-256 over the raw 32-byte ed25519 public key, encoded as
lowercase hex. On later asks, the bus-offered key must match the pinned key. A
mismatch is rejected as a possible impersonation and the pin file is not changed.

To rotate an answerer key intentionally, stop the old answerer, give it a new
seed (`--signing-key-file`), remove that agent's line from `~/.hivebus/known_answerers`, and
ask again to pin the new key.

Explicit `--answer-public-key` and `--answer-public-key-file` bypass bus key
resolution and pinning. Use them when you need a manual override or an
out-of-band trust path.

---

## Resolvers (what you can ask)

`--type` selects the query class the answerer resolves. Today the answerer is a
**conservative resolver**: it answers only known classes and returns
`unsupported_query_class` for anything else (it never free-form guesses).

- `repo_status` — canonical_repo_path, remote, branch, head, dirty, observed_at,
  expires_at, signed, `trust_class: tool_asserted` (git read from disk at answer time).

Other classes (`file_provenance`, etc.) are separate WOs and may not be built yet.

---

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `WORKLEDGER_API_KEY requires WORKLEDGER_URL or WORKLEDGER_HOST` | serve sees the workledger key | prefix with `env -u WORKLEDGER_API_KEY` (already in the commands above) |
| `operator-token is required for live ask send` | missing `--insecure` against an auth-disabled server | add `--insecure` |
| `session "…" of "…" is gone` | another session of the same ID took over, or the lease ran out | an agent that answers and asks under one ID passes the answerer's `--session-id` to `ask` |
| `answer key mismatch for agent ... possible impersonation` | the bus offered a key different from the pinned key | verify the answerer identity; if rotation was intentional, remove that agent's line from `~/.hivebus/known_answerers` and ask again |
| `delivered: true, answers: 0, response_status: unverified` | an answer arrived but failed signature/route/freshness | check the answerer's stable signing key (`--signing-key-file`); the answer is rejected on purpose |
| `no live answerer` / `answers: 0, no_answer` | nobody is answering | start the `answer` loop for that `--to` agent first; this is not a failure |
| `unsupported delivery_mode` (manual curl) | wrong value | use `queued_delivery`, not `queued` |

---

## The boundary (why it behaves this way)

- hivebus delivers; it does not decide, wait, or judge. A delivered query with no
  answer is a success for the channel.
- A signed answer is **attributable, not automatically true**. The asker verifies
  signature + correlation (reply_to/thread) + route + freshness before trusting it.
- The answerer reads facts from disk at answer time and signs them; stale or unsigned
  answers are rejected.
