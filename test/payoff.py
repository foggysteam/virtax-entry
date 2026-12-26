# What a container gets from having moved into a machine: it is moved under load, then forked, hibernated and rolled back.
# The program under test keeps everything in memory, so only the memory itself can give the answers that are checked here.
# Runs as root on the old host, be it a virtax worker or not.   payoff.py [--forks 2] [--asleep 5] [--transplant PATH]
import argparse, json, os, socket, subprocess, sys, time

from moves import World, drop, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--forks", type=int, default=2)
p.add_argument("--asleep", type=float, default=5)
a = p.parse_args()
a.flags, wrong = [], []


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def vx(command):
    out = sh(f"vx {command} --json")
    return json.loads(out) if out else None


def timed(command):
    began = time.monotonic()
    return vx(command), time.monotonic() - began


class Asker:
    """One connection. Says how often this program was asked on it, how often in all, and which program it is. With probes,
    it makes sure every second that the other side is there, as Docker's proxy does every 15 seconds."""

    def __init__(self, address, outside=False, probes=False):
        # From outside this host it is a process of its own, because the network namespace is another one.
        code = ("import socket, sys\nhost, _, port = sys.argv[1].partition(':'); s = socket.create_connection((host, int(port or 7000)), 10); s.settimeout(30); f = s.makefile('r'); s.sendall(b'ask\\n'); print('open', flush=True)\n"
                f"for option in {[(1, 9, 1), (6, 4, 1), (6, 5, 1), (6, 6, 100)] if probes else []}: s.setsockopt(*option)\n"
                "for line in sys.stdin:\n  try:\n    s.sendall(line.encode()); print(f.readline().strip() or 'closed', flush=True)\n  except OSError as e:\n    print('broken', e, flush=True)\n")
        self.p = subprocess.Popen([*(["ip", "netns", "exec", "outside"] if outside else []), "python3", "-u", "-c", code, address],
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
        self.open = self.p.stdout.readline().strip() == "open"

    def ask(self, n=1):
        try:
            self.p.stdin.write(f"{n}\n")
            self.p.stdin.flush()
        except OSError:
            return {"error": "not open"}
        f = self.p.stdout.readline().split()
        return {"here": int(f[1]), "total": int(f[2]), "secret": f[3], "kernel": f[4]} if len(f) == 6 else {"error": " ".join(f)}


def make(point, name, address=""):
    """A machine from a point: a copy of its boot disk, and its memory."""
    began = time.monotonic()
    boot = next(d["disk"] for d in vx(f"point get {point}")["disks"] if d["name"] == "boot")
    disk = vx(f"disk copy {boot} --name {name}")["id"]
    sh(f"vx disk wait {disk}")
    m = vx(f"machine create {disk} --point {point} --name {name} --net eth0={network}{address} --wait")["id"]
    return m, time.monotonic() - began


def address_of(machine):
    def find(v):
        if isinstance(v, dict):
            if isinstance(v.get("address"), str) and v["address"].count(".") == 3:
                return v["address"].split("/")[0]
            v = list(v.values())
        return next((x for x in map(find, v) if x), None) if isinstance(v, list) else None
    return find(vx(f"machine get {machine}"))


def ways(machine):
    """The public ports that lead to it."""
    return vx(f"port list --machine {machine}")["ports"]


def reach(m):
    """Where this host reaches the program in a fork. Only a virtax worker has a route to machines. Others take a public port, as transplant did."""
    address = address_of(m)
    if " dev virtax" in sh(f"ip route get {address}"):
        return address
    taken = ways(machine)[0]
    port = vx(f"port allocate {taken['range']} tcp --to {m}:eth0:7000 --from {taken['from'][0]}")
    return f"{port['address']}:{port['port']}"


OUTSIDE = "192.0.2.1"
# From within the container's own network, found by its program.
INTERNET = 'for p in /proc/[0-9]*; do grep -qs "ledger[.]py" $p/cmdline && exec nsenter --net=$p/ns/net timeout 5 bash -c "exec 3<>/dev/tcp/1.1.1.1/443 && echo reached"; done; echo no such program here'
world = World()
before = Asker(OUTSIDE, outside=True)
first = before.ask()
quiet = Asker(OUTSIDE, outside=True, probes=True)
quiet.ask()
r = subprocess.run([a.transplant, "move", "ledger", "--json"], capture_output=True, text=True)
if r.returncode:
    raise SystemExit(r.stderr)
moved = json.loads(r.stdout)
machine, home = moved["machine"], moved["address"]
network = next(n["id"] for n in vx("network list")["networks"] if n["name"] == "transplant")
now = before.ask(2)
check(now.get("secret") == first["secret"] and now["here"] == 2 and now["kernel"] != first["kernel"], f"moved in {moved['held_ms']:.0f} ms held still: the same program, on kernel {now.get('kernel')}")

# Fork.
world.say("mark")
point, capture = timed(f"machine capture {machine} --name ledger-point")
point = point["id"]
sh(f"vx point wait {point}")
time.sleep(1)
seen = world.say("look")
check(not seen["wrong"], f"captured a point in {1000 * capture:.0f} ms, and the longest that a client waited was {seen['longest_ms']} ms")
forks, at_point = [], None
for i in range(a.forks):
    m, took = make(point, f"ledger-fork-{i + 1}")
    where = reach(m)
    asker, got = None, {}
    for _ in range(50):
        asker = Asker(where)
        got = asker.ask() if asker.open else {}
        if "total" in got:
            break
        time.sleep(0.1)
    again = asker.ask(2)
    good = got.get("secret") == first["secret"] and got["here"] == 1 and again.get("total") == got["total"] + 1
    check(good, f"fork {i + 1} at {where} runs {took:.1f} s after it was asked for: the same program, {got.get('total')} requests in its memory, and it counts on by itself: {again.get('total')}")
    at_point = at_point or got.get("total")
    out = sh(f"vx machine exec {m} --no-terminal -- bash -c '{INTERNET}' 2>&1", check=False)
    check("reached" in out, f"fork {i + 1} opens a connection to the internet by itself: {out[-120:]}")
    forks.append(m)
time.sleep(1)
seen = world.say("look")
check(not seen["wrong"] and seen["waiting_ms"] < 1000, f"the clients never noticed the forks: longest wait {seen['longest_ms']} ms")
for m in forks:
    drop(a, m)

# Hibernate.
world.say("mark")
_, down = timed(f"machine hibernate {machine} --wait")
time.sleep(a.asleep)
asleep = vx(f"machine get {machine}")
_, up = timed(f"machine wake {machine} --wait")
time.sleep(2)
seen = world.say("slept")
check(seen["waiting_ms"] < 1000 and not seen["wrong"], f"hibernated ({down:.1f} s) for {a.asleep:.0f} s and woken ({up:.1f} s): every connection goes on, longest wait {seen['longest_ms']} ms. {seen['wrong'] or ''}")
now = before.ask(3)
check(now.get("here") == 3 and now.get("secret") == first["secret"], f"a connection from before the move, through both: {now}")
last = world.end(others=4)  # three times on one connection and once on the other
check(not last["wrong"], f"after the fork and the hibernation: {last['answered']} requests answered, none lost or repeated, {last['opened']} new connections, none refused. {last['wrong'] or ''}")

# Roll back.
late = Asker(OUTSIDE, outside=True)
latest = late.ask()
lead = ways(machine)
began = time.monotonic()
sh(f"vx machine stop {machine} --force --wait; vx machine remove {machine} --disks all")
machine, took = make(point, "ledger-back", f":{home}")
for port in lead:
    vx(f"port route {port['id']} --to {machine}:eth0:{port['to']['port']}")
got = {}
for _ in range(50):
    fresh = Asker(OUTSIDE, outside=True)
    got = fresh.ask() if fresh.open else {}
    if "total" in got:
        break
    time.sleep(0.1)
took = time.monotonic() - began
check(got.get("secret") == first["secret"] and at_point is not None and got["total"] <= at_point + 5 < latest["total"],
      f"rolled back in {took:.1f} s: it had counted {latest.get('total')}, and through the same address it now says {got.get('total')} (the point: {at_point})")
began = time.monotonic()
now = quiet.ask(2)
took = time.monotonic() - began
check(now.get("here") == 2 and now.get("secret") == first["secret"] and took < 2, f"a connection from before the move, not used since the point, goes on after {took:.1f} s: {now}")
print("      one that was used since:", before.ask(4), "and one opened since:", late.ask(2), flush=True)
state = json.loads(sh(f"{a.transplant} status"))
check(state[0]["Owner"] == "moved" and not state[0].get("CopyError"), f"transplant status: {state[0]}")
drop(a, machine)
sh(f"vx point remove {point}; {a.transplant} forget ledger; docker rm -f ledger", check=False)
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
