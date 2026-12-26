# Kills a move again and again, at every step and at random moments, and checks after each that exactly one copy of the
# container answers, that it is the right one, and that no request was lost or done twice. Runs as root on the old host.
#   chaos.py [--steps] [--random N] [--seed S] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, collections, json, os, random, re, signal, subprocess, sys, time

from moves import World, drop, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--steps", action="store_true", help="die once before and once after every step, with and without the guard")
p.add_argument("--random", type=int, default=0, help="this many kills at random moments")
p.add_argument("--only", default="", help="of the ways to kill at random, only this one")
p.add_argument("--seed", type=int, default=int(time.time()))
p.add_argument("--workers", type=int, default=6)
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--seconds", type=int, default=0, help="stop after this long")
p.add_argument("flags", nargs="*")
a = p.parse_args()
NAME, rng, began = "ledger", random.Random(a.seed), time.time()
STEPS = ["machine", "prepare", "files", "memory", "sync", "hold", "pause", "close", "copy", "restore", "commit", "release"]
virtax = "--to" not in a.flags


def status():
    out = json.loads(sh(f"{a.transplant} status") or "null") or []
    return next((s for s in out if s["Container"] == NAME), None)


def kill(pattern):
    hit = 0
    for pid in sh(f"pgrep -f '{pattern}'", check=False).split():
        try:
            os.kill(int(pid), signal.SIGKILL)
            hit += 1
        except ProcessLookupError:
            pass
    return hit


def dump(move, which):
    """Waits for the CRIU of the last dump, or of a round before the freeze, and returns its process."""
    while move.poll() is None:
        for pid in filter(str.isdigit, os.listdir("/proc")):
            try:
                words = open(f"/proc/{pid}/cmdline").read().split("\0")
            except OSError:
                continue
            if words[0].endswith("criu") and words[1] == which:
                return int(pid)
        time.sleep(0.001)


def leftovers():
    found = []
    if open(f"/sys/fs/cgroup{sh(f'cut -c4- /proc/$(docker inspect -f {{{{.State.Pid}}}} {NAME})/cgroup')}/cgroup.freeze").read().strip() != "0":
        found.append("a frozen container")
    if "transplant_" in sh("nft list tables"):
        found.append("nft tables")
    if re.search(r"\btp[0-9a-f]{9,}", sh("ip -o link")):
        found.append("a tunnel")
    if (now := sh(f"docker inspect -f '{{{{.HostConfig.RestartPolicy.Name}}}} {{{{.State.Paused}}}}' {NAME}")) != "unless-stopped false":
        found.append(f"restart policy and pause: {now}")
    if open("/proc/sys/net/ipv4/neigh/docker0/mcast_solicit").read().strip() != "3":
        found.append("a changed mcast_solicit")
    if "fwmark" in sh("ip rule"):
        found.append("a routing rule")
    if virtax and (left := [m["name"] for m in json.loads(sh("vx machine list --json")).get("machines", []) if m["name"].startswith(NAME)]):
        found.append(f"machines {left}")
    return found


def gone(world, s):
    """The machine ended after the container had moved into it, so its memory is lost, as with any computer. What still has to
    hold: the original keeps silent, and the machine, started again, brings the container back from its files."""
    trial.held = trial.new = 0
    before = world.say("look")
    time.sleep(1)
    after = world.say("look")
    world.clients.kill()
    if after["answered"] != before["answered"]:
        return [f"somebody answers although the machine is gone: {after}"]
    sh(f"vx machine start {s['MachineID']} --wait")
    began, answer = time.time(), ""
    while time.time() - began < 30:
        recovered = subprocess.run([a.transplant, "recover"], capture_output=True, text=True)
        answer = sh(f"ip netns exec outside python3 {here}/ask.py 192.0.2.1", check=False)
        if len(answer.split()) == 6:
            break
        time.sleep(0.2)
    if recovered.returncode or len(answer.split()) != 6 or answer.split()[4] == os.uname().release:
        return [f"started again, the machine does not bring it back: {answer} {recovered.stderr}"]
    return []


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
    trial.hit = True
    if how in ("mid-dump", "mid-round"):
        pid = dump(move, "dump" if how == "mid-dump" else "pre-dump")
        time.sleep(when)
        try:
            os.kill(pid, signal.SIGKILL)
        except (ProcessLookupError, TypeError):
            trial.hit = False
    elif how != "step":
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
            trial.hit = kill("criu (pre-)?dump") > 0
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
    trial.mended = "mended" in open("/tmp/chaos.log").read()
    wrong = [f"recover: {recovered.stderr}"] if recovered.returncode else []
    s = status()
    owner = s["Owner"] if s else "original"
    trial.gone = how == "the machine" and owner == "moved"
    if trial.gone:
        return owner, gone(world, s)
    # A test that kills nothing passes always. So the kill has to have landed, and where it landed says who must have won.
    if how == "step":
        if move.returncode != (3 if guard else -signal.SIGKILL):
            wrong.append(f"the move ended with {move.returncode} before it came to {when}")
        if (owner == "moved") != (when in ("commit:after", "release:before", "release:after")):
            wrong.append(f"{owner} has the connection after a kill at {when}")
    elif how in ("mid-dump", "mid-round") and trial.hit and (move.returncode != 1 or owner != "original"):
        wrong.append(f"the move ended with {move.returncode} although its CRIU was killed")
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
    trial.held, trial.new = after["longest_ms"], after["longest_new_ms"]
    return owner, wrong


