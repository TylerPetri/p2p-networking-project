#!/usr/bin/env python3
"""Qualify workspace file transfer using real CLI processes and synthetic files."""
import argparse
import contextlib
import hashlib
import json
from pathlib import Path
import secrets
import socket
import subprocess
import tempfile
import sys
import threading
import time

sys.dont_write_bytecode = True

from check_workspace_connectivity import Peer, ROOT, endpoint


class StalledBulk:
    """One TCP passthrough; pause the forward stream inside the second chunk."""
    def __init__(self, address, stack):
        self.limit = 90_000
        self.listener = socket.create_server(("127.0.0.1", 0))
        self.listener.settimeout(12)
        self.address = endpoint(*self.listener.getsockname())
        self.paused = threading.Event()
        self.release = threading.Event()
        self.finished = threading.Event()
        self.error = None
        host, port = address.rsplit(":", 1)

        def reverse(a, b):
            try:
                while data := a.recv(8192):
                    b.sendall(data)
            except OSError:
                pass

        def copy():
            try:
                with self.listener, self.listener.accept()[0] as downstream, socket.create_connection((host, int(port)), 3) as upstream:
                    downstream.settimeout(10)
                    upstream.settimeout(10)
                    thread = threading.Thread(target=reverse, args=(upstream, downstream), daemon=True)
                    thread.start()
                    remaining = self.limit
                    while remaining:
                        data = downstream.recv(min(remaining, 8192))
                        if not data:
                            raise RuntimeError("bulk stream ended before reaching stall")
                        upstream.sendall(data)
                        remaining -= len(data)
                    self.paused.set()
                    self.release.wait(timeout=15)
                    for sock in (upstream, downstream):
                        with contextlib.suppress(OSError):
                            sock.shutdown(socket.SHUT_RDWR)
                    thread.join(3)
            except (OSError, RuntimeError) as err:
                self.error = err
            finally:
                self.finished.set()

        threading.Thread(target=copy, daemon=True).start()
        stack.callback(self.stop)

    def stop(self):
        self.release.set()
        self.listener.close()
        if not self.finished.wait(4):
            raise RuntimeError("bulk relay did not close")


def poll(peer, action, predicate, **values):
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        state = peer.call(action, allow_error=True, **values)
        if predicate(state):
            return state
        time.sleep(.025)
    raise RuntimeError(f"condition not reached: {state}")


def fd_count(peer):
    try:
        return len(list(Path(f"/proc/{peer.process.pid}/fd").iterdir()))
    except OSError:
        return None


