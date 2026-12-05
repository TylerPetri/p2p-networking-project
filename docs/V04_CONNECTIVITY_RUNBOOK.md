# Connectivity qualification runbook

Run `python3 scripts/check_workspace_connectivity.py` with Go and Python. The runner builds a race-instrumented workspace CLI, provisions disposable restricted peers, and starts independent processes plus a loopback-only two-slot CONNECT fixture that can access one synthetic destination. It tests direct and tunneled joins, referral discovery, session interruption and replacement, a same-ID operation, stale/conflicting operation outcomes, surviving peers after seed loss, persistent identity rejoin and tunnel cleanup. Dedicated existing race fixtures cover stale ACK injection and slow-peer isolation.

For a same-host multi-address test, pass `--bind-a IP_A --bind-b IP_B --bind-c IP_B` using assigned disposable addresses. Numeric IPv6 is supported. The fixture listens only on IPv4 loopback and can connect upstream over IPv6. Use `--stream-delay-ms 2 --stream-chunk 256` for user-space per-read delay and chunk pacing. These parameters do not apply packet loss or define a calibrated bandwidth. No routes, firewall rules or interfaces are changed.

## Separately hosted or namespace runs

Use disposable hosts or already-provisioned namespaces with known permitted routes. Build the same revision on each host. Use the [workspace example](../examples/workspace/README.md) to provision restricted identities, independently trusted invitation issuers and explicit private CIDRs. Configure one operator-owned proxy with test authorization, a destination ACL and bounded resources. Record exact host, interface, address, route, shell commands and process limits.

Join C to A over direct TCP and B through the proxy. Verify B discovers C and exchange direct messages and acknowledged operations. Interrupt only the synthetic proxy or its authorized test tunnel, retain C, re-enable the route and retry the same operation ID. Close A and rejoin B through C with persistent identity. Record observed paths, receipt counts, recovery time, resource samples and post-close baselines. Keep writable data under temporary directories.

For actual packet impairment, use dedicated disposable interfaces, verified tools, predeclared loss/delay/rate settings and packet counters. Never change shared host firewall or network configuration. Mark unexecuted network namespaces, host pairs and WAN scenarios NOT RUN. Same-host address tests and stream faults do not establish packet-loss or internet qualification.
