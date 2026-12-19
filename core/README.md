# core

Rust classifier engine for transforming raw MOO text lines into structured events.

## What it does

- Input: raw text lines with optional byte offsets
- Output: JSON events
  - `chat`
  - `arrive`
  - `leave`
  - `system`

## Classifier flow

```text
Incoming DATA bytes from proxy
            |
            v
   [Line reassembly + offsets]
   (split by '\n', track byte position)
            |
            v
    +-------------------------+
    | For each complete line  |
    +-------------------------+
            |
            v
   [Rule 1: Chat pattern?]
   e.g. "<name>: <message>"
      | yes                    no
      v                        v
Event::Chat            [Rule 2: Arrive pattern?]
                               e.g. "<name> has arrived."
                              | yes                    no
                              v                        v
                       Event::Arrive           [Rule 3: Leave pattern?]
                                                    e.g. "<name> has left."
                                                   | yes                no
                                                   v                    v
                                            Event::Leave        Event::System
                                                                  (fallback)
            |
            v
   Structured event stream
   (event type + fields + offset)
```

## Files

- `src/lib.rs` classifier and event types
- `src/main.rs` CLI adapter (`<offset>\t<line>` -> JSON event)
- `src/bin/moo-cli.rs` interactive proxy debug client
- `src/bin/classifier-fixture-dump.rs` emits normalized fixture outputs
- `tests/classify.rs` classifier test suite
- `tests/classify_fixtures.rs` shared-fixture classifier tests

Shared fixture corpus:
- `../fixtures/classifier_fixtures.jsonl`

## `moo-cli` (debug client)

Build:

```bash
cargo build --bin moo-cli
```

Run against local proxy:

```bash
cargo run --bin moo-cli -- connect --ws-url ws://127.0.0.1:9000/ws
```

Run scenario mode:

```bash
cargo run --bin moo-cli -- scenario \
  --ws-url ws://127.0.0.1:9000/ws \
  --scenario-file ../scripts/scenarios/resume_scenario.txt \
  --json --trace
```

Persist session/offset state for reconnects:

```bash
cargo run --bin moo-cli -- connect \
  --ws-url ws://127.0.0.1:9000/ws \
  --state-file /tmp/moo-cli-state.json
```

Interactive commands:
- plain text: send as `SEND <text>`
- `/ping`: send `PING`
- `/offset`: print current stream offset
- `/wait <ms>`: pause local command processing (useful in scenario scripts)
- `/resume <offset>`: set resume offset for next reconnect
- `/reconnect [offset]`: reconnect using current (or provided) offset
- `/quit`: exit

### Continuity v1 options and lifecycle

The CLI verifies the selected WebSocket subprotocol and waits for WELCOME. Without a checkpoint it sends one session-bound HELLO for retained history. With a checkpoint it sends one RESUME, including at byte zero. READY supplies the absolute starting offset. The persisted cursor advances across complete newline-terminated byte records. An incomplete tail is replayed on reconnect.

- `--session-id` identifies the expected upstream session. Old client-generated IDs in state files do not identify a v1 session. Use a new state file or explicitly request fresh history.
- `--resume-offset` requires an explicit or saved session. A failed override leaves the saved cursor intact. Interactive `/resume N` stages an override for the next reconnect; it does not rewrite the active cursor.
- `--no-resume` makes every attachment a fresh HELLO, including explicit reconnects. It can replace a saved checkpoint after READY. Combining it with an offset override is an error. The protocol has no live-only attachment, and the CLI offers no such mode.
- A terminal Close is acknowledged and reported with its code and reason. Network failure ends the invocation. Restart explicitly with a checkpoint to resume. No SEND is automatically retried.
- The CLI sends an application PING every 30 seconds while attached and requires a PONG by the next heartbeat. Network processing continues during `/wait`. Connect, attachment control reads, writes and the Close exchange use bounded waits.
