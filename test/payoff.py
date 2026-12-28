# What a container gets from a machine: it is forked under load while it is still in Docker, then moved, forked again, put to
# sleep and taken back to a point, all by transplant's own commands. The program under test keeps everything in memory, so only the memory itself can
# give the answers that are checked here. Runs as root on the old host, be it a virtax worker or not.
#   payoff.py [--forks 2] [--asleep 5] [--transplant PATH]
import argparse, json, os, subprocess, sys, time

from moves import Asker, World, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--forks", type=int, default=2)
p.add_argument("--asleep", type=float, default=5)
a = p.parse_args()
wrong = []


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def transplant(words):
    began = time.monotonic()
    r = subprocess.run([a.transplant, *words.split()], capture_output=True, text=True)
    transplant.took, transplant.said = time.monotonic() - began, r.stderr.strip()
    if r.returncode:
        raise SystemExit(f"transplant {words}: {r.stderr}")
    return json.loads(r.stdout) if r.stdout.startswith(("{", "[")) else r.stdout


def phase():
    return json.loads(sh(f"vx machine get {transplant('status')[0]['MachineID']} --json"))["phase"]


def answered(host="192.0.2.1", outside=True, seconds=5):
    """Asks on a new connection until there is an answer."""
    for end in [time.monotonic() + seconds]:
        while True:
            asker = Asker(host, outside)
            got = asker.ask() if asker.open else {"error": "no connection"}
            if "total" in got or time.monotonic() > end:
                return asker, got
            time.sleep(0.1)


world = World()
before = Asker(outside=True)
first = before.ask()
quiet = [Asker(outside=True, probes=True) for _ in range(5)]
for q in quiet:
    q.ask()


def fork(words, kernel):
    """Forks it, and checks that each fork has its memory, goes on by itself and reaches the internet, or not. Returns where the memory was."""
    shut = "--no-internet" in words
    forks, at = transplant(f"fork ledger {words} --copies {a.forks} --json"), None
    check(len(forks) == a.forks, f"{len(forks)} forks run {transplant.took:.1f} s after they were asked for")
    for f in forks:
        asker, got = answered(f["ports"]["7000"], outside=False)
        again = asker.ask(2)
        good = got.get("secret") == first["secret"] and got["here"] == 1 and again.get("total") == got["total"] + 1 and got["kernel"] != kernel
        check(good, f"{f['name']} at {f['ports']['7000']}: the same program, {got.get('total')} requests in its memory, and it counts on by itself: {again.get('total')}")
        at = at or got.get("total")
        # From within the container's own network, found by its program.
        inside = 'for p in /proc/[0-9]*; do grep -qs "ledger[.]py" $p/cmdline && exec nsenter --net=$p/ns/net timeout 5 bash -c "exec 3<>/dev/tcp/1.1.1.1/443 && echo reached"; done; echo no such program here'
        out = sh(f"vx machine exec {f['machine']} --no-terminal -- bash -c '{inside}' 2>&1", check=False)
        check(("reached" in out) != shut and "no such" not in out, f"{f['name']} {'opens no connection to the internet, as asked' if shut else 'opens a connection to the internet by itself'}: {out[-120:]}")
        rules = [d["egress"] for d in json.loads(sh(f"vx machine get {f['machine']} --json"))["shape"]["devices"] if d["kind"] == "net"][0]
        first_out = kernel == first["kernel"] and "--point" not in words and f is forks[0]  # that one is made before it is a copy of anything
        check(rules is False if shut else rules is True if first_out else rules[0]["action"] == "deny" and rules[0]["protocol"] == "udp" and len(rules) == 1,
              f"what virtax lets out of {f['name']}: {rules}")
        wall = sh(f"vx machine exec {f['machine']} --no-terminal -- nft list table inet wall | grep -o 'packets [0-9]*'", check=False)
        transplant.held = getattr(transplant, "held", []) + [int(wall[8:] or -1)]
    transplant.state = transplant("status")
    transplant("drop ledger " + " ".join(f["name"] for f in forks))
    return at


