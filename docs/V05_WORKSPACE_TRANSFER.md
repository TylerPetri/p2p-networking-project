# V0.5 · Resumable workspace file transfer

## Architecture and versioning

The restricted reference consumer uses acknowledged operations for offers and resume requests. The canonical v1 descriptor contains a random 128-bit transfer ID, exact size, whole-file SHA-256, ordered SHA-256 hashes of 64 KiB chunks and absolute expiry. The JSON encoding of the descriptor is itself hashed. A sender persists the intent, including the peer pair, overlay, application and source path, before the first offer. Each coordination call uses the existing SDK operation correlation and bounded retries. Durable transfer idempotence is keyed by transfer ID and manifest, independently of the in-memory operation acknowledgments. The workspace reserves the `workspace-transfer-v1\n` payload prefix and the
`wft1` operation-ID byte prefix for these calls. Transfer IDs and durable
manifests have the same format. Use fresh operation IDs for later resume calls,
including after upgrading from an earlier workspace build.

The receiver commits a grant with a random 256-bit token, sender and receiver Noise/signing pairs, network, application, exact manifest digest and byte limit from the manifest. Repeat matching offers reuse the grant. Conflicting reuse of an ID fails. Each resume checks local transfer authorization and exact binding. The bulk listener checks authorization again against the authenticated peer and the durable grant, including expiration. The caller configures the receiver's numeric bulk endpoint locally. The remote peer and invitation cannot select a new endpoint. Transfer permissions are explicit local configuration independent of control membership. Reload approval changes by restarting the example.

## Coordination acknowledgment retention

The workspace holds separate process-local result stores for 128 transfer calls
and 64 ordinary operations. Transfer grants and business denials both count.
A retry using the same operation ID and payload receives the retained response.
Conflicting payload reuse is refused. At the transfer limit, a new transfer
coordination call is refused without an acknowledgment. The sender sees an
uncertain outcome under the standard operation retry contract. Retained retries
and new ordinary operations can still proceed. Restart clears the transient
retention stores and leaves durable transfer records intact. Use a fresh resume
call to check current policy and recover the same transfer ID. Bulk admission
also checks authorization before accepting bytes.

On shutdown the workspace cancels new and outstanding transfer work, joins the
engine operation worker, the bulk listener and its handlers, and the outbound
transfer job before releasing the directory lock.

## Stream decision

Use dedicated Noise/TCP first because it reuses reviewed framing and identity primitives, isolates TCP queues and deadlines, and requires no QUIC or multiplexing dependency. QUIC could add separately flow-controlled streams but requires transport identity integration and new interoperability qualification. This phase exposes `engine.StreamPeer`, `engine.StreamConfig`, `engine.DialStream` and `engine.ServeStreams`. The peers authenticate each other's key binding and exact network, application and bulk protocol name in Noise handshake payloads, then exchange authenticated mutual acceptance before application I/O. The separate listener never inserts a peer in the control registry.

Bulk v1 uses an explicitly configured direct numeric TCP route only. Control traffic retains direct TCP and scoped CONNECT. The engine does not silently route bulk through the control connection or a proxy. A future bulk proxy or relay must have explicit configuration and separate qualification.

## Resource and durability contracts

| Limit | Value in the reference |
| --- | --- |
| File, chunk inventory, chunk bytes | 8 MiB, 128, 64 KiB |
| Receiver reservation and records | 32 MiB of payload reservations including completed files, eight incoming records, eight sender intents |
| Bulk parallelism | Two inbound slots shared by pending handshakes and active transfers, single outbound job, single active writer per ID |
| In-flight application bytes | One acknowledged chunk per stream, up to 64 KiB application payload and bounded framing. TCP buffers are OS-managed. |
| Deadlines | Five-second TCP dial and handshake timeout each, up to 60 seconds per established bulk socket, context cancellation, eight extra seconds reserved for sender setup/coordination |
| Expiry and retention | Sender manifest lifetime of 24 hours. Expired grants refuse new use, including replay. Staging, completed receipts, IDs and reservations remain until an operator archives/purges them while the workspace is stopped. No automatic eviction or authorization extension. |

The workspace owns a private, exclusively locked directory on a local filesystem. Remote filenames are never accepted. The receiver stages as a file named by the validated ID and publishes as `<ID>.file`. A duplicate or reordered chunk outside the next verified offset is rejected. The receiver verifies its prescribed size and digest, writes and syncs data, then atomically replaces and syncs the progress record. On resume the recovery code rehashes the committed prefix, discards uncommitted or corrupt suffix bytes and resumes at the first invalid chunk. A whole-file digest is verified before publication.

Publication uses a same-directory hard link so an unrelated existing destination is never overwritten. The publication intent is committed first. On restart, an existing destination is recognized as this transfer only if it still aliases the staging inode and passes validation. The receiver then writes its durable completion record. The staging link can be removed after committing completion. A crash between publication and acknowledgment is recovered by the same ID and manifest through the completion record. The source can be rehashed at restart and chunks are checked again during sending. The reference assumes an operator-controlled local directory, one writer process, and local filesystems supporting file/directory sync and hard links. Process termination was tested. Claims for power loss, device failure, network filesystems and manual state edits are outside the qualification. Disk reservations are logical payload bounds, with separate small bounded JSON records/temporary metadata and filesystem overhead. Canceling leaves verified staged bytes for resume and cannot undo an already-published file.

## Reproduction

Run `python3 scripts/check_workspace_transfer.py --two-device` for a two-device demonstration using two local OS processes. Run it without the flag to also verify a healthy third control peer while bulk is stalled. The script pauses an encrypted TCP relay in the second chunk, verifies committed progress, completes control acknowledgments, cancels, stops and restarts both devices, denies a revoked transfer request, restores permission and resumes to the exact digest. The relay is only a localhost test fixture, and no proxy support is implied for production bulk routes. Run `go test -race -v ./examples/workspace` for deterministic fault and crash-window tests.

For two physical devices, configure both as in the [workspace README](../examples/workspace/README.md). Use owned addresses and firewall policy, an independently verified issuer, and a direct reachable bulk listener. Preserve each identity and transfer directory across restarts. Report each physical setup separately. No folder sync, UI, membership rollout, browser transport or media is included.