plan = []
if a.steps:
    plan += [("step", f"{s}:{w}", g) for s in STEPS for w in ("before", "after") for g in (True, False)]
hows = ["worker", "mover and guard", "criu", "mid-dump", "mid-round", "all of it"] + (["the machine", "the agent"] if virtax else [])
hows = [a.only] if a.only else hows
world = World(workers=a.workers)
if a.random:
    # One move that nobody disturbs says how long a move and its last copy take, so that the kills fall all over them. The
    # second one: the first may also have to make the disk that all machines start from.
    for _ in range(2):
        r = subprocess.run([a.transplant, "move", NAME, *a.flags, "--rehearse", "--json"], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit("the rehearsal failed: " + r.stderr)
    took = {s["name"]: s["ms"] / 1000 for s in json.loads(r.stdout)["steps"]}
    span = sum(took.values())
    for i in range(a.random):
        how = hows[i % len(hows)]
        plan.append((how, rng.uniform(0, took["copy"] * 0.8 if how == "mid-dump" else 0.03 if how == "mid-round" else span * 1.02), True))
rng.shuffle(plan)
tally, hits, failed, lost, waits, requests = collections.Counter(), collections.Counter(), 0, 0, [], 0
for i, (how, when, guard) in enumerate(plan):
    if a.seconds and time.time() - began > a.seconds:
        print(f"stopped by the clock after {i} of {len(plan)}")
        break
    owner, wrong = trial(world, how, when, guard)
    tally[owner] += 1
    waits.append(getattr(trial, "held", 0))
    label = when if how == "step" else f"{how} at {when:.3f} s"
    print(f"{'FAIL' if wrong else 'gone' if trial.gone else 'ok  '} {i + 1:3} {label:28} {'' if guard else 'no guard':9} -> {owner}, longest wait {waits[-1]} ms, new connections {trial.new} ms{'' if trial.hit else ', the kill hit nothing'}{', sockets mended' if trial.mended else ''}", flush=True)
    hits["missed" if not trial.hit else "mended" if trial.mended else "hit"] += 1
    for w in wrong:
        print("       ", w)
    if wrong:
        failed += 1
        print("        " + open("/tmp/chaos.log").read().replace("\n", "\n        "))
    if trial.gone:
        lost += 1
        print("         its machine was ended after the move: the memory is gone, the original kept silent, and the machine started again brings it back from its files")
    if owner != "original" or wrong or i + 1 == len(plan):
        last = {"answered": 0, "wrong": []} if trial.gone else world.end()
        requests += last["answered"]
        if new := [w for w in last["wrong"] if w not in wrong]:
            failed += 1
            print("FAIL at the end:", new)
        if owner == "moved":
            s = status()
            sh(f"{a.transplant} forget {NAME}")
        if owner == "moved" or not virtax:
            drop(a, s.get("MachineID") if owner == "moved" else None)
        if i + 1 < len(plan):
            world = World(workers=a.workers)
print(json.dumps({"kills": sum(tally.values()), "failed": failed, "gone_with_their_machine": lost, "ended": dict(tally), "landed": dict(hits), "requests_answered": requests, "longest_wait_ms": max(waits, default=0), "seed": a.seed, "seconds": round(time.time() - began)}))
sys.exit(1 if failed else 0)
