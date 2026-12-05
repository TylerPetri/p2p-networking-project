# Engine boundaries and reliability contracts

Baseline: `4faeea98a3b964c7207e25524f88e9f59f6d79af`. The engine remains a standalone Go SDK. Park, echo and netcheck are reference consumers. A workspace application and a public streaming application can live in independent repositories.

| Responsibility | Owner and contract |
| --- | --- |
| Transport | Internal TCP/stream adapter, Noise framing and independent read/write synchronization. A session protects one hop. |
| Cryptographic identity | Persistable Noise transport key and Ed25519 signing key, bound in the handshake. Verified signing identity is the basis for app policy. |
| Peer lifecycle | Context-bound admission, connection and pending-setup budgets, serialized peer writers, stale-session guard, deterministic shutdown. |
| Overlay discovery | Invitations, referral policy, bounded peer inventories and DHT. Discovery provides candidate routes and never confers authorization. |
| Message routing | Signed gossip fan-out and recipient-bound direct send. Bounded and lossy queues isolate peer I/O and SDK consumption. |
| Reliable operations | Optional `engine.Operations` over direct messages. Stable ID, per-attempt acknowledgment token, pinned peer and signer, explicit uncertainty and bounded work. |
| Persistence | Identity persistence is independent of messaging. The application can supply an `OperationStore`, invoke the handler through its transaction context and atomically record application effects with the operation result. |
| Admission and authorization | Network admission uses open or static paired-key policy. The application decides tenant membership, device capabilities, role, permissions, revocation and content policy. Invitations require a trusted distribution channel or an application signature. |
| Application protocols | Define events, commands, responses, permissions, and state outside engine. A route label namespaces delivery within a network and does not grant privacy or access control. |

## Delivery classes

| Class | API and semantics |
| --- | --- |
| Best-effort gossip | `Publish` signs and enqueues fan-out. An error can mean partial enqueue. Receivers can drop, and relay activity can continue. |
| Direct message | `Send` reports local enqueue or a local failure. The receiver or an intermediate queue can still drop delivery. |
| Acknowledged application operation | `Operations.Do` succeeds on a response correlated with operation ID, attempt and the configured peer/signing pair. On `ErrOperationUncertain` at least one attempt was queued and effects may have occurred. Handler errors, receiver overload and response loss can all lead to uncertainty. |
| Bulk or streaming transfer | Use a distinct data plane with flow control, resumable chunk integrity, authorization and cancellation. The opt-in Noise stream API gives consumers a separate direct TCP data plane. Avoid filling the control queues with file or media chunks. |

## Backpressure contract

Each peer has a bounded writer queue. The normal send policy returns `ErrResourceLimit` on a full queue and removes the overflowing peer. Best-effort publish can still enqueue to other peers. The SDK/core receive and event queues drop new arrivals at capacity. `Engine.QueueStats()` exposes connection slots, peer and receive depths, drops, send overflow attempts and actual overflow disconnects without relying on a lossy event channel. Samples are approximate across concurrent stages. Counts cover the local instance and cannot identify individual lost messages. The operation inbox has a separate finite capacity and worker. A handler must honor its lifecycle context and must not synchronously close its own engine. A slow handler can block subsequent incoming operations while unrelated routing and acknowledgment processing continue.

## Operation protocol and persistence

Enable the optional layer before `Start`. Enabled engines reserve the direct-message topic `engine.operations.v1`. Ordinary applications on the same SDK can use the original APIs. There is no negotiation for operation support. A request carries a stable opaque operation ID, a fresh token per attempt, and an application-defined byte payload. The remote handler receives the authenticated signer, claimed peer ID checked against the currently paired peer and immutable invocation scope. The reply echoes the stable ID and the current attempt token. Old and reordered acknowledgments do not resolve a different pending attempt.

The store key includes network, application, signer, and operation ID. The digest checks same-ID payload reuse. Only successful results are positively acknowledged. An explicit business refusal can be encoded as a committed response. The in-memory store retains successes until discarded, refuses new keys at its count limit, and continues to answer matching repeats. It cannot prevent re-execution after state loss, handler failure after side effects, or exhaustion of externally enforced retention. For durable effects, the caller persists the ID and payload before sending and the receiver commits effects and operation result atomically. Capacity, eviction and retention must align with how long callers can resubmit. A handler error can be retried. Use a durable store for persistent deduplication and keep irreversible external effects inside a transaction or use an application-managed outbox.

A caller may retry with the same ID after explicit rejoin, including after process replacement with persistent keys and store. `Do` sends on the current matching session each attempt. It leaves discovery and reconnect policy to the caller. Timeout or cancellation stops local waiting. It cannot retract a queued operation. There is no exactly-once delivery guarantee.

## Compatibility and next stages

Follow [API_VERSION_POLICY.md](API_VERSION_POLICY.md). This change adds opt-in Go types, an optional application-message subprotocol, and diagnostics. It keeps the core wire version and invitation encoding. The operation topic and envelope use an explicit version. Change incompatible contracts under a new version and preserve documented Go error identities and bounded semantics during preview maintenance.

1. Qualify a transactional application store and sender outbox with crash/power-loss models and an explicit retention horizon.
2. Qualify independently hosted peers under actual loss, churn and mixed network paths, with measured resource and latency budgets.
3. Design transport capability negotiation and a dedicated bulk data plane before adding another transport or application protocol.