# Out of Docker, while it stays there.
fork("--no-internet", first["kernel"])
fork("", first["kernel"])
check([(s["Owner"], len(s["Forks"])) for s in transplant.state] == [("original", a.forks)], "transplant status names the forks of a container that has not moved")
time.sleep(1)
seen = world.say("look")
now = before.ask()
check(not seen["wrong"] and now.get("kernel") == first["kernel"] and now["here"] == 2, f"the original goes on in Docker, and its clients waited {seen['longest_ms']} ms at most. {seen['wrong'] or ''}")
left = {kind: n for kind in ("machine", "point", "port") if (n := len(json.loads(sh(f"vx {kind} list --json"))[kind + "s"]))}
check(not left and "transplant_" not in sh("nft list tables"), f"with the forks gone, nothing is left: {left}")

world.say("mark")
moved = transplant("move ledger --json")
now = before.ask(3)
check(now.get("secret") == first["secret"] and now["here"] == 3 and now["kernel"] != first["kernel"], f"moved in {moved['held_ms']:.0f} ms held still: the same program, on kernel {now.get('kernel')}")

# A point, and forks of it.
world.say("mark")
transplant("point ledger noon")
time.sleep(1)
seen = world.say("look")
check(not seen["wrong"], f"took a point in {1000 * transplant.took:.0f} ms, and the longest that a client waited was {seen['longest_ms']} ms")
world.say("mark")
fork("--point noon", first["kernel"])
fork("--point noon --no-internet", first["kernel"])
time.sleep(1)
seen = world.say("look")
check(not seen["wrong"] and seen["waiting_ms"] < 1000, f"the clients never noticed the forks: longest wait {seen['longest_ms']} ms. The forks' own wall held back {[n for n in transplant.held if n >= 0]} packets for them, and {sh("nft list ruleset | grep 'udp dport.*counter packets' | grep -o 'packets [0-9]*'")[8:]} more came to this host and were dropped")

# Put to sleep in the middle of all the load, it has to wake at once.
world.say("mark")
transplant("sleep ledger --now")
time.sleep(4)
seen = world.say("slept")
check(seen["waiting_ms"] < 1000 and not seen["wrong"], f"put to sleep under load: every connection goes on, longest wait {seen['longest_ms']} ms. {seen['wrong'] or ''}")
last = world.end(others=3 + len(quiet))
check(not last["wrong"], f"after the forks and the sleep: {last['answered']} requests answered, none lost or repeated, {last['opened']} new connections, none refused. {last['wrong'] or ''}")

# Without load it sleeps on, though five clients ask every second whether it is still there.
time.sleep(1)
near = f"{transplant('status')[0]['Address']}:7000"
if "virtax" in sh(f"ip route get {near[:-5]}", check=False):
    straight = Asker(near)
    straight.ask()
    r = subprocess.run([a.transplant, "sleep", "ledger"], capture_output=True, text=True)
    check(r.returncode == 1 and "straight to its machine" in r.stderr, f"it does not sleep while somebody is connected who could not wake it: {r.stderr.strip()}")
    straight.p.kill()
    time.sleep(0.5)
transplant("sleep ledger")
said = transplant.said
time.sleep(a.asleep)
check(phase() == "hibernated", f"asleep for {a.asleep:.0f} s, while {len(quiet)} clients probed their connections every second: {said}")
began = time.monotonic()
now = quiet[0].ask(2)
took = time.monotonic() - began
check(now.get("here") == 2 and now.get("secret") == first["secret"] and took < 10, f"the next request woke it, on a connection from before the move, and was answered after {1000 * took:.0f} ms: {now}")
check(all(q.ask(2).get("here") == 2 for q in quiet[1:]), "the other connections go on too")

# By itself, when nobody needs it.
transplant("sleep ledger --after 3s")
for _ in range(60):
    time.sleep(0.5)
    if phase() == "hibernated":
        break
check(phase() == "hibernated", "after 3 s with nothing to do it sleeps by itself")
began = time.monotonic()
fresh, got = answered()
check(got.get("secret") == first["secret"], f"a new client woke it, and was answered after {1000 * (time.monotonic() - began):.0f} ms")
transplant("wake ledger")

# Somebody makes a machine of their own from this one, and keeps a copy of its disk, by hand, as virtax's pages show. virtax gives
# them the labels that transplant finds its own things by.
def theirs_are_there():
    return json.loads(sh(f"vx machine get {theirs} --json"))["phase"] == "running" and sh(f"vx disk get {kept} --json", check=False).startswith("{")


