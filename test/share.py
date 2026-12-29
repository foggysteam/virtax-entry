# Two virtax workers share a storage pool, and one of them has been handed only little of it. When that is used up, all that its machines
# write waits without end, however much the other worker has left. So a move has to look at the worker that its machine is on.
# Runs as root on the old host, after SHARED=72 test/cluster-up.sh: virtax hands the pool out in pieces of 64 GiB, and the last is smaller.
#   share.py [--transplant PATH]
import argparse, json, os, signal, subprocess, sys, time

from moves import World, drop, here, sh

p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
a = p.parse_args()
wrong = []


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def vx(command, runs=""):
    return json.loads(sh(f"vx {command} --json {runs}"))


def room(worker):
    """How many GiB its machines can still write before they wait. The rule is virtax's own: worker/bin/src/state.rs, place_for and kept."""
    all, used = 0, 0
    for v in vx("cluster pool")["volumes"]:
        mine = [by for by in v["by"] if by["node"] == worker]
        all += v["size"] - v["handed"] + sum(by["handed"] for by in mine)
        used += sum(by["used"] for by in mine)
    return (all - used - min(max(all // 20, 64 << 30), all // 4)) / 2**30


def settled(worker):
    """Waits until nothing is written there any more."""
    last, since = room(worker), time.monotonic()
    end = since + 400
    while time.monotonic() - since < 10:
        if time.monotonic() > end:
            raise SystemExit("somebody has been writing for minutes")
        time.sleep(1)
        if abs((now := room(worker)) - last) > 0.01:
            last, since = now, time.monotonic()
    return last


def fill(name, leave):
    """A machine on the small worker that writes until so many GiB are left there."""
    disk = vx(f"disk from-image docker.io/library/python:3.13-alpine --name {name}")["id"]
    sh(f"vx disk wait {disk}")
    machine = vx(f"machine create {disk} --name {name} --wait", "-- sleep infinity")
    if vx(f"machine get {machine['id']}")["on"] != small:
        raise SystemExit(f"{name} is on the wrong worker")
    for _ in range(20):  # in steps, because its file system writes for itself too
        more = settled(small) - leave
        if more < 0.03:
            break
        sh(f"vx machine exec {machine['id']} --no-terminal -- sh -c 'dd if=/dev/urandom bs=1M count={max(int(more * 1024 * 0.9), 8)} conv=fsync >> /fill 2>/dev/null'")
    return machine["id"]


def left():
    return [m["name"] for m in vx("machine list")["machines"] if m["name"].startswith("ledger")] + json.loads(sh(f"{a.transplant} status"))


def goes_on(world):
    last = world.end()
    check(not last["wrong"] and last["last"] == os.uname().release and last["longest_ms"] < 2000, f"the original goes on: {last['answered']} requests, longest wait {last['longest_ms']} ms, {last['wrong'] or 'none lost'}")


share = {by["node"]: by["handed"] / 2**30 for v in vx("cluster pool")["volumes"] for by in v["by"]}
small, large = sorted(share, key=share.get)
check(share[small] < 10 and share[large] > 60, f"the pool is handed out: {share}")

# virtax puts new machines on the small one now.
sh(f"vx node exclude {large}")
world = World()
r = subprocess.run([a.transplant, "move", "ledger", "--rehearse"], capture_output=True, text=True)
check(r.returncode == 0, f"while {small} has {room(small):.1f} GiB of room, a move onto it goes through {r.stderr if r.returncode else ''}")

near = fill("near", 0.15)
print(f"now {small} has {room(small):.2f} GiB of room, and {large} has {room(large):.1f}", flush=True)
began = time.monotonic()
r = subprocess.run([a.transplant, "move", "ledger"], capture_output=True, text=True)
took = time.monotonic() - began
check(r.returncode == 1 and "too little room" in r.stderr and f"on {small}" in r.stderr and not left(), f"a move onto {small} ends before it copies anything, after {took:.0f} s, and nothing is left of it: {r.stderr.strip().splitlines()[-1]} {left()}")

# Once the move has begun, somebody else takes the room.
drop(near)
print(f"{small} has {settled(small):.2f} GiB of room again", flush=True)
move = subprocess.Popen([a.transplant, "move", "ledger"], env=dict(os.environ, TRANSPLANT_WORKER="1", TRANSPLANT_HALT="prepare:after"), stderr=subprocess.PIPE, text=True)
while open(f"/proc/{move.pid}/stat").read().rsplit(")", 1)[1].split()[0] != "T":
    if move.poll() is not None:
        raise SystemExit(f"the move did not get as far as its files: {move.communicate()[1]}")
    time.sleep(0.02)
near = fill("near", 0.15)
print(f"during a move, {small} has {room(small):.2f} GiB of room, and {large} has {room(large):.1f}", flush=True)
began = time.monotonic()
os.kill(move.pid, signal.SIGCONT)
said = move.communicate()[1].strip().splitlines()[-1]
took = time.monotonic() - began
check(move.returncode == 1 and "too little room" in said and f"on {small}" in said and took < 60 and not left(), f"the move ends by itself {took:.0f} s after it could go on, and nothing is left of it: {said} {left()}")
goes_on(world)

# The same container, and the other worker.
sh(f"vx node include {large}; vx node exclude {small}")
world = World()
r = subprocess.run([a.transplant, "move", "ledger", "--json"], capture_output=True, text=True)
last = world.end()
machine = json.loads(r.stdout)["machine"] if r.returncode == 0 else ""
check(r.returncode == 0 and vx(f"machine get {machine}")["on"] == large and not last["wrong"] and last["last"] != os.uname().release, f"onto {large} it moves meanwhile: {last['answered']} requests, longest wait {last['longest_ms']} ms, {last['wrong'] or 'none lost'} {r.stderr if r.returncode else ''}")
sh(f"vx node include {small}")
if machine:
    sh(f"{a.transplant} forget ledger --yes")
    drop(machine)
drop(near)
sh("docker rm -f ledger", check=False)
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
