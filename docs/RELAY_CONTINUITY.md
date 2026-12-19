# Approved relay continuity contract

Status: approved target for the unreleased relay and clients. The Go relay implements negotiation, attachment validation and the replay-to-live handoff. The Go relay also implements bounded command writes, per-client failure isolation and bounded terminal draining. The Rust CLI and local WebSocket test driver use v1. Native Swift client migration is pending.

## Negotiation and attachment

The client offers `moo-continuity-v1` on the WebSocket upgrade to `/ws`. The relay must select it or explicitly reject the upgrade. The client must fail an unsupported or missing selection. There is no legacy mode.

One upstream TCP connection has one session ID S. After upgrade the relay sends `WELCOME <S>` before any DATA. The client chooses exactly one text command:

- `HELLO <S>` requests all available retained history.
- `RESUME <S> <C>` requests bytes starting at the checkpoint C.

On acceptance the relay sends `READY <start-offset>` before binary frames prefixed with ASCII `DATA `. WELCOME alone does not mean attached. A second attachment request is a protocol error and cannot replay anything. For application text PING, enqueue text PONG behind all DATA already queued for that attachment when the relay processes PING. This ordering marker says nothing about bytes the upstream pump has yet to publish. WebSocket control-frame ping is independent. SEND is accepted only after attachment.

## Wire errors and rejection

During a valid WebSocket upgrade, match the case-sensitive token `moo-continuity-v1` anywhere in the offered protocol list, including repeated header fields. Success is HTTP 101 with exactly one selected `Sec-WebSocket-Protocol: moo-continuity-v1`. An absent offer or a list with no matching token receives HTTP 400, no selected protocol and no WebSocket frames. Clients use the status and selection, never an HTTP diagnostic body, to determine negotiation success.

After upgrade, signal a terminal application error with a single unmasked WebSocket Close frame (FIN=1, opcode 0x8). Its payload is the two-byte unsigned status in network byte order immediately followed by the exact ASCII reason token below, with no separator, newline, NUL or explanatory text. For example, an expired cursor uses payload bytes `03 f0` followed by ASCII `history_expired`. There is no separate text error frame. End the attachment using the WebSocket closing handshake. After sending Close, send no further application frames. Transport loss without a complete Close frame conveys no application reason.

| Status | Reason token | Condition |
|---|---|---|
| 1008 | `invalid_offset` | A supplied cursor contains anything other than ASCII digits or exceeds the unsigned 64-bit range. |
| 1008 | `history_expired` | The cursor is below F. |
| 1008 | `ahead_of_tip` | The cursor exceeds T. |
| 1008 | `session_changed` | The requested session differs from S. |
| 1008 | `already_attached` | A second HELLO or RESUME arrives on an accepted attachment. |
| 1008 | `invalid_command` | Unknown command, malformed command shape (including missing arguments), or SEND before attachment. |
| 1003 | `fragmentation_unsupported` | A non-final frame or continuation frame arrives. Commands must fit in one complete text frame (maximum payload 1 MiB). |
| 1011 | `upstream_down` | The upstream session is unavailable or terminates. Apply bounded draining on an already accepted attachment. |
| 1008 | `slow_client` | The attachment exceeds its delivery capacity. Send the close reason if the transport permits it. |

A rejected initial request gets neither READY nor DATA. A rejected second request gets no additional READY or replay. For attachment requests, check upstream availability, attachment state, command shape, session identity, cursor syntax and cursor range in that order. Errors are terminal for that WebSocket. An application-level rejection affects only that attachment.

## Bytes and replay

The tip T counts upstream payload bytes since S began. The floor F is the oldest retained offset. Retained bytes occupy [F,T). A checkpoint (S,C) identifies the next unapplied byte. Prefixes, WebSocket boundaries and text decoding do not count toward offsets. A client retaining a partial record must preserve parser state with its checkpoint or resume from the beginning of that record.

