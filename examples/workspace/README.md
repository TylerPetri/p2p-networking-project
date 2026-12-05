# Restricted workspace reference

Build with `go build ./examples/workspace`. This example imports only the public SDK and uses a process-local operation store.

1. Provision each persistent key with `workspace -identity peer-a.identity -print-identity`. Exchange the printed peer/signing pairs independently and keep identity files private.
2. Generate a shared 32-byte network ID as lowercase hex. Make a JSON config with fields `Network`, `Bind` (for example, `127.0.0.1:0`), `Members` (peer ID to signing ID), `DiscoveryCIDRs` and `InvitationCIDRs` (for example, `["127.0.0.1/32"]`). On multihomed hosts set `SourceIP` to the desired direct-dial source address. Optionally add `ProxyRoutes`, a map of numeric destination to numeric proxy.
3. Start `workspace -identity peer-a.identity -config peer-a.json`. On a bootstrap enter `{"Action":"invite"}`. A joining peer enters `{"Action":"join","Invite":"LINK","Issuer":"TRUSTED_ISSUER_SIGNING_ID"}`. Provision issuer trust independently. A QR code can carry the same discovery link.
4. Enter `{"Action":"status"}` for paths and queue counters, `{"Action":"send","Peer":"PEER_ID","Text":"hello"}` for a direct send, or `{"Action":"operation","Peer":"PEER_ID","ID":"00000000000000000000000000000001","Text":"hello"}` for an acknowledged operation. Generate a fresh random ID for each logical operation. Retry an uncertain operation with the original ID and payload.
5. Enter `{"Action":"quit"}`. Restart with the same identity and join through an approved surviving peer using its trusted link.

This example uses explicit referral scopes and no public seeds or LAN broadcaster. Membership changes require restarting with a new approval list. Durable application operations, live device revocation, offline file availability, browser signaling, streaming media and public moderation are future application work. See the [connectivity runbook](../../docs/V04_CONNECTIVITY_RUNBOOK.md).
