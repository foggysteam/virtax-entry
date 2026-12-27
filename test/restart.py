# What must hold when the old host's own services start again after a move, or all of it does. The service that transplant
# watch --install makes has to lead to the copy again, by itself: from outside, from this host, and while the copy sleeps.
# Three parts, because this host restarts between them. Runs as root on the old host.
#   restart.py services [--transplant PATH]   Docker starts again, and the watcher is killed; then this host restarts
#   restart.py asleep                         after that; then it falls asleep, and this host restarts once more
#   restart.py judge                          after that; removes everything again
import argparse, json, os, subprocess, sys, time

from moves import Asker, World, drop, outside, sh

p = argparse.ArgumentParser()
p.add_argument("part", choices=["services", "asleep", "judge"])
p.add_argument("--transplant", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "out", "transplant"))
p.add_argument("--flags", nargs="*", default=[])
a = p.parse_args()
KEPT, wrong = "/var/tmp/restart.json", []


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def transplant(words):
    r = subprocess.run([a.transplant, *words.split()], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit(f"transplant {words}: {r.stderr}")
    return json.loads(r.stdout) if r.stdout.startswith(("{", "[")) else r.stdout


def until(address, outside, seconds):
    """Asks on new connections until the copy answers. Returns the answer, and after how long it came."""
    began = time.monotonic()
    while True:
        asker = Asker(address, outside)
        got = asker.ask() if asker.open else {"error": "no connection"}
        if "total" in got or time.monotonic() - began > seconds:
            return got, time.monotonic() - began
        time.sleep(0.1)


def everywhere(what, secret, at_least, seconds=30):
    """The copy answers to all who could reach the original: other computers, and this host by each of its addresses."""
    for who, address, out in (("a client outside", "192.0.2.1", True), ("this host at its own address", "192.0.2.1", False), ("this host at 127.0.0.1", "127.0.0.1", False),
                              ("this host at the container's address", kept["address"], False)):
        got, took = until(address, out, seconds)
        check(got.get("secret") == secret and got["total"] > at_least, f"{what}, {who} is answered by the copy after {took:.1f} s: {got}")
        at_least = got.get("total", at_least)
    return at_least


def kept_out():
    return "timed out" in sh("ip netns exec outside python3 -c 'import socket; socket.create_connection((\"192.0.2.1\", 7000), 2, (\"192.0.2.3\", 0))' 2>&1", check=False)


def restart(total):
    kept["total"] = total
    with open(KEPT, "w") as f:
        json.dump(kept, f)
        f.flush()
        os.fsync(f.fileno())
    print(json.dumps({"failed": len(wrong)}), "This host restarts now", flush=True)
    sh("systemctl reboot")
    sys.exit(1 if wrong else 0)


if a.part == "services":
    # On Docker's own bridge each container gets the lowest address that is free. This one shall not get the first ones back.
    sh("docker rm -f low lower neighbour", check=False)
    sh("for n in low lower; do docker run -d --name $n python:3.13-alpine sleep 9999; done")
    world = World()
    world.end()
    sh("docker run -d --name neighbour --restart always python:3.13-alpine sleep 9999; docker rm -f low lower")
    # The administrator keeps somebody out. Docker leaves that chain to them.
    sh("ip -n outside addr add 192.0.2.3/24 dev eth0; iptables -F DOCKER-USER; iptables -A DOCKER-USER -s 192.0.2.3 -j DROP")
    check(kept_out(), "the firewall's own rules keep somebody out")
    asker = Asker(outside=True)
    first = asker.ask()
    address = sh("docker inspect -f '{{.NetworkSettings.Networks.bridge.IPAddress}}' ledger")
    moved = transplant(" ".join(["move ledger --json", *a.flags]))
    kept = {"secret": first["secret"], "address": address, "machine": moved["machine"], "kernel": asker.ask(2)["kernel"]}
    check(kept["kernel"] != first["kernel"], f"moved in {moved['held_ms']:.0f} ms held still")
    print(transplant("watch --install"), end="")
    check(sh("systemctl is-enabled transplant") == "enabled", "the service is there, and starts with this host")
    total = everywhere("after the move", first["secret"], first["total"])

    sh("systemctl restart docker")
    total = everywhere("after Docker has started again", first["secret"], total)
    check(kept_out(), "the firewall's own rules still keep somebody out")
    now = asker.ask(3)
    check(now.get("here") == 3 and now["secret"] == first["secret"], f"a connection from before the move goes on: {now}")

    transplant("sleep ledger")
    phase = json.loads(sh(f"vx machine get {kept['machine']} --json"))["phase"]
    sh("systemctl kill -s KILL transplant")
    began = time.monotonic()
    now = asker.ask(4)
    check(phase == "hibernated" and now.get("here") == 4 and now["secret"] == first["secret"], f"with the watcher killed while it sleeps, the next request is answered after {time.monotonic() - began:.1f} s: {now}")
    restart(now.get("total", total))

kept = json.load(open(KEPT))
outside()
total = everywhere(f"{open('/proc/uptime').read().split('.')[0]} s after this host has started", kept["secret"], kept["total"], 90)
state = transplant("status")[0]
check(state["Owner"] == "moved" and not state.get("Asleep"), f"transplant status: {state}")
check("true" not in sh("docker inspect -f '{{.State.Running}}' ledger"), "the original does not run beside the copy")
if a.part == "asleep":
    transplant("sleep ledger")
    restart(total)
sh("systemctl disable --now transplant; rm /etc/systemd/system/transplant.service; systemctl daemon-reload")
transplant("forget ledger --yes")
sh("docker rm -f neighbour; iptables -F DOCKER-USER", check=False)
drop(kept["machine"])
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
