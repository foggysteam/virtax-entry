# virtax's storage pool is full, and writes of its machines wait without end. A move into such a virtax does not begin. If the pool
# fills up during a move, that gives up, says why, and leaves the original going on. Fills the pool for real, so it needs as much
# free disk as the pool has, and nobody else should use this virtax meanwhile. Runs as root on the old host.
#   full.py [--transplant PATH]
import argparse, json, os, signal, subprocess, sys, time

from moves import World, here, sh

p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
a = p.parse_args()
wrong = []


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def free():
    return min(m["poolFree"] for m in json.loads(sh("vx node list --json"))["members"] if "poolFree" in m) / 2**30


def filler(name, count, size="60G"):
    """A machine that writes so many MiB to its disk, or until it cannot."""
    disk = json.loads(sh(f"vx disk from-image docker.io/library/python:3.13-alpine --name {name} --json"))["id"]
    sh(f"vx disk wait {disk}" + (f"; vx disk grow {disk} {size}" if size else ""))
    machine = json.loads(sh(f"vx machine create {disk} --name {name} --json --wait -- sleep infinity"))["id"]
    sh(f"vx machine exec {machine} --no-terminal -- sh -c 'dd if=/dev/urandom of=/fill bs=1M count={count} >/dev/null 2>&1 &'")
    return machine, disk


def settled():
    """Waits until nothing is written any more."""
    last, since = free(), time.monotonic()
    end = since + 600
    while time.monotonic() - since < 15:
        if time.monotonic() > end:
            raise SystemExit("somebody has been writing for ten minutes")
        time.sleep(1)
        if abs((now := free()) - last) > 0.01:
            last, since = now, time.monotonic()
    return last


# The first move makes the disk that machines start from, and that is not what this is about.
world = World()
sh(f"{a.transplant} move ledger --rehearse")
world.end()

# A pool that is only short of room. What writes down a machine's memory would take the last of it, and then all that machines
# write waits without an end. So transplant does not begin with it, and the container goes on.
world = World()
sh(f"{a.transplant} move ledger")
point = json.loads(sh(f"{a.transplant} point ledger --json"))["name"]
kept = json.loads(sh("vx cluster pool --json"))["reserve"] / 2**30
near, near_disk = filler("full-near", 0, size=None)  # a larger file system would write a gigabyte about itself, in its own time
sh(f"vx machine exec {near} --no-terminal -- dd if=/dev/urandom of=/fill bs=1M count={int((free() - kept - 0.75) * 1024)} conv=fsync")
for _ in range(60):  # the container goes on writing, so this pool never comes to rest
    if (left := free()) < kept + 0.95:
        break
    time.sleep(1)
print(f"the pool is short of room: {left:.1f} GiB are left, and virtax keeps {kept:.1f} of them for what is new", flush=True)
world.say("mark")
for command in ("point ledger", "sleep ledger --now", "fork ledger", f"back ledger {point}"):
    began = time.monotonic()
    r = subprocess.run(["timeout", "60", a.transplant, *command.split()], capture_output=True, text=True)
    took = time.monotonic() - began
    check(r.returncode == 1 and "too little room" in r.stderr and took < 5, f"transplant {command}: {r.stderr.strip()} ({took:.1f} s)")
last = world.end()
check(not last["wrong"] and last["longest_ms"] < 1500, f"it goes on: {last['answered']} requests, longest wait {last['longest_ms']} ms, {last['wrong'] or 'none lost'}")
sh(f"timeout 120 vx machine stop {near} --force --wait && vx machine remove {near} && vx disk remove {near_disk}")
sh(f"docker rm -f ledger; {a.transplant} forget ledger --yes", check=False)
sh("for m in $(vx machine list --json | jq -r '.machines[] | select(.name | startswith(\"ledger\")) | .id'); do vx machine stop $m --force --wait; vx machine remove $m --disks all; done")
settled()

spare, spare_disk = filler("full-spare", 3000)
settled()
sh(f"vx machine stop {spare} --force --wait; vx machine remove {spare}")
full, full_disk = filler("full", int((settled() - kept - 2) * 1024))
settled()


def begun():
    """A move that has looked whether there is room, and waits before it copies the files."""
    move = subprocess.Popen([a.transplant, "move", "ledger"], env=dict(os.environ, TRANSPLANT_WORKER="1", TRANSPLANT_HALT="prepare:after"), stderr=subprocess.PIPE, text=True)
    while open(f"/proc/{move.pid}/stat").read().rsplit(")", 1)[1].split()[0] != "T":
        if move.poll() is not None:
            raise SystemExit(f"the move did not get as far as its files: {move.communicate()[1]}")
        time.sleep(0.02)
    return move


