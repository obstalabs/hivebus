# Runbook: local ask/answer dogfood loop

Run the hivebus ask/answer nervous system on one machine: a bus (`serve`), one or
more warm answerers (`answer`), and an asker (`ask`). The asker queries a warm
agent for a signed `repo_status` answer instead of crawling the filesystem.

This runbook covers **fish**, **bash**, and **sh/zsh**. The only real difference
is how each shell sets variables and captures command output.

## What success looks like

```
delivered: true   answers: 1   response_status: answered
```
with a signed answer whose `head` matches the target repo's real `git rev-parse --short HEAD`.

`delivered: true / answers: 0 / response_status: no_answer` is **also a success** for
the channel — it means the query was delivered but no answer reached `ask` in time (hivebus is the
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
sh -c 'umask 077; mkdir -p ~/.hivebus; head -c 32 /dev/urandom | base64 > ~/.hivebus/wl.seed'     # one time only
```

The answerer publishes its public key in its session registration. The bus only
distributes that declared key; the asker decides whether to trust it.

---

## 2. fish

```fish
# --- terminal 1: the bus ---
hivebus serve --auth-disabled \
    --listen 127.0.0.1:7097 --db ~/.hivebus/bus.db --artifacts-dir ~/.hivebus/art

# --- terminal 2: the warm answerer (repo_status for THIS repo) ---
hivebus answer --server http://127.0.0.1:7097 --insecure \
    --agent workledger/agent --session-id wl-1 \
    --signing-key (cat ~/.hivebus/wl.seed) \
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
hivebus serve --auth-disabled \
    --listen 127.0.0.1:7097 --db ~/.hivebus/bus.db --artifacts-dir ~/.hivebus/art

# --- terminal 2: the warm answerer ---
hivebus answer --server http://127.0.0.1:7097 --insecure \
    --agent workledger/agent --session-id wl-1 \
    --signing-key "$(cat ~/.hivebus/wl.seed)" \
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
hivebus serve --auth-disabled \
    --listen 127.0.0.1:7097 --db "$HOME/.hivebus/bus.db" --artifacts-dir "$HOME/.hivebus/art"

# terminal 2
hivebus answer --server http://127.0.0.1:7097 --insecure \
    --agent workledger/agent --session-id wl-1 \
    --signing-key "$(cat "$HOME/.hivebus/wl.seed")" \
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
`--session-id`, `--repo`, and stable seed:

```sh
# its own stable seed, one time only
sh -c 'umask 077; head -c 32 /dev/urandom | base64 > ~/.hivebus/wl-repo.seed'
```

```sh
# a second answerer for the workledger repo
hivebus answer --server http://127.0.0.1:7097 --insecure \
    --agent workledger/wl-repo --session-id wl-repo-1 \
	    --signing-key "$(cat ~/.hivebus/wl-repo.seed)" \
	    --repo ~/dev/obstalabs-github/workledger --project workledger
```

Then `ask --to workledger/wl-repo ...`. The first successful resolution pins that
agent's declared key locally.

---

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

To rotate an answerer key intentionally, stop the old answerer, update its
`--signing-key`, remove that agent's line from `~/.hivebus/known_answerers`, and
ask again to pin the new key.

Explicit `--answer-public-key` and `--answer-public-key-file` bypass bus key
resolution and pinning. Use them when you need a manual override or an
out-of-band trust path.

---

## Resolvers (what you can ask)

`--type` selects the query class the answerer resolves. Today the answerer is a
**conservative resolver**: it answers only known classes and returns
`unsupported_query_class` for anything else (it never free-form guesses).

- `repo_status` — canonical_repo_path, remote, branch, head, worktree role, observed_at,
  expires_at, signed, `trust_class: tool_asserted` (git read from disk at answer time).

Other classes (`file_provenance`, etc.) are separate WOs and may not be built yet.

### Give the answerer its own name

A running `answer` takes every message sent to its name, plain text from `say` included, and
marks it read without showing it. Do not use that name for `inbox` or `listen`.

### What it does not tell

A status answer does not say whether a repository has uncommitted changes. To know, ask the
agent that works there, or run `git status` there. The answer is signed as `repo_identity`.
`ask` of version 0.3.6 or earlier reports it as unverified, so upgrade both sides. An answerer
of an earlier version still states `dirty`; `ask` prints `"not stated"` in its place and sets
`dirty_not_stated`.

`answer` reads the commit, branch, remote and git directory from the repository itself, with
the file-system monitor, hooks and every transport off, and writes nothing into it. A remote
that is a local path written `name@dir/path` is reported without `name@`, as a user part is;
write `./` before such a path. git 2.22 or newer is needed.

`answer` limits git's time and what it reads from git, not the memory git itself uses, so do
not point it at a folder from someone you do not trust with that.

### Limits of waiting

- `ask` can take up to about 5 seconds more than `--timeout`, while it reads your own
  repository to check a reply.
- With more replies waiting than one inbox read holds, a reply that was refused is not
  checked again. This can lose a good answer only if your own repository could not be read
  at that moment: ask again.
- A session that has expired, or was replaced, starts with the default roles when joined again.
- A session that an earlier version stored with an agent ID over 256 bytes, or one the name
  rule refuses, is shown without it, so joining that session again sets the default role.
  A session with an answer key is not joined again while it runs, and keeps its roles.

---

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `WORKLEDGER_API_KEY requires WORKLEDGER_URL or WORKLEDGER_HOST` | `serve` with login on has the key and no address of the ledger | set `WORKLEDGER_URL` or `WORKLEDGER_HOST`, or unset the key; with `--auth-disabled` it is not read |
| `operator-token is required for live ask send` | missing `--insecure` against an auth-disabled server | add `--insecure` |
| `agent session not found` (inbox) | the asker session was never registered | `--insecure` self-registers the asker; ensure `--session-id` is set |
| `answer key mismatch for agent ... possible impersonation` | the bus offered a key different from the pinned key | verify the answerer identity; if rotation was intentional, remove that agent's line from `~/.hivebus/known_answerers` and ask again |
| `delivered: true, answers: 0, response_status: unverified` | an answer arrived but failed signature/route/freshness | check the answerer's stable `--signing-key`; the answer is rejected on purpose |
| `delivered: true, answers: 0, response_status: no_answer` | no answer reached `ask` in time | a success of the channel; start the `answer` loop for that `--to` agent and ask again |
| `answer public key for agent ... is not available from bus session record` | no live session of that agent on the bus | start its `answer` loop first |
| `unsupported delivery_mode` (manual curl) | wrong value | use `queued_delivery`, not `queued` |

---

## The boundary (why it behaves this way)

- hivebus delivers; it does not decide, wait, or judge. A delivered query with no
  answer is a success for the channel.
- A signed answer is **attributable, not automatically true**. The asker verifies
  signature + correlation (reply_to/thread) + route + freshness before trusting it.
- The answerer reads facts from disk at answer time and signs them; stale or unsigned
  answers are rejected.
