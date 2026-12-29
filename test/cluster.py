# A container that has moved into a virtax cluster of two workers, from a Docker server that is not part of it. There virtax moves
# it on, from worker to worker, while its clients still come by way of the old host: one connection lasts from Docker to the end.
# Runs as root on the old host, after test/cluster-up.sh.
#   cluster.py [--moves 4] [--forks 0] [--transplant PATH]
# --forks N: N times more a point, two forks of it on whichever worker, and their first clients.
import argparse, glob, json, os, shlex, subprocess, sys, time

from moves import Asker, World, drop, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--moves", type=int, default=4)
p.add_argument("--forks", type=int, default=0)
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
        raise SystemExit(f"transplant {words}: {transplant.said}")
    return json.loads(r.stdout) if r.stdout.startswith(("{", "[")) else None


def machine(id):
    return json.loads(sh(f"vx machine get {id} --json"))


def on(id):
    return machine(id).get("on")


def well(world, what, least=0):
    """What the clients saw since the last mark, and whether the first connection goes on."""
    time.sleep(1)
    seen, now = world.say("look"), first.ask()
    well.asked += 1
    check(not seen["wrong"] and now.get("secret") == secret and now.get("here") == well.asked, f"{what}: the longest that a client waited was {seen['longest_ms']} ms. The connection from before the move is at its answer {now.get('here')}. {seen['wrong'] or ''}")
    world.say("mark")


workers = [n["name"] for n in json.loads(sh("vx node list --json"))["members"] if n.get("kind") == "worker"]
check(len(workers) == 2 and "virtax" not in sh("ip -br link"), f"a cluster of the workers {workers}, and this host is none of them")
world = World(workers=6)
first = Asker("192.0.2.1", outside=True)
began = first.ask()
secret, well.asked = began["secret"], 1

