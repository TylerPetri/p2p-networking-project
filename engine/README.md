# Experimental networking engine API

Import `github.com/TylerPetri/p2p-networking-project/engine` from the existing Go module. Start with
[`examples/echo`](../examples/echo/main.go): `go run ./examples/echo` creates three
loopback nodes, persists disposable identities, joins through public invitations, verifies peer discovery, and exchanges
authenticated messages after bootstrap loss and fallback reconnection. It closes all nodes and removes its
state. No game packages, server, LAN broadcast or public bootstrap are required.

The canonical module is `github.com/TylerPetri/p2p-networking-project`; the public
SDK package is `github.com/TylerPetri/p2p-networking-project/engine`. From a fresh
consumer module, before a tag exists, select the reviewed pushed commit:

```sh
go mod init example.com/my-consumer
go get github.com/TylerPetri/p2p-networking-project/engine@FULL_REVIEWED_COMMIT
```

Import only `engine`; networking implementation packages are internal. Park is a
small optional reference CLI, installed separately:

```sh
go install github.com/TylerPetri/p2p-networking-project/cmd/park-node@FULL_REVIEWED_COMMIT
```

Replace the commit placeholder with the approved SHA. After an owner-approved
preview tag exists, use `@v0.1.0-preview.1` in both commands; this document does
not assert that tag exists. Do not use `@latest` to select untagged SDK work.
Go 1.24.1 is the declared minimum; the verification matrix covers Linux and macOS
with minimum/current toolchains. Native Windows is unsupported; WSL2 runs the
Linux build. See the [preview release checklist](../docs/SDK_PREVIEW.md) for actual
evidence, platform limits, clean remote checks and post-tag verification.

For local development only, a consumer can use a `replace` to its checkout.
`scripts/check_external_consumer.py` checks that mode; `--version COMMIT_OR_TAG`
uses a new module cache with remote resolution and **no replace**. Both exercise
pinned joining, signing-pin substitution denial, authenticated delivery and
listener release. This is an experimental API without a stable-v1 promise.
Technical reuse does not expand the repository's proprietary evaluation license.

## Configuration and creation

`New(Config)` validates configuration, copies identity/trust inputs and allocates
a node; it does not listen. Check its error and call `Close` even if not started.
Obtain `NetworkID` once with `NewNetworkID` and distribute it with bootstrap
addresses. It is a public overlay identifier, not a password or admission token.
All nodes must use the same network ID and protocol `p2p-engine/0.1.0`.

| Config field | Meaning / default |
| --- | --- |
| `NetworkID` | Required 64 lowercase hex characters (32 random bytes recommended). |
| `Application` | Required 1–64 ASCII letters, digits, `.`, `_`, `-`; message namespace. |
| `Identity` | Optional opaque persistent identity; nil generates ephemeral keys. |
| `Bind` | TCP listen address; defaults to `127.0.0.1:0`. |
| `Name` | Untrusted display label, at most 256 bytes. |
| `Bootstraps` | Operator-selected TCP addresses; asynchronously attempted after startup. `Start` is not bootstrap-success acknowledgement. |
| `PeerPins` | Address to expected Noise PeerID; obtain through a trusted channel. |
| `DiscoveryCIDRs` | Additional numeric referral scopes; defaults remain same-host / loopback policy. Not a firewall on explicit `Connect`. |
| `Admission` | `Open` (default) or `Restricted`. |
| `ApprovedPeers` | Map of Noise PeerID to hex Ed25519 SigningID. Both keys must be approved; empty restricted map denies all remote peers. Each endpoint applies its own policy. |
| `MaxConnections` | Pending + established session budget; nonpositive defaults to 32. |
| `MessageTimeout` | Deadline for a complete incoming envelope, including idle wait; nonpositive defaults to two minutes. |
| `LANDiscovery` | Opt-in existing UDP LAN discovery/responder; false by default. Advertisements remain untrusted and scope/admission checks apply. |
| `LANPeerStorePath` | Optional address-store path for LAN-discovered peers; empty disables that store. |
| `Rendezvous` | Opt-in existing seed rendezvous role; false by default. |
| `Debug`, `Logger` | Optional core diagnostics via a standard `*log.Logger`; debug false by default. |
| `PeerStorePath` | Optional routing-peer persistence; empty disables disk peer store. Never share this path across nodes/overlays. |

