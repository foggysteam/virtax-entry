# Kills a move again and again, at every step and at random moments, and checks after each that exactly one copy of the
# container answers, that it is the right one, and that no request was lost or done twice. Runs as root on the old host.
#   chaos.py [--steps] [--random N] [--seed S] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, collections, json, os, random, re, signal, socket, struct, subprocess, sys, time

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--steps", action="store_true", help="die once before and once after every step, with and without the guard")
p.add_argument("--random", type=int, default=0, help="this many kills at random moments")
p.add_argument("--seed", type=int, default=int(time.time()))
p.add_argument("--workers", type=int, default=6)
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--seconds", type=int, default=0, help="stop after this long")
p.add_argument("flags", nargs="*")
a = p.parse_args()
NAME, rng, began = "ledger", random.Random(a.seed), time.time()
STEPS = ["machine", "prepare", "files", "memory", "close", "pause", "copy", "restore", "commit", "release"]
virtax = "--to" not in a.flags


def sh(command, check=True):
    r = subprocess.run(command, shell=True, capture_output=True, text=True)
    if check and r.returncode:
        raise SystemExit(f"{command}: {r.stdout}{r.stderr}")
    return r.stdout.strip()


def status():
    out = json.loads(sh(f"{a.transplant} status") or "null") or []
    return next((s for s in out if s["Container"] == NAME), None)


