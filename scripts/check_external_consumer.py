#!/usr/bin/env python3
"""Fresh public SDK consumer. Default: local replace. --version REV: remote, no replace.

Neither mode tags or deploys anything; engine peers use loopback only.
"""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
MODULE = "github.com/TylerPetri/p2p-networking-project"
SOURCE = r'''package main
import (
 "context"
 "encoding/hex"
 "errors"
 "fmt"
 "io"
 "net"
 "runtime"
 "time"
 "github.com/TylerPetri/p2p-networking-project/engine"
)
func check(err error) { if err != nil { panic(err) } }
func main() {
 ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
 defer stop()
 id, err := engine.NewNetworkID(); check(err)
 alice, err := engine.GenerateIdentity(); check(err)
 bob, err := engine.GenerateIdentity(); check(err)
 a, err := engine.New(engine.Config{NetworkID:id, Application:"external-consumer", Identity:alice, LANDiscovery:runtime.GOOS=="windows"}); check(err)
 defer a.Close()
 check(a.Start(ctx))
 if runtime.GOOS == "windows" {
  select {
  case ev := <-a.Events():
   if ev.Type != engine.EventDiscoveryError || ev.Error != "UDP LAN discovery is not supported on this platform" {
    panic(fmt.Sprint("expected unsupported LAN discovery event: ", ev))
   }
  case <-ctx.Done(): panic(ctx.Err())
  }
  fmt.Println("PASS Windows reports unsupported UDP LAN discovery")
 }
 inv, err := a.Invitation(nil,time.Time{}); check(err)
 text, err := inv.Encode(); check(err)
 parsed, err := engine.ParseInvitation(text); check(err)
 if parsed.Bootstraps[0].PeerID != a.PeerID() || parsed.Bootstraps[0].SigningID != a.SigningID() {
  panic("invitation identity mismatch")
 }
 b, err := engine.New(engine.Config{NetworkID:parsed.NetworkID, Application:"external-consumer", Identity:bob}); check(err)
 defer b.Close()
 check(b.Start(ctx))
 if _,err = b.Join(ctx,parsed,engine.JoinOptions{}); !errors.Is(err,engine.ErrInvalidInvitation) {
  panic("local scope not enforced")
 }
 opts := engine.JoinOptions{AllowedCIDRs:[]string{"127.0.0.1/32"}}
 bad := parsed
 bad.Bootstraps = append([]engine.BootstrapPeer(nil), parsed.Bootstraps...)
 bad.Bootstraps[0].SigningID = b.SigningID()
 if _,err = b.Join(ctx,bad,opts); !errors.Is(err,engine.ErrBootstrapUnavailable) {
  panic("substituted signing pin accepted")
 }
 result,err := b.Join(ctx,parsed,opts); check(err)
 if len(result.Connected) != 1 { panic("join incomplete") }
 check(b.Send(ctx,a.PeerID(),"test",[]byte("independent")))
 select {
 case m := <-a.Messages():
  if m.Topic != "test" || string(m.Data) != "independent" || hex.EncodeToString(m.SigningKey) != b.SigningID() {
   panic("authenticated delivery mismatch")
  }
 case <-ctx.Done(): panic(ctx.Err())
 }
 checkBulk(ctx,id,alice,bob)
 addresses := []string{a.Address(), b.Address()}
 check(b.Close())
 check(b.Close())
 if err = b.Start(ctx); !errors.Is(err,engine.ErrClosed) { panic("closed instance restarted") }
 check(a.Close())
 for _,addr := range addresses {
  listener,err := net.Listen("tcp",addr); check(err); check(listener.Close())
 }
 fmt.Println("PASS pinned invitation, substitution denial, authenticated delivery and clean shutdown")
}
func checkBulk(ctx context.Context, network string, alice, bob *engine.Identity) {
 listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP:net.IPv4(127,0,0,1)}); check(err)
 defer listener.Close()
 life, cancel := context.WithCancel(ctx)
 defer cancel()
 server := engine.StreamConfig{Identity:alice, NetworkID:network, Application:"external-consumer", Protocol:"bulk-v1", Timeout:5*time.Second}
 client := server
 client.Identity = bob
 expectedClient := engine.StreamPeer{PeerID:bob.PeerID(), SigningID:bob.SigningID()}
 expectedServer := engine.StreamPeer{PeerID:alice.PeerID(), SigningID:alice.SigningID()}
 done := make(chan error, 1)
 request, reply := "bulk-request", "bulk-response"
 go func() {
  done <- engine.ServeStreams(life, listener, server, 2,
   func(peer engine.StreamPeer) bool { return peer == expectedClient },
   func(_ context.Context, _ engine.StreamPeer, stream io.ReadWriteCloser) {
    received := make([]byte,len(request))
    _, err := io.ReadFull(stream,received); check(err)
    if string(received) != request { panic("bulk request mismatch") }
    n, err := io.WriteString(stream,reply); check(err)
    if n != len(reply) { panic("short bulk reply") }
   })
 }()
 stream,err := engine.DialStream(ctx,listener.Addr().String(),client,expectedServer); check(err)
 defer stream.Close()
 n,err := io.WriteString(stream,request); check(err)
 if n != len(request) { panic("short bulk request") }
 received := make([]byte,len(reply))
 _,err = io.ReadFull(stream,received); check(err)
 if string(received) != reply { panic("bulk reply mismatch") }
 check(stream.Close())
 cancel()
 select {
 case err := <-done: check(err)
 case <-ctx.Done(): panic(ctx.Err())
 }
 fmt.Println("PASS authenticated bidirectional bulk transfer")
}
'''


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", help="remote commit, pseudo-version or tag; no local replace")
    parser.add_argument("--sdk-only", action="store_true", help="run SDK consumer without CGO/race or installing Park")
    parser.add_argument("--build-only", action="store_true", help="compile the SDK consumer without running it")
    args = parser.parse_args()
    minimum = re.search(r"(?m)^go (\S+)$", (ROOT / "go.mod").read_text()).group(1)
    with tempfile.TemporaryDirectory(prefix="p2p-external-consumer-") as temp:
        p = Path(temp)
        env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local")
        mod = f"module example/engine-consumer\n\ngo {minimum}\n"
        if args.version:
            env["GOMODCACHE"] = str(p / "module-cache")
        else:
            mod += f"\nrequire {MODULE} v0.0.0\nreplace {MODULE} => {json.dumps(str(ROOT))}\n"
        (p / "go.mod").write_text(mod)
        (p / "main.go").write_text(SOURCE)
        if args.version:
            subprocess.run(["go", "get", f"{MODULE}@{args.version}"], cwd=p, env=env, check=True)
        subprocess.run(["go", "mod", "tidy"], cwd=p, env=env, check=True)
        metadata = json.loads(subprocess.check_output(
            ["go", "list", "-m", "-json", MODULE], cwd=p, env=env, text=True))
        if args.version and ("Replace" in metadata or "replace " in (p / "go.mod").read_text()):
            raise SystemExit("remote verification must not use replace")
        if args.build_only:
            subprocess.run(["go", "build", "."], cwd=p, env=env, check=True)
        else:
            command = ["go", "run"] + ([] if args.sdk_only else ["-race"]) + ["."]
            subprocess.run(command, cwd=p, env=env, check=True)
        if args.version and not (args.sdk_only or args.build_only):
            env["GOBIN"] = str(p / "bin")
            subprocess.run(["go", "install", f"{MODULE}/cmd/park-node@{metadata['Version']}"],
                           cwd=p, env=env, check=True)
            subprocess.run([str(p / "bin" / "park-node"), "-h"],
                           cwd=p, env=env, check=True, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL)
        print(json.dumps({"mode": "remote" if args.version else "local-replace",
                          "query": args.version, "module": metadata["Path"],
                          "version": metadata["Version"], "sum": metadata.get("Sum"),
                          "replace": "Replace" in metadata}, sort_keys=True), flush=True)


if __name__ == "__main__":
    main()