`GenerateIdentity` creates keys; `LoadOrCreateIdentity(path)` atomically creates a
private JSON file or validates and loads it. A corrupt/permissive file is an error,
not a request to silently change identity. Concurrent creation converges on one
complete file. Requires a local filesystem supporting hard links; existing files
must be regular with no group/other permission bits. Keep parent paths trusted.
Keys are plaintext, not encrypted or securely erased; directory durability across
power loss and malicious local filesystem changes are not guaranteed. Back up
privately; loss changes identity. Never commit this file. `PeerID`, `SigningID` and
`SigningPublicKey` expose only public identity; returned public-key bytes are copied.

For restricted admission, exchange both public IDs over a trusted channel:

```go
cfg.Admission = engine.Restricted
cfg.ApprovedPeers = map[string]string{
    approvedIdentity.PeerID(): approvedIdentity.SigningID(),
}
```

A signature over a public Noise key alone is not transferable proof of possessing
that Noise private key. Noise XX proves it on direct sessions; restricted relay
trust requires the separately approved signing key. Do not learn approvals from
untrusted gossip. `Engine.SigningID()` identifies its own signing key.

## Lifecycle and concurrency

`Start(ctx)` listens and launches tracked networking workers. Its context owns the
whole lifetime; cancellation calls `Close`. A pre-cancelled context leaves the
instance retryable. A listen/start failure closes the instance. Start once; after
closure create a new Engine, reusing the Identity if continuity is desired.
`Close` is safe concurrently and repeatedly, closes sockets, cancels/joins tracked
workers, and closes `Messages`, `Events` and `Done`. Drain buffered messages before
assuming a closed channel is empty. `Done` closes after cleanup. A zero-value
Engine is not usable: always use `New`.

Public engine operations can run concurrently after construction. Do not mutate
configuration while `New` copies it. Each channel is a single stream: multiple
readers compete, rather than subscribe independently. `Peers` is a snapshot,
not an authoritative membership list; event loss/disconnection can race any call.
Provide non-nil contexts. Operations can return underlying filesystem, TCP,
handshake and DHT errors; use `errors.Is` for exported sentinel/context errors.
No callbacks are invoked by the API.

## Connections and messages

- `Connect(ctx, address)` waits for Noise, identity, version, overlay and both
  admission checks. Cancellation aborts a stalled attempt. The context bounds
  only the attempt: a successful session belongs to the Start context. Existing
  matching connections succeed; simultaneous duplicate attempts may be rejected.
  Failure may release its budget asynchronously as its session exits.
- `Peers`, `PeerID`, `Address` inspect local state. `Disconnect(PeerID)` removes
  the currently connected instance; it does not permanently ban automatic
  rediscovery/reconnection. `Events` reports bounded, best-effort `EventPeerConnected` /
  `EventPeerDisconnected` events; query `Peers` to resynchronize.
- `Send(ctx, peer, topic, data)` requires a direct connection. It signs the
  recipient into the envelope and never broadcasts that message. `Publish`
  sends signed gossip to current peers for best-effort relay. Neither confirms
  remote delivery, retries, persists, or echoes locally. Publish can partially
  fan out before returning an error. Empty networks can publish successfully.
- Topics are 1–64 bytes; data is at most `MaxMessageSize` (64 KiB). Payloads are
  opaque bytes copied during encoding, not protocol/control-message entry points.
  Outbound messages retain frame/envelope caps, signature/binding, network domain,
  origin admission, rate limiting and replay checks. Receiving applications get
  only verified gossip in their application namespace via `Messages`.
- `Message.SigningKey` is the authenticated Ed25519 origin. `ClaimedPeerID` is
  the signed Noise-ID claim, not standalone proof of its private-key possession
  for an unknown relayed origin. Restricted approvals pin the pair; messages
  contradicting a currently connected peer's signing identity are rejected.
  Authorize by the trusted signing key, not an unverified transport-ID claim.
  `Data` / `SigningKey` belong to the consumer. Validate data, authority and
  idempotency separately. Topics cannot invoke core control handlers.
