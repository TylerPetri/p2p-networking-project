# ADR · V0.4 native connectivity

Use an explicitly configured HTTP/1.1 CONNECT adapter for outbound TCP through an operator-owned proxy. Default direct TCP, Noise XX, the wire version, admission and routing stay in place. No new third-party dependencies or relay service.

| Option | Decision |
| --- | --- |
| Direct TCP | Default for native peers. IPv4 and IPv6 require valid routes, reachable listeners and compatible firewalls. |
| HTTP CONNECT | Selected for networks that permit proxy egress to a reachable peer. Operators must grant destination ports and provision the proxy. It cannot reach a peer that is inaccessible from proxy egress. |
| QUIC | Consider quic-go for separately flow-controlled streams. Evaluate UDP blocking, TCP fallback and binding TLS authentication to SDK identity. |
| Browser WebRTC | Evaluate Pion and browser data channels. Requires authenticated signaling, ICE, STUN for mapping discovery, and access-controlled TURN for relay fallback. Bind data-channel identity to the SDK keys. Browsers cannot open raw SDK TCP sockets. |
| Hole punching and larger stacks | Coordinated punching requires rendezvous, compatible NAT mappings and consent. Compare libp2p or managed overlay connectivity before building a relay. Measure dependency, interoperability, identity migration and resource costs. Corporate firewalls, CGNAT and symmetric NAT can prevent direct routes. |

The internal transport now requires context-aware dial, listen, accept and close. The shared connection contract is a reliable, ordered, full-duplex byte stream whose Close unblocks I/O. It covers direct and tunneled TCP. Unreliable datagrams or unordered channels would require an explicitly different contract. Both paths have the same authenticated protocol and capabilities. Future incompatible capabilities must be negotiated inside authenticated setup with enforced protocol minimums. There is no downgrade fallback for failed tunnel routes.

## Policy and threat model

- A configured route matches an exact numeric host and port, with a maximum of 32 local routes. Route information is copied at configuration and never accepted from peers or invitations. Only a matching route uses the selected proxy, with no direct fallback for that destination. Setup timeout, header size, existing connection budgets and per-peer queues bound SDK work.
- The proxy is operator-owned infrastructure. It learns addresses and timing and can delay, replace or terminate the underlying connection. Noise authenticates peer keys and protects session contents. Paired invitations and restricted admission enforce keys regardless of socket address or path. Open unpinned Connect can admit any correctly authenticated peer on the overlay. Use paired Join or explicit pins when identity matters.
- Use privately protected proxy access with operator-enforced authentication, destination ACLs, concurrent connections, byte/time quotas and abuse controls. The adapter supplies no HTTP credentials, proxy TLS, port forwarding or public relay service. The test fixture is loopback-only and targets one synthetic listener. Ongoing relay service cost includes bandwidth in both directions.
- A tunneled outbound peer address is the configured target, rather than a proxy-derived observation. Multihomed operators can set DirectSourceIP to align outbound source IP with the listening interface. The setting applies only to direct TCP. Inbound direct socket views cannot identify proxy egress. Use explicit discovery CIDRs to prevent observed hosts from expanding the permitted referral ranges. Address reporting does not authenticate identity or establish reachability.
- One active session is retained per transport identity. Distinct paths do not create parallel logical peers or automatic migration. Old session cleanup cannot remove a replacement. Noise protects per-session frame sequencing, signed gossip has bounded volatile replay checks, and acknowledged operations use fresh tokens to reject stale responses. Durable effects still need transactional application deduplication.
- Signed discovery envelopes bind the canonical invitation, application and expiry to an independently trusted Ed25519 issuer. Legacy v1 remains available. Signed join performs existing scope, overlay, bootstrap pin and admission checks. A link grants no membership or administrative permissions. Private apps should configure a separate restricted overlay, known paired devices, fixed discovery CIDRs, and no public or LAN advertising. Device revocation and application authorization remain application policy.

Alternative transport, browser, public relays and NAT traversal are deferred. See the [runbook](V04_CONNECTIVITY_RUNBOOK.md) and [V0.5 plan](V05_RESUMABLE_DATA_PLAN.md).
