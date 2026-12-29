# Kills a move again and again, at every step and at random moments, and checks after each that exactly one copy of the
# container answers, that it is the right one, and that no request was lost or done twice. Runs as root on the old host.
#   chaos.py [--steps] [--random N] [--late N] [--seed S] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, collections, json, os, random, re, signal, subprocess, sys, time

from moves import World, drop, patient, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--steps", action="store_true", help="die once before and once after every step, with and without the guard")
p.add_argument("--random", type=int, default=0, help="this many kills at random moments")
p.add_argument("--late", type=int, default=0, help="this many kills at random moments between the commit and the end, a few hundredths of a second that --random hardly ever hits")
p.add_argument("--only", default="", help="of the ways to end a move at random, only those that begin so")
p.add_argument("--near", action="store_true", help="the random moments are all shortly before the pause, or in it")
p.add_argument("--seed", type=int, default=int(time.time()))
p.add_argument("--workers", type=int, default=6)
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--seconds", type=int, default=0, help="stop after this long")
p.add_argument("flags", nargs="*")
a = p.parse_args()
if not a.steps and not a.random and not a.late:
    p.error("say --steps, or --random or --late and how many")
NAME, rng, began = "ledger", random.Random(a.seed), time.time()
STEPS = ["machine", "prepare", "files", "memory", "sync", "hold", "pause", "close", "copy", "restore", "commit", "release"]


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


def machine():
    """The machine that the move has made, if it is there already."""
    return next((m["id"] for m in json.loads(sh("vx machine list --json")).get("machines", []) if m["name"].startswith(NAME)), None)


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