- Message/event streams each buffer 128 entries and drop on saturation; internal
  incoming queues are also bounded. Per-peer output queues hold 16 envelopes;
  saturation disconnects the slow peer and returns an error to direct callers.
  Replay-cache saturation fails closed. Default connection/time limits remain
  unchanged. There is no reliable-delivery or hard process-memory guarantee.

Errors include `ErrNotStarted`, `ErrAlreadyStarted`, `ErrClosed`,
`ErrInvalidMessage`, `ErrPeerClosed`, `ErrResourceLimit` and context errors.
Local admission may return `ErrAdmissionDenied`; remote rejection often appears
as EOF/handshake failure without disclosure of its policy. `Send`/`Publish`
contexts are checked before bounded synchronous encoding/enqueue; they do not
cancel an already queued message.

## DHT and trust boundaries

`PutImmutable(ctx, value, ttl)` derives a content key. `PutMutable(ctx, name,
value, seq, ttl)` signs with the engine identity and prefixes the name with
`Application + "/"`; preserve monotonic sequence numbers yourself across restarts.
`Get(ctx, Key)` returns `(Record, found, error)` with copied byte fields. The
underlying record-size, expiry, signature, sequence and propagation limits apply;
TTL does not guarantee retention or publication to other peers. Publication
can update the local cache before cancellation or a propagation error; an error
does not roll back local state. Check `Record.Type`,
signer/name and your own authority rules. Get is untyped; namespaces are shared.
DHT record authors are not necessarily current approved members: admission
controls sessions and gossip origins, not a separate record-author certificate.
No quorum, freshness, durable replay state or application consensus is provided.

Application labels isolate API delivery, not confidentiality or hostile apps in
the same process. Gossip relays can read payloads after transport decryption.
Restricted membership is a static local allowlist, not enterprise authorization,
revocation, human identity or Sybil resistance. Network IDs and recipient fields
are signed, but open members can generate arbitrary new valid messages. Use
application encryption/authorization where needed, with a separate design review.
Park's shared-key channel UI lives in the reference CLI, outside this initial API.

See [architecture and extraction decisions](../docs/ENGINE_ARCHITECTURE.md) and
[SECURITY.md](../SECURITY.md). This protocol is experimental and has not been
independently security-audited.

## Application signing and Park consumer

`Identity` implements standard `crypto.Signer`: `Public()` returns a copied
Ed25519 public key; `Sign(rand.Reader, canonicalBytes, crypto.Hash(0))` signs an
application record without exposing private-key bytes. Unsupported hash/options are rejected by the standard library. Applications own canonicalization and authority.
Signing is safe concurrently for immutable identities and is independent of a
particular engine lifecycle. This local capability must not be exposed as an
unrestricted remote signing service.

Park uses engine topics for chat and shared-key channels. See [release readiness](../docs/RELEASE_READINESS.md) for the intended application boundaries.
`EventDiscoveryError` / `Event.Error` report LAN responder startup errors without
failing TCP startup. Optional LAN workers are joined on Close; discovery collection
has a bounded one-second window. LAN and explicit stores retain the existing
best-effort routing-state semantics, not identity-trust persistence. The existing
Unix LAN implementation also applies to builds importing the engine. No Windows
support or independently audited security is claimed.

## Public invitations (Phase 3)

Use `Engine.Invitation(addresses, expires)` to advertise only the node's own keys,
`Invitation.Encode` for a canonical `p2p://invite/...` URI, and `ParseInvitation`
before creating a receiving node in that overlay. `Engine.Join(ctx, invitation,
JoinOptions)` authenticates both bootstrap keys and reports partial successes.
Manual bootstrap configuration and Connect are unchanged. Private/loopback/CGNAT
invitation destinations need explicit local AllowedCIDRs; source data cannot grant
that approval. No app permissions or membership lists are imported.

Read the [versioned format, address policy and API contract](../docs/INVITATIONS.md)
and [API stability review](../docs/PHASE3_API_REVIEW.md). V1 invitations are public,
unsigned discovery hints; use a trusted sharing channel. Endpoint authentication
is not issuer authenticity, application authority, secrecy or NAT traversal.
No shared password/account or browser frontend is required. The echo example is
localhost-only and proves no Internet-wide connectivity.