m = json.loads(sh(f"vx machine get {transplant('status')[0]['MachineID']} --json"))
network = next(d["network"] for d in m["shape"]["devices"] if d["kind"] == "net")
by_hand = json.loads(sh(f"vx machine capture {m['id']} --name by-hand --json"))["id"]
disk = sh(f"vx point wait {by_hand} >&2; vx disk copy $(vx point get {by_hand} --json | jq -r '.disks[] | select(.name == \"boot\") | .disk') --name theirs --json | jq -r .id")
theirs = json.loads(sh(f"vx disk wait {disk} >&2; vx machine create {disk} --point {by_hand} --name theirs --net eth0={network} --wait --json"))["id"]
kept = json.loads(sh(f"vx disk copy {next(d['disk'] for d in m['shape']['devices'] if d['name'] == 'boot')} --name theirs-too --json"))["id"]
labels = [json.loads(sh(f"vx {what} --json"))["labels"] for what in (f"machine get {theirs}", f"disk get {kept}")]
check(all(any(k.startswith("transplant") for k in l) for l in labels) and theirs_are_there(), f"a machine and a disk made from it by hand, which virtax gave its labels: {labels}")

# Back to a point. One connection is used after it, one is opened after it, and the others say nothing.
transplant("point ledger evening")
at_point = fresh.ask(2)["total"]
before.ask(3)
late = Asker(outside=True)
latest = late.ask()
began = time.monotonic()
transplant("back ledger evening")
took = time.monotonic() - began
new, got = answered()
check(got.get("total") == at_point, f"back in {took:.1f} s: it had counted {latest.get('total')}, and through the same address it now says {got.get('total')}. The point was at {at_point - 1}. {transplant.said}")
for name, asker in {"used since the point": before, "opened since the point": late, "used once more": fresh}.items():
    began = time.monotonic()
    heard = asker.hear()
    check("reset" in heard["error"], f"a connection {name} is told that it is over: {heard['error']}")
began = time.monotonic()
now = quiet[1].ask(3)
took = time.monotonic() - began
check(now.get("here") == 3 and now.get("secret") == first["secret"] and took < 1, f"a connection from before the move, not used since the point, goes on after {1000 * took:.0f} ms: {now}")
# And back again, for it was a mistake. A fork from there is as good as any, though nobody was let in at that moment. What the machine
# may send out stays as somebody has set it since.
at = fork("--point before-back-1", first["kernel"])
check(at == latest["total"] + 1, f"a fork of the moment before that has all that anybody was told: {at}")
machine = transplant("status")[0]["MachineID"]
sh(f"vx machine egress {machine} eth0 --rule 'deny 192.0.2.77/32 tcp 25' --rule 'allow 0.0.0.0/0'")
lets = lambda x: next(d["egress"] for d in json.loads(sh(f"vx machine get {x} --json"))["shape"]["devices"] if d["kind"] == "net")
had = lets(machine)
transplant("back ledger before-back-1")
new, got = answered()
check(got.get("total") == latest["total"] + 1, f"and back to the moment before that: it had counted {latest['total']}, and now says {got.get('total')}")
now = transplant("status")[0]
check(now["MachineID"] != machine and had == lets(now["MachineID"]) and len(had) == 2, f"what the machine may send out is as it was: {had}")
if "virtax" in sh(f"ip route get {now['Address']}", check=False):
    straight = Asker(f"{now['Address']}:7000").ask()
    check("total" in straight, f"and it lets those in who come straight to the machine: {straight}")

check(theirs_are_there() and now["MachineID"] != theirs, "going back twice has left alone what somebody made of it by hand")
sh(f"vx machine stop {theirs} --force --wait; vx machine remove {theirs} --disks all; vx disk remove {kept}; vx point remove {by_hand}")

state = transplant("status")
check(state[0]["Owner"] == "moved" and not state[0].get("CopyError") and not state[0].get("Forks"), f"transplant status: {state[0]}")
transplant("drop ledger " + " ".join(p["name"] for p in transplant("points ledger --json")))
mark = f"--label transplant-of={sh('docker inspect -f {{.Id}} ledger')[:12]} --json"
machine = state[0]["MachineID"]
transplant("forget ledger --yes")
sh(f"vx machine stop {machine} --force --wait; vx machine remove {machine} --disks all")
left = {kind: n for kind in ("machine", "disk", "point", "port") if (n := len(json.loads(sh(f"vx {kind} list {mark}"))[kind + "s"]))}
check(not left and "transplant_" not in sh("nft list tables") and not os.path.exists("/var/lib/transplant/" + mark[len("--label transplant-of="):][:12]), f"nothing is left of it: {left}")
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