def strike(move, how, when):
    """The mover halts just before the commit. Once it goes on, something is killed WHEN seconds later. All that this needs is looked up
    before, and the guard has to wait until it is known how far the move had come. Returns whether that hit, and where."""
    while (worker := sh(f"pgrep -P {move.pid} transplant", check=False)) == "" or open(f"/proc/{worker}/stat").read().rsplit(")", 1)[1].split()[0] != "T":
        if move.poll() is not None:
            return False, "the move ended before its commit"
        time.sleep(0.002)
    worker = int(worker)
    if how in ("the machine", "the agent"):  # vx needs a moment to get there, so here it is the mover that begins later
        words = ["stop", "--force", machine()] if how == "the machine" else ["exec", machine(), "--no-terminal", "--", "sh", "-c", "pkill -9 -f '[t]ransplant agent'"]
        killer = subprocess.Popen(["vx", "machine", *words], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        trial.own = when * 8  # the program stands still for this test, and not because of the kill
        time.sleep(trial.own)
        os.kill(worker, signal.SIGCONT)
        return killer.wait() == 0, how
    os.kill(move.pid, signal.SIGSTOP)
    os.kill(worker, signal.SIGCONT)
    time.sleep(when)
    (os.killpg if how == "all of it" else os.kill)(worker, signal.SIGKILL)
    while sh(f"pgrep -g {worker} -r D,I,R,S,T", check=False):  # an nft that had begun may end its work
        time.sleep(0.001)
    rules = sh("nft list ruleset")
    where = "before the commit" if "chain nobody {" in rules else "before the release" if "chain new_arp_" in rules else "after the release"
    hit = open(f"/proc/{worker}/stat").read().split()[-1] != "0"  # how it ended: its guard has not collected it yet
    os.kill(move.pid, signal.SIGCONT if how == "worker" else signal.SIGKILL)
    return hit, where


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
    if left := sh("ls -d /sys/kernel/tracing/instances/transplant_* /run/transplant/* /var/lib/transplant/[0-9a-f][0-9a-f][0-9a-f]*", check=False):
        found.append(left)
    if "fwmark" in sh("ip rule"):
        found.append("a routing rule")
    if (left := [m["name"] for m in json.loads(sh("vx machine list --json")).get("machines", []) if m["name"].startswith(NAME)]):
        found.append(f"machines {left}")
    return found


def gone(world, s, move=None):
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
    if move:
        try:
            move.wait(90)
        except subprocess.TimeoutExpired:
            return ["the machine is up again, and the move does not end"]
    recovered = subprocess.run([a.transplant, "recover"], capture_output=True, text=True)
    answer = patient(os.uname().release)
    if recovered.returncode or answer.startswith("nobody"):
        return [f"started again, the machine does not bring it back: {answer} {recovered.stderr}"]
    return []


def lost(world):
    """CRIU puts a breakpoint into the program for a moment, to get into it. A kill -9 of CRIU itself just then ends the program:
    nobody is left to catch it. transplant never does that, but this test does. Docker's restart policy has to bring it back."""
    trial.held = trial.new = 0
    world.clients.kill()
    answer = patient()
    return leftovers() + ([f"it is not started again: {answer}"] if answer.startswith("nobody") or answer.split()[4] != os.uname().release else [])


def trial(world, how, when, guard=True, late=False):
    """One move that is killed. Returns who has the connection afterwards, and what is wrong."""
    env = dict(os.environ, PYTHONUNBUFFERED="1")
    if not guard:
        env["TRANSPLANT_WORKER"] = "1"
    if how == "step":
        env["TRANSPLANT_DIE"] = when
        if when.startswith("undo"):
            env["TRANSPLANT_FAIL"] = "restore"
    if late:
        env["TRANSPLANT_HALT"] = "commit:before"
    log = open("/tmp/chaos.log", "a")
    log.truncate(0)
    world.say("mark")
    program = sh(f"docker inspect -f '{{{{.State.Pid}}}}' {NAME}")
    move, began = subprocess.Popen([a.transplant, "move", NAME, *a.flags], env=env, stdout=log, stderr=log), time.monotonic()
    trial.hit, trial.where = True, ""
    trial.gone = trial.lost = trial.mended = False
    trial.held = trial.new = trial.own = 0
    if late:
        trial.hit, trial.where = strike(move, how, when)
    elif how in ("mid-dump", "mid-round"):
        pid = dump(move, "dump" if how == "mid-dump" else "pre-dump")
        time.sleep(when)
        try:
            os.kill(pid, signal.SIGKILL)
        except (ProcessLookupError, TypeError):
            trial.hit = False
    elif how.startswith("stop"):
        # What a user does, and a closed terminal, and a service manager. It has to end in good order, at any moment.
        if how == "stop in a round" or how == "stop in the last copy":
            dump(move, "pre-dump" if how == "stop in a round" else "dump")
        time.sleep(when)
        family = [move.pid] + [int(x) for x in sh(f"pgrep -P {move.pid}", check=False).split()] if how == "stop all of it" else [move.pid]
        family += [int(x) for x in sh("pgrep -f '^[^ ]*criu (pre-)?dump'", check=False).split()] if how == "stop all of it" else []
        for pid in family:
            try:
                os.kill(pid, signal.SIGTERM if len(family) > 1 else (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)[trial.count % 3])
            except ProcessLookupError:
                pass
        trial.count += 1
    elif how != "step":
        trial.there = None
        if how in ("the machine in a round", "the machine in the last copy"):
            while not trial.there and move.poll() is None:
                trial.there = machine()
            dump(move, "pre-dump" if how == "the machine in a round" else "dump")
        time.sleep(when)
        # Before the machine is there, or after the move has ended, there is nothing to hit. That must not count as a kill.
        if how in ("worker", "mover and guard"):
            trial.hit = False
            for pid in sh(f"pgrep -P {move.pid}", check=False).split() + ([str(move.pid)] if how == "mover and guard" and move.poll() is None else []):
                try:
                    os.kill(int(pid), signal.SIGKILL)
                    trial.hit = True
                except ProcessLookupError:
                    pass
        elif how == "criu":
            trial.hit = kill("criu (pre-)?dump") > 0
        elif how == "all of it":
            trial.hit = kill("transplant move|criu (pre-)?dump|nft -f|ip -batch") > 0
        elif how.startswith("the machine"):
            there, asked = trial.there or machine(), time.monotonic()
            trial.hit = bool(there) and subprocess.run(["vx", "machine", "stop", "--force", there], capture_output=True).returncode == 0
            log.write(f"        (the test had asked virtax to stop the machine {asked - began:.2f} s after the start of the move, and that took {time.monotonic() - asked:.2f} s)\n")
            log.flush()
        elif how == "the agent":
            there = machine()
            trial.hit = bool(there) and "hit" in subprocess.run(["vx", "machine", "exec", there, "--no-terminal", "--", "sh", "-c", "pkill -9 -f '[t]ransplant agent' && echo hit"], capture_output=True, text=True).stdout
    try:
        move.wait(60)
    except subprocess.TimeoutExpired:
        # The copy may have been heard, and then its machine ended before it could say that it was released. Nobody may go on for it, and
        # the mover's guard says so, and waits for somebody to start the machine.
        s = status()
        if not (how.startswith("the machine") and s and s["Owner"] == "moved" and "the copy was heard, or may have been" in open("/tmp/chaos.log").read()):
            return None, ["the move does not end"]
        trial.gone = True
        return "moved", gone(world, s, move)
    recovered = subprocess.run([a.transplant, "recover"], capture_output=True, text=True)
    log.write(recovered.stderr)
    log.close()
    trial.mended = "mended" in open("/tmp/chaos.log").read()
    wrong = [f"recover: {recovered.stderr}"] if recovered.returncode else []
    s = status()
    owner = s["Owner"] if s else "original"
    trial.gone = how.startswith("the machine") and trial.hit and owner == "moved"
    if trial.gone:
        return owner, gone(world, s)
    trial.lost = owner == "original" and how in ("criu", "mid-dump", "mid-round", "all of it") and not os.path.exists(f"/proc/{program}")
    if trial.lost:
        return owner, lost(world)
    # A test that kills nothing passes always. So the kill has to have landed, and where it landed says who must have won.
    if how == "step":
        if move.returncode != (3 if guard else -signal.SIGKILL):
            wrong.append(f"the move ended with {move.returncode} before it came to {when}")
        if (owner == "moved") != (when in ("commit:after", "release:before", "release:after", "done:after")):
            wrong.append(f"{owner} has the connection after a kill at {when}")
    elif how in ("mid-dump", "mid-round") and trial.hit:
        # A process that has just ended can be killed as well, until its parent has collected it, and then nothing was hit. The
        # mover takes no CRIU for good that was ended by a signal, so where the move went through, its CRIU was over by then.
        trial.hit = (move.returncode, owner) != (0, "moved")
        if trial.hit and (move.returncode != 1 or owner != "original"):
            wrong.append(f"the move ended with {move.returncode} although its CRIU was killed")
    elif how.startswith("stop"):
        trial.hit = move.returncode == 1
        if move.returncode not in (0, 1) or (owner == "moved") != (move.returncode == 0):
            wrong.append(f"stopped, the move ended with {move.returncode}, and {owner} has the connection")
    elif move.returncode == 1 and how in ("worker", "mover and guard"):
        # In its first milliseconds a mover has not begun anything, and its guard says so. Then recover must not have found anything either.
        if "the mover was killed" in open("/tmp/chaos.log").read() and not recovered.stderr.strip():
            trial.hit = False
        else:
            wrong.append("the move failed by itself")
    if trial.where in ("before the commit", "before the release", "after the release") and (owner == "moved") != (trial.where != "before the commit"):
        wrong.append(f"{owner} has the connection after a kill {trial.where}")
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
    if max(trial.held, trial.new) - trial.own * 1000 > 3000:
        wrong.append("somebody waited for longer than a kill explains")
    return owner, wrong


trial.count, plan = 0, []
if a.steps:
    plan += [("step", f"{s}:{w}", g) for s in STEPS for w in ("before", "after") for g in (True, False)]
    # When CRIU has stopped the container, and asks whether the disk is done. And when all is over, but for the end of the process.
    # And when the restore has failed, and all is cleaned up but for the journal, which had said already that a commit may have been.
    plan += [("step", s, g) for s in ("memory:stopped", "done:after", "undo:after") for g in (True, False)]
hows = ["worker", "mover and guard", "criu", "mid-dump", "mid-round", "all of it", "stop", "stop in a round", "stop in the last copy", "stop all of it", "the machine", "the machine in a round", "the machine in the last copy", "the agent"]
hows = [h for h in hows if h.startswith(a.only)]
world = World(workers=a.workers)
# The first move on a server makes the disk that all machines start from. That downloads a system, which no try below has the time for.
r = subprocess.run([a.transplant, "move", NAME, *a.flags, "--rehearse"], capture_output=True, text=True)
if r.returncode:
    raise SystemExit("the first rehearsal failed: " + r.stderr)
if a.late:
    # Moves that nobody disturbs say how long the commit and what follows it take. One alone may have been a slow one, and then most kills come too late.
    rests = []
    for _ in range(3):
        r = subprocess.run([a.transplant, "move", NAME, *a.flags, "--json"], capture_output=True, text=True)
        if r.returncode:
            raise SystemExit("the move failed: " + r.stderr)
        sh(f"{a.transplant} forget {NAME} --yes")
        done = json.loads(r.stdout)
        drop(done["machine"])
        world.clients.kill()
        world = World(workers=a.workers)
        rests.append({s["name"]: round(s["ms"]) for s in done["steps"] if s["name"] in ("commit", "release")})
    rest = min(sum(r.values()) for r in rests) / 1000
    print(f"the commit and the release take {rest * 1000:.0f} ms, the shortest of {rests}", flush=True)
    ways = ["worker", "mover and guard", "all of it", "the machine", "the agent"]
    plan += [(ways[i % len(ways)], rng.uniform(0, rest * 1.2), True, True) for i in range(a.late)]
if a.random:
    # One move that nobody disturbs says how long a move and its last copy take, so that the kills fall all over them.
    r = subprocess.run([a.transplant, "move", NAME, *a.flags, "--rehearse", "--json"], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit("the rehearsal failed: " + r.stderr)
    took = {s["name"]: s["ms"] / 1000 for s in json.loads(r.stdout)["steps"]}
    span = sum(took.values())
    first = max(span - sum(took[s] for s in ("hold", "pause", "close", "copy", "restore")) - 1.5, 0) if a.near else 0
    for i in range(a.random):
        how = hows[i % len(hows)]
        inside = took["copy"] * 0.8 if how == "mid-dump" or how.endswith("in the last copy") else 0.03 if how == "mid-round" or how.endswith("in a round") else 0
        plan.append((how, rng.uniform(0, inside) if inside else rng.uniform(first, span * 1.02), True))
rng.shuffle(plan)
tally, hits, late_hits, failed, lost_machines, died, waits, requests = collections.Counter(), collections.Counter(), collections.Counter(), 0, 0, 0, [], 0
for i, (how, when, guard, *late) in enumerate(plan):
    owner, wrong = trial(world, how, when, guard, bool(late))
    tally[owner] += 1
    waits.append(trial.held)
    label = when if how == "step" else f"{how} at the end, {trial.where}" if late else f"{how} at {when:.3f} s"
    if late and trial.hit:
        late_hits[f"{trial.where} -> {owner}"] += 1
    print(f"{'FAIL' if wrong else 'gone' if trial.gone else 'LOST' if trial.lost else 'ok  '} {i + 1:3} {label:28} {'' if guard else 'no guard':9} -> {owner}, longest wait {waits[-1]} ms, new connections {trial.new} ms{'' if trial.hit else ', the kill hit nothing'}{', sockets mended' if trial.mended else ''}", flush=True)
    hits["missed" if not trial.hit else "mended" if trial.mended else "hit"] += 1
    for w in wrong:
        print("       ", w)
    if wrong:
        failed += 1
        print("        " + open("/tmp/chaos.log").read().replace("\n", "\n        "))
    if trial.lost:
        died += 1
        print("         kill -9 hit CRIU in the moment when it enters the program, which ended the program. Docker has started it again")
    if trial.gone:
        lost_machines += 1
        print("         its machine was ended after the move: the memory is gone, the original kept silent, and the machine started again brings it back from its files")
    over = i + 1 == len(plan) or a.seconds and time.time() - began > a.seconds
    if owner != "original" or wrong or trial.lost or over:  # these clients end here, and what they asked is counted
        last = {"answered": 0, "wrong": []} if trial.gone or trial.lost else world.end()
        requests += last["answered"]
        if new := [w for w in last["wrong"] if w not in wrong]:
            failed += 1
            print("FAIL at the end:", new)
        if owner == "moved":
            s = status()
            sh(f"{a.transplant} forget {NAME} --yes")
            drop(s["MachineID"])
        if not over:
            world = World(workers=a.workers)
    if over:
        print(f"{i + 1} of {len(plan)} in the time that it had")
        break
print(json.dumps({"kills": sum(tally.values()), "failed": failed, "gone_with_their_machine": lost_machines, "died_with_a_killed_criu": died, "ended": dict(tally), "landed": dict(hits), "at_the_end": dict(late_hits), "requests_answered": requests, "longest_wait_ms": max(waits, default=0), "seed": a.seed, "seconds": round(time.time() - began)}))
sys.exit(1 if failed else 0)
