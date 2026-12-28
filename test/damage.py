# Is anything in a program's memory different after a move, a live move between two workers, a point or a fork, or does it crash?
# For a container that transplant moved, and side by side for a plain virtax machine that transplant never touched. Runs as root.
#   damage.py memory [--seconds N]    a program that keeps checking all of its memory (test/memory)
#   damage.py forks  [--seconds N]    the program of the other tests under load, and forks of it, one after the other
import argparse, json, os, subprocess, sys, time

from moves import Asker, World, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("what", choices=["memory", "forks"])
p.add_argument("--seconds", type=int, default=600)
p.add_argument("--mib", type=int, default=24)
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
a = p.parse_args()
IMAGE, MEMORY, began = "python:3.13-alpine", "/tmp/memory/memory", time.time()
LOAD = """
import os, socket, threading, time
answers = [0] * 6
def ask(i):
    try:
        for _ in range(600):
            try: s = socket.create_connection(('127.0.0.1', 7000)); break
            except ConnectionRefusedError: time.sleep(0.1)
        f = s.makefile('r'); s.sendall(b'ask\\n')
        while True:
            answers[i] += 1; s.sendall(b'%d\\n' % answers[i]); said = f.readline().split()
            if not said or said[0] != str(answers[i]): raise ValueError(f'{said} for {answers[i]}')
    except Exception as e: print(repr(e), flush=True); os._exit(3)
for i in range(6): threading.Thread(target=ask, args=(i,), daemon=True).start()
while True: time.sleep(0.5); open('/answers', 'w').write(str(sum(answers)))
"""


def vx(words):
    return json.loads(sh(f"vx {words.replace(' -- ', ' --json -- ', 1) if ' -- ' in words else words + ' --json'}"))


def inside(machine, script):
    r = subprocess.run(["timeout", "-k", "5", "60", "vx", "machine", "exec", machine, "--no-terminal", "--", "sh", "-c", script], capture_output=True, text=True)
    return (r.stdout + r.stderr).strip()


def look(machine):
    """What a machine says of itself: how far its program is, and what went wrong."""
    count = "tail -n 1 $(cat /log)" if a.what == "memory" else "cat /answers 2>/dev/null"
    out = inside(machine, f"echo count $({count}); cat /ended 2>/dev/null; [ -e /log ] && grep BAD $(cat /log) | head -3; dmesg | grep -iE 'fatal signal|segfault|general prot|bad page|corrupt|machine check' | tail -3; echo pid $(cat /run/transplant.pid 2>/dev/null)")
    count = [w for line in out.splitlines() if line.startswith("count") for w in line.split() if w.isdigit()]
    bad = [line for line in out.splitlines() if not line.startswith(("count", "pid"))]
    return int(count[0]) if count else None, [line for line in out.splitlines() if line.startswith("pid")], bad


def see(who, machine, further=0):
    """Its program has to live, to have had no fault, and to come further: for memory, until all of it was read three times."""
    first, pid, bad = look(machine)
    program.setdefault(who.split(",")[0], pid)
    now, end = first, time.time() + 60
    while not bad and further and (now is None or first is None or now < first + further) and time.time() < end:
        time.sleep(1)
        now, _, bad = look(machine)
        first = now if first is None else first
    if pid != program[who.split(",")[0]]:
        bad.append(f"it is another process: {pid} instead of {program[who.split(',')[0]]}")
    if further and (now is None or first is None or now < first + further):
        bad.append(f"it does not come further: {first}, {now}")
    if bad:
        wrong.append(who)
    if bad or a.what == "memory":
        print(f"{'FAIL' if bad else 'ok  '} {who}, on {vx(f'machine get {machine}').get('on')}: {'; '.join(bad) or f'read {now - first} halves of its memory, all as it was written'}", flush=True)
    return not bad


def copy(machine, name):
    """A fork as virtax makes it: from a point, with a copy of the disk."""
    point = vx(f"machine capture {machine} --name {name}")["id"]
    sh(f"vx point wait {point}")
    disk = vx(f"disk copy {next(d['disk'] for d in vx(f'point get {point}')['disks'] if d['name'] == 'boot')}")["id"]
    sh(f"vx disk wait {disk}")
    return point, disk, vx(f"machine create {disk} --point {point} --name {name} --net eth0={net} --wait")["id"]


def away(point, disk, machine):
    sh(f"vx machine stop {machine} --force --wait; vx machine remove {machine}; vx disk remove {disk}; vx point remove {point}", check=False)