Fresh attachment starts at F (zero for an empty stream). The suffix may start inside a line or character. For resume, F ≤ C ≤ T is valid, including both endpoints. Start at C. At acceptance there is a single logical cut H: deliver [start,H), then [H,…) while attached, in ascending order with neither omissions nor repeated offsets. Equal bytes at different offsets remain distinct. Only a checkpoint for the original surviving upstream and retained history guarantees continuity. Crash-durable transcripts are deferred.

Reject a malformed unsigned decimal cursor, expiry (C < F), a future cursor (C > T), a session mismatch, or an unavailable upstream explicitly. Use distinguishable machine-readable reasons (invalid_offset, history_expired, ahead_of_tip, session_changed, upstream_down). Rejected attachment requests receive no DATA. Recovery from expiry or a session change requires an explicit fresh attachment. A relay restart or replacement TCP connection starts a new session even if offsets coincide.

## Isolation and failure

All attached clients share one upstream, with independent cursors. Downstream detach leaves the upstream and other clients running. Disconnect a client that exceeds bounded delivery capacity before it can observe a gap. Its received bytes form a contiguous prefix. A close reason is best effort if transport fails.

EOF or terminal upstream failure ends S. Refuse new attachments to S. Drain final accepted bytes, including bytes returned alongside EOF, to healthy clients before closing. Bound drain time so a blocked peer cannot indefinitely delay termination.

Preserve each client's command order. Serialize complete commands across clients at command boundaries. Discard incomplete commands. Submit an accepted SEND at most once, even if its client disconnects. A partial upstream write or missing confirmation leaves execution uncertain. Never automatically retry an uncertain command, including on a replacement upstream.

### Go relay lifecycle guarantees

- Each client has room for 32 queued ordinary messages plus a reserved terminal Close. A full queue removes only that attachment from publication. Its FIFO drains a contiguous prefix before the best-effort Close.
- One five-second wall-clock budget starts when an attachment enters termination. It covers any in-flight frame, queued output, the terminal Close and the peer acknowledgement. Progress on individual frames never extends it. The server echoes a peer-initiated Close. After a server-initiated Close, it waits for the peer Close or transport loss until the same deadline. A blocked peer can lose the tail and the reason frame.
- Command writes share one upstream writer. Each command has five seconds total to acquire the writer and submit its bytes. Admission timeout, a short write or a write error ends the upstream session. On terminal failure the relay wakes waiting senders and closes the TCP socket to interrupt outstanding I/O. Delivery after a partial write remains uncertain.
- Bytes returned by a read alongside EOF are published before the session is marked unavailable, under the same lock. Later WebSocket connections receive a terminal Close without WELCOME, READY or DATA. A new upstream session requires a new relay instance.
- A truncated frame produces no command. Fragmented messages are explicitly rejected before dispatch. An accepted complete command can finish after its downstream socket disconnects. Reattachment never triggers command retransmission.

## Deterministic acceptance cases

Use a controlled local upstream, barriers and exact payload assertions.

1. Capacity four, publish abcdef. Fresh attach starts at 2, receives cdef and then live g. An empty stream starts at zero.
2. With [2,6) retained, resume at 2, 4 and 6. After g, expect cdefg, efg and g respectively. Include a mid-character cursor.
3. Resume at 1 from abcd. Publish ef on either side of the replay cut, then g. Expect bcdefg in both schedules.
4. Reconnect between two identical lines. Both distinct occurrences appear once across the checkpoint. A second attach request on one socket never emits another replay.
5. For [2,6), reject 1, 7, -1, abc and 18446744073709551616 with the appropriate reason and no DATA.
6. Restart with overlapping offsets. Reject the old session's checkpoint. Ordinary downstream detach preserves S.
7. Attach two clients at different cursors. Verify both transcripts, one TCP accept and intact commands preserving per-client order.
8. Block one writer until its queue fills. The healthy observer receives everything. The blocked client disconnects and can resume only inside the retained window.
9. Deliver bytes and EOF together. A healthy client receives final bytes before closure. A blocked writer terminates at the drain deadline. Refuse further attachments to S.
10. Disconnect before command completion and after acceptance. Observe zero and one upstream submissions respectively. Inject a partial write failure and verify no retry.

These cases define behavior. They do not prescribe locks, queues or a particular buffer implementation.
