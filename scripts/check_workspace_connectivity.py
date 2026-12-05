#!/usr/bin/env python3
"""Run disposable workspace processes plus an exact-destination CONNECT fixture.

Bind only to addresses on the test host. This does not change routes or firewall
rules and does not contact any network endpoints outside the test.
"""
import argparse
import contextlib
import ipaddress
import json
from pathlib import Path
import queue
import secrets
import socket
import socketserver
import subprocess
import tempfile
import threading
import time

ROOT = Path(__file__).resolve().parents[1]


def endpoint(ip, port):
    return f"[{ip}]:{port}" if ipaddress.ip_address(ip).version == 6 else f"{ip}:{port}"


class TunnelFixture(socketserver.ThreadingTCPServer):
    daemon_threads = True

    def __init__(self, host, target, delay, chunk):
        self.address_family = socket.AF_INET6 if ipaddress.ip_address(host).version == 6 else socket.AF_INET
        self.target = target
        self.delay = delay
        self.chunk = chunk
        self.slots = threading.BoundedSemaphore(2)
        self.lock = threading.Lock()
        self.active = {}
        self.allowed = True
        self.opened = 0
        super().__init__((host, 0), TunnelHandler)

    def process_request(self, request, client_address):
        if not self.slots.acquire(blocking=False):
            self.shutdown_request(request)
            return
        try:
            super().process_request(request, client_address)
        except BaseException:
            self.slots.release()
            raise

    def process_request_thread(self, request, client_address):
        try:
            super().process_request_thread(request, client_address)
        finally:
            self.slots.release()

    @staticmethod
    def close_stream(stream):
        with contextlib.suppress(OSError):
            stream.shutdown(socket.SHUT_RDWR)
        stream.close()

    def interrupt(self):
        with self.lock:
            self.allowed = False
            for downstream, upstream in list(self.active.items()):
                self.close_stream(downstream)
                self.close_stream(upstream)


class TunnelHandler(socketserver.BaseRequestHandler):
    def handle(self):
        fixture = self.server
        downstream = self.request
        upstream = None
        try:
            downstream.settimeout(4)
            with downstream.makefile("rb") as reader:
                header = reader.readline(1024)
                while len(header) < 1024 and not header.endswith(b"\r\n\r\n"):
                    line = reader.readline(1024 - len(header))
                    if not line:
                        return
                    header += line
            target = endpoint(*fixture.target)
            configured = f"CONNECT {target} HTTP/1.1".encode()
            if header.split(b"\r\n", 1)[0] != configured:
                downstream.sendall(b"HTTP/1.1 403 Forbidden\r\n\r\n")
                return
            with fixture.lock:
                if not fixture.allowed:
                    downstream.sendall(b"HTTP/1.1 503 Unavailable\r\n\r\n")
                    return
                upstream = socket.create_connection(fixture.target, timeout=2)
                fixture.active[downstream] = upstream
                fixture.opened += 1
            downstream.sendall(b"HTTP/1.1 200 OK\r\n\r\n")
            downstream.settimeout(15)
            upstream.settimeout(15)

            def copy(from_stream, to_stream):
                try:
                    while data := from_stream.recv(fixture.chunk):
                        if fixture.delay:
                            time.sleep(fixture.delay)
                        to_stream.sendall(data)
                except OSError:
                    pass
                finally:
                    fixture.close_stream(to_stream)

            reverse = threading.Thread(target=copy, args=(upstream, downstream), daemon=True)
            reverse.start()
            copy(downstream, upstream)
            reverse.join(timeout=3)
        except OSError:
            pass
        finally:
            if upstream is not None:
                fixture.close_stream(upstream)
            with fixture.lock:
                fixture.active.pop(downstream, None)