# While transplant copies the memory, virtax takes the new machine from one worker to the other. For a moment it calls the machine stopped then.
# The move may go on or be given up, but not because of that.
mover = subprocess.Popen([a.transplant, "move", "ledger", "--json"], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
said, taken, elsewhere = [], "", False
for line in mover.stderr:
    said.append(line.strip())
    if "  files: " in line:
        x = json.load(open(glob.glob("/var/lib/transplant/*/journal.json")[0]))["Machine"]["ID"]
        source, began = on(x), time.monotonic()
        out = sh(f"vx machine move {x} --to {next(w for w in workers if w != source)} --wait 2>&1", check=False)
        elsewhere = on(x) not in (None, source)
        taken = f"from {source} to {on(x)} in {time.monotonic() - began:.1f} s"
        elsewhere or print(out, flush=True)
moved = mover.stdout.read()
rounds = sum("memory, round" in s for s in said)
check(elsewhere and "has stopped" not in "".join(said), f"virtax took the machine {taken} while its memory came, {rounds} rounds: the move {'went through' if mover.wait() == 0 else 'was given up'} {said[-3:]}")
well(world, "     its clients")
moved = json.loads(moved) if mover.returncode == 0 else transplant("move ledger --json")
at = moved["machine"]
id = json.loads(sh(f"vx machine get {at} --json"))["id"]
well(world, f"out of Docker onto the worker {on(id)}, held still for {moved['held_ms']:.0f} ms")

# virtax's own live move, under the same clients.
for n in range(a.moves):
    source = on(id)
    target = next(w for w in workers if w != source)
    began = time.monotonic()
    out = sh(f"vx machine move {id} --to {target} --wait 2>&1", check=False)
    took = time.monotonic() - began
    check(on(id) == target, f"vx machine move, {n + 1}: from {source} to {on(id)} in {took:.1f} s. {out.splitlines()[-1] if out else ''}")
    well(world, "     its clients")

# As before the maintenance of a worker.
source = on(id)
sh(f"vx node drain {source}")
for _ in range(60):
    if on(id) != source:
        break
    time.sleep(1)
check(on(id) != source, f"vx node drain {source}: it is on {on(id)} now")
well(world, "     its clients")
sh(f"vx node undrain {source}")

# What transplant does with a machine works wherever virtax took it.
transplant("point ledger there")
well(world, f"a point, taken on {on(id)}")
forks = transplant("fork ledger --copies 2 --json")


def answers(f):
    """Asks a fork as its first client. If it does not answer, why: is its program there, and does the next client get an answer?"""
    got = Asker(f["ports"]["7000"]).ask(2)
    if got.get("secret") != secret:
        inside = "cat /var/lib/transplant/land/*.json 2>/dev/null | head -c 600; ps -eo pid,etimes,stat,args | tail -12; ss -ltnp; ip -br addr; ip netns exec $(ls /run/netns | head -1) sh -c 'ip -br addr; ss -tanp | head -20'; dmesg | tail -15"
        print(f"the next client: {Asker(f['ports']['7000']).ask(2)}\nin the fork: {sh(f'vx machine exec {f["machine"]} --no-terminal -- bash -c {shlex.quote(inside)} 2>&1', check=False)}\nits log: {sh(f'vx machine logs {f["machine"]} --tail 30 2>&1', check=False)}", flush=True)
    return got


for f in forks:
    got = answers(f)
    check(got.get("secret") == secret, f"the fork {f['name']} on {on(f['machine'])} answers at {f['ports']['7000']}: {got}")
well(world, "forks beside it")
for n in range(a.forks):
    transplant(f"point ledger again-{n}")
    more = transplant("fork ledger --copies 2 --json")
    said = [(on(f["machine"]), answers(f)) for f in more]
    check(all(x[1].get("secret") == secret for x in said), f"{n + 1} times more two forks of a new point, on {[x[0] for x in said]}: {[x[1].get('here', x[1]) for x in said]}")
    transplant("drop ledger " + " ".join(f["name"] for f in more) + f" again-{n}")

# The walls of a fork, with the inner one taken away: does virtax alone hold back what goes to the old host's tunnel? The same packet from the original arrives.
tunnel = next(p for p in json.loads(sh("vx port list --json"))["ports"] if (p.get("to") or {}).get("machine") == id and p["protocol"] == "udp")
old = tunnel["from"][0].split("/")[0]
sh("nft delete table inet heard", check=False)
sh(f"nft 'add table inet heard; add chain inet heard in {{ type filter hook input priority -310; }}; add rule inet heard in udp dport {tunnel['port']} @th,64,64 0x7472616e73706c61 counter'")


def knocks(who, port):
    count = lambda: int(sh("nft list table inet heard | grep -o 'packets [0-9]*'")[8:])
    before = count()
    out = sh(f"vx machine exec {who} --no-terminal -- bash -c 'nft delete table inet wall 2>/dev/null; for i in 1 2 3; do echo -n transpla > /dev/udp/{old}/{port}; done' 2>&1", check=False)
    time.sleep(0.5)
    return count() - before, out


got = knocks(forks[0]["machine"], tunnel["port"])
check(got[0] == 0, f"a fork without its own wall: {got[0]} of 3 packets to the old host's tunnel arrive. {got[1]}")
sh(f"vx machine egress {forks[0]['machine']} eth0 --all")
got = knocks(forks[0]["machine"], tunnel["port"])
check(got[0] == 3, f"and with virtax's rule gone too, to see that this check can fail: {got[0]} of 3. {got[1]}")
sh("nft delete table inet heard")
transplant("drop ledger " + " ".join(f["name"] for f in forks))
alone = transplant("fork ledger --no-internet --json")[0]
check(answers(alone).get("secret") == secret, f"a fork without the internet answers at {alone['ports']['7000']}")
transplant(f"drop ledger {alone['name']} there")
well(world, "with the forks gone")

# It sleeps on one worker, and wakes up on another.
source = on(id)
last = world.end(others=well.asked)
check(not last["wrong"], f"{last['answered']} requests by way of the old host, none lost or done twice. {last['wrong'] or ''}")
transplant("sleep ledger")
sh(f"vx node exclude {source}")
got = first.ask()
check(got.get("secret") == secret and on(id) != source, f"asleep on {source}, awake on {on(id)}, and the connection from before the move goes on: {got}")
sh(f"vx node include {source}")
if wrong:
    print("the machine's log:", sh(f"vx machine logs {id} --tail 40 2>&1", check=False), flush=True)
sh("docker rm -f ledger", check=False)
transplant("forget ledger --yes")
drop(id)
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