wrong, program, world = [], {}, None
if a.what == "memory":
    sh(f"docker rm -f memory; mkdir -p {os.path.dirname(MEMORY)}", check=False)
    sh(f"docker run --rm -e CGO_ENABLED=0 -v {here}/memory:/src:ro -v {os.path.dirname(MEMORY)}:/out -w /src golang:1-alpine go build -o /out/memory main.go")
    sh(f"docker run -d --name memory -v {MEMORY}:/memory:ro {IMAGE} /memory {a.mib} /memory.log")
    time.sleep(3)
    name = "memory"
else:
    world, name = World(), "ledger"
print(sh(f"{a.transplant} move {name} 2>&1").splitlines()[-1], flush=True)
moved = next(s for s in json.loads(sh(f"{a.transplant} status")) if s["Container"] == name)["MachineID"]
net = vx("network list")["networks"][0]["id"]
disk = vx(f"disk from-image docker.io/library/{IMAGE} --name plain")["id"]
sh(f"vx disk wait {disk}")
plain = vx(f"machine create {disk} --name plain --cpus 2 --memory 1G --net eth0={net} --wait -- sleep infinity")["id"]
if a.what == "memory":
    sh(f"vx machine fs write {plain} /memory --input {MEMORY} --mode 755")
    inside(plain, f"echo /memory.log > /log; (/memory {a.mib} /memory.log; echo ended with $? > /ended) >/dev/null 2>&1 &")
    inside(moved, "find / -path /proc -prune -o -path /sys -prune -o -name memory.log -print 2>/dev/null | head -1 > /log")
else:
    open("/tmp/load.py", "w").write(LOAD)
    sh(f"vx machine fs write {plain} /ledger.py --input {here}/ledger.py; vx machine fs write {plain} /load.py --input /tmp/load.py")
    inside(plain, "echo 1 > /proc/sys/kernel/print-fatal-signals; (python -u /ledger.py; echo ledger ended with $? >> /ended) >/ledger.log 2>&1 & (python -u /load.py; echo its load ended with $? >> /ended) >/load.log 2>&1 &")
    inside(moved, "echo 1 > /proc/sys/kernel/print-fatal-signals")
time.sleep(3)
workers = [n["name"] for n in vx("node list")["members"] if n.get("kind") == "worker"]
further, rounds = 6 if a.what == "memory" else 1, 0
see("the plain one", plain, further)
see("the moved one", moved, further if a.what == "memory" else 0)
while not wrong and time.time() - began < a.seconds:
    rounds += 1
    if a.what == "memory":
        for who, machine in ("the moved one", moved), ("the plain one", plain):
            if len(workers) > 1:
                sh(f"vx machine move {machine} --to {next(w for w in workers if w != vx(f'machine get {machine}')['on'])} --wait")
                see(f"{who}, after a live move", machine, further)
            made = copy(machine, f"copy{rounds}")
            see(f"a copy of {who}", made[2], further)
            away(*made)
            program.pop(f"a copy of {who}", None)
            see(f"{who}, after its copy", machine, further)
        continue
    r = subprocess.run([a.transplant, "fork", name, "--json"], capture_output=True, text=True)
    if r.returncode:
        wrong.append("transplant makes no fork")
        print("FAIL", r.stderr[-600:], flush=True)
    else:
        fork = json.loads(r.stdout[r.stdout.index("["):])[0]
        if "secret" not in (said := Asker(fork["ports"]["7000"]).ask()):
            wrong.append("a fork does not answer")
            print("FAIL a fork of the moved one does not answer:", said, flush=True)
        see(f"fork {rounds} of the moved one", fork["machine"])
        sh(f"{a.transplant} drop {name} {fork['name']}", check=False)
    made = copy(plain, f"copy{rounds}")
    see(f"fork {rounds} of the plain one", made[2], 1)
    away(*made)
    see("the plain one", plain, 1)
    see("the moved one", moved)
    seen = world.say("look")
    if seen["wrong"]:
        wrong.append("the clients of the moved one")
        print("FAIL the clients of the moved one:", seen, flush=True)
    if rounds % 5 == 0:
        print(f"ok   {rounds} forks of each, after {time.time() - began:.0f} s. {seen['answered']} requests to the moved one, the longest wait was {seen['longest_ms']} ms", flush=True)
print(json.dumps({"rounds": rounds, "of each": "forks" if a.what == "forks" else "live moves, points and copies" if len(workers) > 1 else "points and copies", "wrong": wrong}))
sys.exit(1 if wrong else 0)