class Peer:
    def __init__(self, binary, directory, name, values, stack):
        config = directory / f"{name}.json"
        config.write_text(json.dumps(values))
        self.log = (directory / f"{name}.stderr").open("w+")
        stack.callback(self.log.close)
        self.process = subprocess.Popen(
            [binary, "-identity", directory / f"{name}.identity", "-config", config],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.log, text=True, bufsize=1,
        )
        stack.callback(self.stop)
        self.events = queue.Queue()

        def collect():
            for line in self.process.stdout:
                self.events.put(json.loads(line))

        threading.Thread(target=collect, daemon=True).start()
        self.ready = self.wait("ready")

    def wait(self, kind):
        deadline = time.monotonic() + 12
        while time.monotonic() < deadline:
            try:
                event = self.events.get(timeout=1)
            except queue.Empty:
                if self.process.poll() is None:
                    continue
                self.log.seek(0)
                raise RuntimeError(f"workspace process exited: {self.log.read()}")
            if event.get("event") == kind:
                return event
        raise RuntimeError(f"timed out awaiting {kind}")

    def call(self, action, allow_error=False, **values):
        self.process.stdin.write(json.dumps({"Action": action, **values}) + "\n")
        self.process.stdin.flush()
        result = self.wait(action)
        if "error" in result and not allow_error:
            raise RuntimeError(result)
        return result

    def stop(self):
        if self.process.poll() is not None:
            return
        try:
            self.process.stdin.write('{"Action":"quit"}\n')
            self.process.stdin.flush()
            if self.process.wait(timeout=6) != 0:
                self.log.seek(0)
                raise RuntimeError(self.log.read())
        finally:
            if self.process.poll() is None:
                self.process.kill()
                self.process.wait(timeout=3)