# During a move somebody else takes nearly all that is left. The move ends while there is still room, and leaves nothing.
world = World()
halted = begun()
more, more_disk = filler("full-more", int((settled() - kept - 0.1) * 1024), size=None)
left = settled()
print(f"the pool is nearly full: {left:.1f} GiB are left, and virtax keeps {kept:.1f} of them", flush=True)
began = time.monotonic()
os.kill(halted.pid, signal.SIGCONT)
said = halted.communicate()[1].strip().splitlines()[-1]
took = time.monotonic() - began
machines = [m["name"] for m in json.loads(sh("vx machine list --json"))["machines"] if m["name"].startswith("ledger")]
last = world.end()
check(halted.returncode == 1 and "too little room" in said and took < 30 and not machines and json.loads(sh(f"{a.transplant} status")) == [], f"the move ends before the pool is full, after {took:.0f} s, and nothing is left of it: {said} {machines}")
check(not last["wrong"] and last["last"] == os.uname().release and last["longest_ms"] < 1500, f"the original goes on: {last['answered']} requests, longest wait {last['longest_ms']} ms, {last['wrong'] or 'none lost'}")
sh(f"vx machine stop {more} --force --wait; vx machine remove {more}; vx disk remove {more_disk}")
settled()

# The same, but the pool is full before the move can see it.
world = World()
halted = begun()
sh(f"vx machine exec {full} --no-terminal -- sh -c 'dd if=/dev/urandom of=/more bs=1M count=999999 >/dev/null 2>&1 &'")
left = settled()
print(f"the pool is full: {left:.1f} GiB are left, and virtax keeps them for new disks", flush=True)
began = time.monotonic()
os.kill(halted.pid, signal.SIGCONT)
said = " | ".join(halted.communicate()[1].strip().splitlines()[-2:])
took = time.monotonic() - began
check(halted.returncode == 1 and "storage pool" in said and took < 180, f"the move gives up after {took:.0f} s: {said}")
began = time.monotonic()
r = subprocess.run([a.transplant, "move", "ledger"], capture_output=True, text=True)
took = time.monotonic() - began
check(r.returncode == 1 and "too little room" in r.stderr and took < 5, f"the next one does not begin: {r.stderr.strip().splitlines()[-1]} ({took:.1f} s)")
time.sleep(1)
last = world.end()
check(not last["wrong"] and last["last"] == os.uname().release and last["longest_ms"] < 1500, f"the original goes on: {last['answered']} requests, longest wait {last['longest_ms']} ms, {last['wrong'] or 'none lost'}")

sh(f"timeout 5 vx machine exec {full} --no-terminal -- pkill -9 dd", check=False)
began = time.monotonic()
stuck = subprocess.run(["timeout", "60", "vx", "machine", "stop", full, "--force", "--wait"], capture_output=True, text=True)
print(f"what virtax does now with vx machine stop --force --wait: {'nothing within 60 s' if stuck.returncode == 124 else f'it stops after {time.monotonic() - began:.0f} s'}", flush=True)
sh(f"vx disk remove {spare_disk}")
began = time.monotonic()
sh(f"vx machine stop {full} --force --wait; vx machine remove {full}; vx disk remove {full_disk}")
print(f"with room again it stops after {time.monotonic() - began:.0f} s", flush=True)
r = subprocess.run([a.transplant, "recover"], capture_output=True, text=True)
time.sleep(10)
machines = [m["name"] for m in json.loads(sh("vx machine list --json"))["machines"] if m["name"].startswith("ledger")]
disks = [d["name"] for d in json.loads(sh("vx disk list --json"))["disks"] if d["name"].startswith("ledger")]
check(not machines and not disks and json.loads(sh(f"{a.transplant} status")) == [], f"with room again, nothing is left of the move: {machines} {disks} {r.stderr.strip()}")

world = World()
r = subprocess.run([a.transplant, "move", "ledger", "--rehearse"], capture_output=True, text=True)
last = world.end()
check(r.returncode == 0 and not last["wrong"], f"and a rehearsal goes through {r.stderr if r.returncode else ''}")
sh("docker rm -f ledger")
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