class World:
    """One container, and clients outside this host that reach it through its published port."""

    def __init__(self):
        sh(f"docker rm -f {NAME}", check=False)
        sh("ip netns del outside; ip link del out0", check=False)
        sh("ip netns add outside; ip link add out0 type veth peer name eth0 netns outside; ip addr add 192.0.2.1/24 dev out0; ip link set out0 up;"
           "ip -n outside addr add 192.0.2.2/24 dev eth0; ip -n outside link set eth0 up; ip -n outside link set lo up; ip -n outside route add default via 192.0.2.1")
        sh(f"docker run -d --name {NAME} --restart unless-stopped -p 7000:7000 -v {here}/ledger.py:/ledger.py:ro python:3.13-alpine python -u /ledger.py")
        for _ in range(100):
            if "7000" in sh(f"nsenter -t $(docker inspect -f '{{{{.State.Pid}}}}' {NAME}) -n ss -ltn"):
                break
            time.sleep(0.1)
        self.clients = subprocess.Popen(["ip", "netns", "exec", "outside", "python3", "-u", f"{here}/clients.py", "192.0.2.1", str(a.workers)],
                                        stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        time.sleep(0.5)
        self.say("mark")

    def say(self, word):
        self.clients.stdin.write(word + "\n")
        self.clients.stdin.flush()
        return json.loads(self.clients.stdout.readline())

    def end(self):
        last = self.say("end")
        self.clients.kill()
        return last


def kill(pattern):
    for pid in sh(f"pgrep -f '{pattern}'", check=False).split():
        try:
            os.kill(int(pid), signal.SIGKILL)
        except ProcessLookupError:
            pass


def agent(op):
    """Asks the agent of a machine that was there before, as --to names it."""
    flag = lambda name: a.flags[a.flags.index(name) + 1]
    body = json.dumps({"Token": open(flag("--token-file")).read().strip(), "Op": op, "Args": {}}).encode()
    with socket.create_connection((flag("--to"), 4787), 10) as s:
        s.sendall(struct.pack(">I", len(body)) + body)
        return s.recv(1 << 16)


def leftovers():
    found = []
    if "transplant_" in sh("nft list tables"):
        found.append("nft tables")
    if re.search(r"\btp[0-9a-f]{9,}", sh("ip -o link")):
        found.append("a tunnel")
    if (now := sh(f"docker inspect -f '{{{{.HostConfig.RestartPolicy.Name}}}} {{{{.State.Paused}}}}' {NAME}")) != "unless-stopped false":
        found.append(f"restart policy and pause: {now}")
    if open("/proc/sys/net/ipv4/neigh/docker0/mcast_solicit").read().strip() != "3":
        found.append("a changed mcast_solicit")
    if virtax and (left := [m["name"] for m in json.loads(sh("vx machine list --json")).get("machines", []) if m["name"].startswith(NAME)]):
        found.append(f"machines {left}")
    return found


def trial(world, how, when, guard=True):
    """One move that is killed. Returns who has the connection afterwards, and what is wrong."""
    env = dict(os.environ, PYTHONUNBUFFERED="1")
    if not guard:
        env["TRANSPLANT_WORKER"] = "1"
    if how == "step":
        env["TRANSPLANT_DIE"] = when
    log = open("/tmp/chaos.log", "w")
    world.say("mark")
    move = subprocess.Popen([a.transplant, "move", NAME, *a.flags], env=env, stdout=log, stderr=log)
    if how != "step":
        time.sleep(when)
        if how == "worker":
            for pid in sh(f"pgrep -P {move.pid}", check=False).split():
                os.kill(int(pid), signal.SIGKILL)
        elif how == "mover and guard":
            for pid in sh(f"pgrep -P {move.pid}", check=False).split() + [str(move.pid)]:
                try:
                    os.kill(int(pid), signal.SIGKILL)
                except ProcessLookupError:
                    pass
        elif how == "criu":
            kill("criu (pre-)?dump")
        elif how == "all of it":
            kill("transplant move|criu (pre-)?dump|nft -f|ip -batch")
        elif how == "the machine":
            sh(f"vx machine stop --force $(vx machine list --json | jq -r '.machines[]|select(.name|startswith(\"{NAME}\"))|.id')", check=False)
        elif how == "the agent":
            sh(f"vx machine exec --no-terminal $(vx machine list --json | jq -r '.machines[]|select(.name|startswith(\"{NAME}\"))|.id') -- pkill -9 -f 'transplant agent'", check=False)
    try:
        move.wait(60)
    except subprocess.TimeoutExpired:
        return None, ["the move does not end"]
    recovered = subprocess.run([a.transplant, "recover"], capture_output=True, text=True)
    log.write(recovered.stderr)
    log.close()
    wrong = [f"recover: {recovered.stderr}"] if recovered.returncode else []
    s = status()
    owner = s["Owner"] if s else "original"
    # A test that kills nothing passes always. So the kill has to have landed, and where it landed says who must have won.
    if how == "step":
        if move.returncode != (3 if guard else -signal.SIGKILL):
            wrong.append(f"the move ended with {move.returncode} before it came to {when}")
        if (owner == "moved") != (when in ("commit:after", "release:before", "release:after")):
            wrong.append(f"{owner} has the connection after a kill at {when}")
    elif move.returncode == 1 and how in ("worker", "mover and guard"):
        wrong.append("the move failed by itself")
    time.sleep(0.6)
    before = world.say("look")
    time.sleep(0.4)
    after = world.say("look")
    if after["answered"] <= before["answered"] or after["pushed"] <= before["pushed"]:
        wrong.append(f"nobody answers: {after}")
    kernel = os.uname().release
    if (after["last"] == kernel) != (owner == "original"):
        wrong.append(f"{owner} has the connection, but kernel {after['last']} answers")
    if owner == "original" and len(after["kernels"]) != 1:
        wrong.append(f"the copy was heard before it was given up: {after['kernels']}")
    if owner == "nobody":
        wrong.append("nobody has the connection")
    if owner == "original":
        wrong += leftovers()
    if after["secrets"] != 1:
        wrong.append("more than one program answered")
    wrong += after["wrong"]
    trial.held = after["longest_ms"]
    return owner, wrong


plan = []
if a.steps:
    plan += [("step", f"{s}:{w}", g) for s in STEPS for w in ("before", "after") for g in (True, False)]
hows = ["worker", "mover and guard", "criu", "all of it"] + (["the machine", "the agent"] if virtax else [])
world = World()
t = time.time()
if a.random:
    # One move that nobody disturbs says how long a move takes, so that the kills fall all over it.
    r = subprocess.run([a.transplant, "move", NAME, *a.flags, "--rehearse"], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit("the rehearsal failed: " + r.stderr)
    span = float(re.search(r"([\d.]+)s  rehearsal", r.stderr)[1])
    plan += [(rng.choice(hows), rng.uniform(0, span * 1.05), True) for _ in range(a.random)]
rng.shuffle(plan)
tally, failed, waits, requests = collections.Counter(), 0, [], 0
for i, (how, when, guard) in enumerate(plan):
    if a.seconds and time.time() - began > a.seconds:
        print(f"stopped by the clock after {i} of {len(plan)}")
        break
    owner, wrong = trial(world, how, when, guard)
    tally[owner] += 1
    waits.append(getattr(trial, "held", 0))
    label = when if how == "step" else f"{how} at {when:.2f} s"
    print(f"{'FAIL' if wrong else 'ok  '} {i + 1:3} {label:28} {'' if guard else 'no guard':9} -> {owner}, longest wait {waits[-1]} ms", flush=True)
    for w in wrong:
        print("       ", w)
    if wrong:
        failed += 1
        print("        " + open("/tmp/chaos.log").read().replace("\n", "\n        "))
    if owner != "original" or wrong or i + 1 == len(plan):
        last = world.end()
        requests += last["answered"]
        if new := [w for w in last["wrong"] if w not in wrong]:
            failed += 1
            print("FAIL at the end:", new)
        if owner == "moved":
            s = status() or {"Machine": ""}
            sh(f"{a.transplant} forget {NAME}")
            if virtax:
                sh(f"vx machine stop --force --wait {s['Machine']}; vx machine remove --disks all {s['Machine']}", check=False)
        if not virtax:
            agent("drop")
        if i + 1 < len(plan):
            world = World()
print(json.dumps({"kills": sum(tally.values()), "failed": failed, "ended": dict(tally), "requests_answered": requests, "longest_wait_ms": max(waits, default=0), "seed": a.seed, "seconds": round(time.time() - began)}))
sys.exit(1 if failed else 0)