def expect_path(peer, pid, expected):
    deadline = time.monotonic() + 8
    while time.monotonic() < deadline:
        status = peer.call("status")
        paths = status["paths"]
        if paths.get(pid) == expected:
            return status
        time.sleep(0.025)
    raise RuntimeError(f"expected path {expected}, last status {status}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bind-a", default="127.0.0.1")
    parser.add_argument("--bind-b", default="127.0.0.1")
    parser.add_argument("--bind-c", default="127.0.0.1")
    parser.add_argument("--stream-delay-ms", type=int, default=0)
    parser.add_argument("--stream-chunk", type=int, default=4096)
    args = parser.parse_args()
    hosts = [str(ipaddress.ip_address(host)) for host in (args.bind_a, args.bind_b, args.bind_c)]
    if any(ipaddress.ip_address(host).is_unspecified or ipaddress.ip_address(host).is_multicast for host in hosts):
        parser.error("use assigned, non-wildcard unicast addresses")
    if not 0 <= args.stream_delay_ms <= 100 or not 64 <= args.stream_chunk <= 16384:
        parser.error("stream controls outside fixture bounds")
    with tempfile.TemporaryDirectory(prefix="p2p-workspace-") as temp, contextlib.ExitStack() as stack:
        base = Path(temp)
        binary = base / "workspace"
        subprocess.run(["go", "build", "-race", "-o", binary, "./examples/workspace"], check=True, cwd=ROOT)
        ids = {
            name: json.loads(subprocess.check_output(
                [binary, "-identity", base / f"{name}.identity", "-print-identity"]
            ))
            for name in ("a", "b", "c")
        }
        members = {item["peer"]: item["signer"] for item in ids.values()}
        scopes = sorted({str(ipaddress.ip_network(host)) for host in hosts})
        nid = secrets.token_hex(32)

        def node(name, host, routes=None):
            return Peer(binary, base, name, dict(Network=nid, Bind=endpoint(host, 0), SourceIP=host, Members=members,
                        DiscoveryCIDRs=scopes, InvitationCIDRs=scopes, ProxyRoutes=routes), stack)

        a = node("a", hosts[0])
        c = node("c", hosts[2])
        a_port = int(a.ready["address"].rsplit(":", 1)[1])
        proxy = TunnelFixture("127.0.0.1", (hosts[0], a_port), args.stream_delay_ms / 1000, args.stream_chunk)
        stack.callback(proxy.server_close)
        worker = threading.Thread(target=proxy.serve_forever, daemon=True)
        worker.start()
        stack.callback(proxy.shutdown)
        stack.callback(proxy.interrupt)
        a_link = a.call("invite")["link"]

        def join(peer, link, issuer):
            result = peer.call("join", Invite=link, Issuer=issuer)
            if result["connected"] != 1 or result["failed"] != 0:
                raise RuntimeError(result)

        c_link = c.call("invite")["link"]
        join(c, a_link, ids["a"]["signer"])
        expect_path(c, ids["a"]["peer"], "tcp")
        route = {a.ready["address"]: endpoint("127.0.0.1", proxy.server_address[1])}
        b = node("b", hosts[1], route)
        join(b, a_link, ids["a"]["signer"])
        expect_path(b, ids["a"]["peer"], "http-connect")
        expect_path(b, ids["c"]["peer"], "tcp")
        b.call("send", Peer=ids["c"]["peer"], Text="authenticated direct message")
        msg = c.wait("message")
        if msg["peer"] != ids["b"]["peer"] or msg["text"] != "authenticated direct message":
            raise RuntimeError(msg)

        oid = secrets.token_hex(16)

        def operation(peer, target, identity, text):
            started = time.monotonic()
            result = peer.call("operation", Peer=ids[target]["peer"], ID=identity, Text=text)
            if result["reply"] != "ack: " + text:
                raise RuntimeError(result)
            return round((time.monotonic() - started) * 1000, 3)

        first = operation(b, "a", oid, "stable operation")
        proxy.interrupt()
        expect_path(b, ids["a"]["peer"], None)
        expect_path(b, ids["c"]["peer"], "tcp")
        with proxy.lock:
            proxy.allowed = True
        join(b, a_link, ids["a"]["signer"])
        expect_path(b, ids["a"]["peer"], "http-connect")
        retried = operation(b, "a", oid, "stable operation")
        conflict = b.call("operation", allow_error=True, Peer=ids["a"]["peer"], ID=oid, Text="different operation")
        if not conflict.get("uncertain"):
            raise RuntimeError(f"conflicting replay was acknowledged: {conflict}")
        with proxy.lock:
            tunnels = proxy.opened
        if tunnels < 2:
            raise RuntimeError("proxy fixture did not see both connections")

        a.stop()
        expect_path(b, ids["a"]["peer"], None)
        seed_failover = operation(b, "c", secrets.token_hex(16), "surviving peer")
        b.stop()
        expect_path(c, ids["b"]["peer"], None)
        b = node("b", hosts[1], route)
        if b.ready["peer"] != ids["b"]["peer"] or b.ready["signer"] != ids["b"]["signer"]:
            raise RuntimeError("persistent identity mismatch")
        join(b, c_link, ids["c"]["signer"])
        rejoin = operation(b, "c", secrets.token_hex(16), "after restart")
        b.stop()
        c.stop()
        end = time.monotonic() + 3
        while True:
            with proxy.lock:
                remaining = len(proxy.active)
            if remaining == 0:
                break
            if time.monotonic() > end:
                raise RuntimeError(f"{remaining} fixture tunnels remain")
            time.sleep(0.02)
        print(json.dumps(dict(result="PASS", topology="one host, independent OS processes",
                              bind_hosts=hosts, initial_live_peers=3, CONNECT_tunnels=tunnels,
                              direct_messages=1, acknowledged_operations=4, uncertain_conflicts=1,
                              open_fixture_tunnels_after_close=0, stream_delay_ms=args.stream_delay_ms,
                              stream_max_chunk=args.stream_chunk, operation_ms=[first,retried,seed_failover,rejoin],
                              packet_impairment="NOT RUN"), sort_keys=True))


if __name__ == "__main__":
    main()