## Compatibility and eventual packaging

The [API/version policy](../docs/API_VERSION_POLICY.md) records lifecycle,
concurrency, error and invitation contracts. Versioned public fixture bytes are
checked by Go and a separate Python codec at a fixed test clock. Production
expiry checks still use the real clock. No new public API is added in Phase 4.
A temporary independent Go consumer builds/runs with local replace in CI; no module
has been published. See [packaging readiness](../docs/PHASE4_REVIEW.md).

For authorized real-host tests, the [netcheck consumer and owner plan](../docs/CROSS_HOST_TEST_PLAN.md)
use verified round trips and explicit address scopes. Current evidence is local;
no LAN/WAN, real firewall/partition or NAT success is claimed. Per-link gossip
relays can observe plaintext payloads/metadata; the engine provides no current
opaque relay circuit or automatic NAT traversal.

## Optional acknowledged operations and queue diagnostics

Call `EnableOperations` before `Start`. Configure bounds for pending calls and
queued requests. A receiver provides an `OperationHandler` and an
`OperationStore`. A sender allocates a `NewOperationID` once per logical
operation and calls `Operations.Do` with both peer and signing IDs, the ID,
payload and retry policy. A successful reply has been correlated to that
attempt. Use `errors.Is(err, engine.ErrOperationUncertain)` to detect a missing
confirmation after at least one local enqueue. Retrying the same operation
requires the original ID and payload. Cancellation leaves any already-applied
effects intact.

Use `NewMemoryOperationStore` for bounded, process-local deduplication. Provide
an application transaction-backed store for crash recovery of completed
operations. The application owns authorization, response meanings, and retention.
Its handler must honor cancellation and return a bounded response. Call
`QueueStats()` to sample local queue occupancy, overflow, drops and connection
slots. The original best-effort `Publish` and enqueue-only `Send` remain
available to all consumers.

See [reliability contracts](../docs/RELIABILITY_ARCHITECTURE.md) and the
[transport ADR](../docs/ADR_TRANSPORT_AND_APPLICATIONS.md).

## Connectivity and signed discovery links

TCP remains the default. Configure exact numeric destinations using
`ConnectProxyRoutes` with an operator-owned HTTP CONNECT proxy. The same Noise
and admission checks apply over the tunnel. `PeerPaths()` exposes local route
information. Set `DirectSourceIP` to align outbound direct sockets with a
specific listening interface on multihomed hosts. Set `ExplicitDiscoveryLimits` for CIDR-only automatic referrals.

`SignInvitation` wraps a finite-lifetime v1 invitation in an application-scoped
issuer signature. `VerifySignedInvitation` checks it offline, and `JoinSigned`
then applies normal destination scope and bootstrap verification. Supply the
trusted Ed25519 issuer independently. The link grants no membership. See the
[ADR](../docs/ADR_V04_CONNECTIVITY.md) and [workspace example](../examples/workspace/README.md).

### Windows SDK support

On Windows amd64, the public Go SDK supports direct authenticated TCP and
standalone Noise/TCP streams. If `Config.LANDiscovery` is enabled on Windows,
the engine emits `EventDiscoveryError` with
`UDP LAN discovery is not supported on this platform`. The engine stays running
and can connect or join over explicit TCP endpoints. Windows qualification
covers the SDK and excludes the workspace CLI's Unix-specific storage.


Windows identity files use a protected, non-inheriting DACL with one allow
entry for the current process user SID. The file is owned by that SID. The
SDK explicitly grants no access to Everyone, other users, Administrators,
or Local System, except when an account is itself the running identity
principal. Privileged backup, restore, or ownership changes remain subject
to Windows privilege policy. Use a local filesystem with Windows ACL and
hard-link support, such as NTFS, and keep parent directories under the
caller's control. Existing files with another owner, inherited or additional
access entries, reparse points, or corrupt contents are refused without
replacement. Move older broadly accessible identity files into compliance
under the owner account after reviewing whether the keys were exposed.