def run(args):
    with tempfile.TemporaryDirectory(prefix="workspace-file-") as temp, contextlib.ExitStack() as stack:
        directory = Path(temp)
        binary = directory / "workspace"
        subprocess.run(["go", "build", "-race", "-o", binary, "./examples/workspace"], check=True, cwd=ROOT)
        names = ["tx", "rx"] if args.two_device else ["tx", "rx", "third"]
        ids = {name: json.loads(subprocess.check_output(
            [binary, "-print-identity", "-identity", directory / f"{name}.identity"])) for name in names}
        members = {item["peer"]: item["signer"] for item in ids.values()}
        allowed = {item["peer"]: True for item in ids.values()}
        network = secrets.token_hex(32)
        scopes = list(dict.fromkeys([args.sender_host+"/32", args.receiver_host+"/32"]))
        transfer_id = secrets.token_hex(16)

        def launch(name, host, *, receiver=False, routes=None, granted=allowed, bulk_port=0):
            return Peer(binary, directory, name, {
                "Network": network, "Bind": endpoint(host, 0), "SourceIP": host, "Members": members,
                "DiscoveryCIDRs": scopes, "InvitationCIDRs": scopes,
                "TransferDir": str(directory / f"{name}-files"),
                "TransferMembers": granted,
                "BulkBind": endpoint(host, bulk_port) if receiver else "",
                "BulkPeers": routes,
            }, stack)

        def join(client, server, name):
            response = client.call("join", Invite=server.call("invite")["link"], Issuer=ids[name]["signer"])
            if response["connected"] != 1:
                raise RuntimeError(response)

        receiver = launch("rx", args.receiver_host, receiver=True)
        relay = StalledBulk(receiver.ready["bulk"], stack)
        sender = launch("tx", args.sender_host, routes={ids["rx"]["peer"]: relay.address})
        join(sender, receiver, "rx")
        healthy = None
        if not args.two_device:
            healthy = launch("third", args.sender_host)
            join(sender, healthy, "third")
        source = directory / "source.bin"
        source.write_bytes(bytes(range(256))*2048)
        sha = hashlib.sha256(source.read_bytes()).hexdigest()
        idle_fds = [fd_count(sender), fd_count(receiver)]
        sender.call("transfer-start", Peer=ids["rx"]["peer"], Path=str(source), ID=transfer_id)
        if not relay.paused.wait(10):
            raise RuntimeError(f"bulk did not pause: {relay.error}")
        checkpoint = poll(receiver, "transfer-received", lambda result: result.get("next") == 1, ID=transfer_id)
        if checkpoint["complete"]:
            raise RuntimeError(checkpoint)

        def control(target):
            started = time.monotonic()
            reply = sender.call("operation", Peer=ids[target]["peer"], ID=secrets.token_hex(16), Text="still responsive")
            if reply["reply"] != "ack: still responsive" or relay.release.is_set():
                raise RuntimeError(reply)
            return round((time.monotonic()-started)*1000, 3)

        latencies = {"stalled_receiver_ms": control("rx")}
        if healthy:
            latencies["healthy_third_peer_ms"] = control("third")
        stalled_fds = [fd_count(sender), fd_count(receiver)]
        sender.call("transfer-cancel", ID=transfer_id)
        canceled = poll(sender, "transfer-status", lambda result: result.get("running") is False, ID=transfer_id)
        if canceled["complete"]:
            raise RuntimeError("partial transfer reported complete")
        relay.stop()

        # Simulate abrupt process loss while preserving both private directories.
        for peer in (sender, receiver):
            peer.process.kill()
            peer.process.wait(timeout=4)
        denied = dict(allowed)
        denied.pop(ids["tx"]["peer"])
        receiver = launch("rx", args.receiver_host, receiver=True, granted=denied)
        bulk = receiver.ready["bulk"]
        sender = launch("tx", args.sender_host, routes={ids["rx"]["peer"]: bulk})
        join(sender, receiver, "rx")
        sender.call("transfer-resume", ID=transfer_id)
        rejected = poll(sender, "transfer-status", lambda result: result.get("running") is False, ID=transfer_id)
        if rejected.get("error") != "transfer permission denied":
            raise RuntimeError(rejected)
        retained = receiver.call("transfer-received", ID=transfer_id)
        if retained["next"] != checkpoint["next"] or retained["complete"]:
            raise RuntimeError(retained)
        receiver.stop()
        poll(sender, "status", lambda result: all(p["ID"] != ids["rx"]["peer"] for p in (result.get("peers") or [])))
        receiver = launch("rx", args.receiver_host, receiver=True, bulk_port=int(bulk.rsplit(":", 1)[1]))
        join(sender, receiver, "rx")
        sender.call("transfer-resume", ID=transfer_id)
        finished = poll(sender, "transfer-status", lambda result: result.get("running") is False, ID=transfer_id)
        if not finished["complete"]:
            raise RuntimeError(finished)
        received = receiver.call("transfer-received", ID=transfer_id)
        if not received["complete"] or received["next"] != 8 or received["digest"] != sha:
            raise RuntimeError(received)
        if hashlib.sha256(Path(received["file"]).read_bytes()).hexdigest() != sha:
            raise RuntimeError("disk digest mismatch")
        fd_after = [fd_count(sender), fd_count(receiver)]
        sender.stop()
        receiver.stop()
        if healthy:
            healthy.stop()
        print(json.dumps({
            "result": "PASS", "topology": "independent processes on one OS host",
            "bind": [args.sender_host, args.receiver_host], "initial_devices": len(names),
            "file_bytes": source.stat().st_size, "chunk_bytes": 65536, "verified_chunks_at_restart": retained["next"],
            "final_digest": sha, "relay_pause_after_wire_bytes": relay.limit,
            "control_ms_while_bulk_stalled": latencies, "fd_sender_receiver_idle": idle_fds,
            "fd_sender_receiver_stalled": stalled_fds, "fd_restarted_sender_receiver_after_transfer": fd_after,
            "canceled_before_restart": True, "sender_and_receiver_restarted": True,
            "resume_after_revocation_denied": True, "closed_cli_processes": True, "packet_impairment": "NOT RUN",
        }, sort_keys=True))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--two-device", action="store_true")
    parser.add_argument("--sender-host", default="127.0.0.1")
    parser.add_argument("--receiver-host", default="127.0.0.1")
    run(parser.parse_args())
