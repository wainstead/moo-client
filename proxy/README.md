# proxy

Go relay between LambdaMOO TCP and client WebSocket connections.

The [approved relay contract](../docs/RELAY_CONTINUITY.md) defines the target handshake, replay boundaries and failure semantics.

Current pre-v1 behavior:
- single upstream TCP session to MOO
- multiple WebSocket clients
- rolling 1 MB buffer for replay
- resume by byte offset (`RESUME <offset>`)

Main entrypoint:
- `cmd/mooproxy`

Important internals:
- `internal/relay.go`
- `internal/ring_buffer.go`
- `internal/ws.go`
