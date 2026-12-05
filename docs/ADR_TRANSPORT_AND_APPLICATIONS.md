# ADR · Native control transport and separate application data planes

**Status** · Accepted for this iteration. Browser connectivity, alternative native transports, durable storage products, bulk transfer and media delivery are deferred.

| Option | Decision and criteria |
| --- | --- |
| Extend existing Noise/TCP | Keep it for native control traffic. It has existing framing, admission, deadlines and qualification. TCP is a reliable ordered byte stream per connection, with head-of-line blocking. Public listener reachability, NAT mappings and congestion are independent of the SDK contract. |
| WebRTC data channels | A browser candidate. Integrate an established Go stack such as Pion if an interoperability spike meets security and resource requirements. Plan signaling, ICE, STUN, authenticated TURN fallback, per-channel delivery settings and SDK identity binding above DTLS. Browser support involves a new adapter and signaling integration. |
| Native QUIC | Evaluate an implementation such as quic-go for separate control and bulk streams, stream cancellation, explicit flow control and connection migration. TLS identity still needs binding to SDK identity. Evaluate UDP filtering, fallback to TCP and limits on incoming streams and handshake work. |
| Existing modular P2P stack | Compare libp2p before building NAT traversal, relays or transport multiplexing in-house. Reuse may reduce operational and interoperability work. An adoption spike must quantify dependency cost, mapping of identity and policy, interoperability/migration cost and control of resource budgets. |
| Signaling and relay | Discovery and peer referrals supply candidate endpoints. Add consented connectivity signaling and rate-limited relay fallback only with authenticated rendezvous, bounded queues, accounting, quotas and peer/address privacy design. Treat existing seed NAT helpers as unqualified for general traversal. |

A future transport adapter must define context-aware dial and accept, peer identity binding, close and deadlines, backpressure and resource ownership. Ordered streams and datagrams require different contracts. Use capability negotiation for optional streams. Maintain direct recipient identity and implementation-independent application semantics before changing wire implementations.

## Invitation and presence

The current invitation is canonical bootstrap data and paired identity pins. A public application can wrap it in a signed, expiring URL or QR code using the application's trusted issuer, audience, network and intended purpose. A signature protects the link's origin and contents. User roles, file permissions, access tokens and revocation require application policy. Keep links within length and expiry limits and keep sensitive bearer data out of logs. Use private restricted overlays or application-level encryption where shared infrastructure is necessary. Open overlays require verification and moderation above admission.

For public presence, avoid unrestricted full meshes and flooding. Evaluate bounded neighbor sets, selective fan-out, scoped topics and ephemeral presence with expiry. Measure convergence, load and behavior under partial failure before selecting topology. Use directory/rendezvous or pub/sub libraries where they meet the threat and resource models.

## Bulk and media

For private file sharing, define an authorized manifest, content hashes, chunk offsets and verification, bounded in-flight bytes, resume checkpoints, cancellation, and application-level access control before defining wire messages. Use a dedicated stream or a separate storage/file service. Authenticate the content independently of session identity. For interactive streaming, use SDK messages for control events only. Deliver media through an established media stack such as WebRTC with an SFU or a managed distribution service, according to the audience and latency targets. Streaming votes, challenges, UI state and file permissions belong to the applications.
