# What must hold after a move, when nobody thinks of it any more: a firewall that is loaded anew, an original that somebody
# starts again, a recover while something else moves, and a virtax that fails.
#   after.py [--transplant PATH] -- FLAGS FOR transplant move
import argparse, json, os, signal, subprocess, sys, tempfile, time

from moves import World, drop, patient, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("flags", nargs="*")
a = p.parse_args()
wrong = []


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def run(*args):
    return subprocess.run([a.transplant, *args], capture_output=True, text=True)


def well(what):
    """The clients are answered, by the copy, and nothing was lost."""
    before = world.say("mark")
    time.sleep(1.5)
    now = world.say("look")
    good = not now["wrong"] and now["answered"] > before["answered"] + 50 and now["secrets"] == 1 and list(now["kernels"]) == [now["last"]] and now["last"] != os.uname().release
    check(good, f"{what}: {now['answered'] - before['answered']} answers in 1.5 s, longest wait {now['longest_ms']} ms {'' if good else now}")


world = World()
# Somebody else's machine, with the very name that the move is asked to use.
network = sh("vx network list --json | jq -r '.networks[]|select(.name==\"transplant\").id'") or json.loads(sh("vx network create --name transplant --json"))["id"]
disk = json.loads(sh("vx disk from-image docker.io/library/busybox:1.37 --name theirs --json"))["id"]
sh(f"vx disk wait {disk}")
theirs = json.loads(sh(f"vx machine create {disk} --name theirs --cpus 1 --memory 512M --net eth0={network} --wait --json -- sleep 99999"))["id"]
r = run("move", "ledger", "--name", "theirs", "--rehearse")
phase = json.loads(sh(f"vx machine get {theirs} --json"))
check(r.returncode == 0 and "running" in json.dumps(phase), f"a rehearsal under a name that is taken leaves the other machine alone {r.stderr[-300:] if r.returncode else ''}")
drop(theirs)

sh("docker volume create both; docker rm -f one two", check=False)
sh("for n in one two; do docker run -d --name $n -v both:/both python:3.13-alpine sleep 9999; done")
r = run("move", "one", "--rehearse", *a.flags)
check(r.returncode == 1 and "shares /both with the container two" in r.stderr, f"a volume in use by two containers is not taken apart: {r.stderr.strip()}")
sh("docker rm -f one two; docker volume rm both")

# What cannot move is refused before anything is touched, with the reason.
for options, why in [("--privileged", "privileged"), ("--device /dev/null", "devices"), ("-t", "terminal"), ("--network host", "network with host"), ("--network container:ledger", "network with container"),
                     ("--pid host", "processes with host"), ("--ipc host", "memory segments with host"), ("--uts host", "host's name"), ("--cap-add NET_ADMIN", "CAP_NET_ADMIN")]:
    sh(f"docker rm -f odd; docker run -d --name odd {options} python:3.13-alpine sleep 9999")
    r = run("move", "odd", *a.flags)
    check(r.returncode == 1 and why in r.stderr and sh("docker inspect -f '{{.State.Status}}' odd") == "running", f"refused with {options}: {r.stderr.strip()[-150:]}")
ring = "import ctypes, time; c = ctypes.CDLL(None); print(c.syscall(425, 1, ctypes.create_string_buffer(120)), flush=True); time.sleep(9999)"
sh("docker rm -f odd"); sh(f"docker run -d --name odd --security-opt seccomp=unconfined python:3.13-alpine python3 -c '{ring}'"); time.sleep(2)
r = run("move", "odd", *a.flags)
check(int(sh("docker logs odd")) > 2 and r.returncode == 1 and "io_uring" in r.stderr and sh("docker inspect -f '{{.State.Status}}' odd") == "running", f"refused with io_uring: {r.stderr.strip()[-150:]}")
sh("docker rm -f odd; docker run -d --name odd --network container:ledger python:3.13-alpine sleep 9999")
r = run("move", "ledger", *a.flags)
check(r.returncode == 1 and "the container odd is in its network" in r.stderr, f"nobody is left behind without a network: {r.stderr.strip()[-150:]}")
for share, where in ("pid", "among its processes"), ("ipc", "in its memory segments"):
    sh("docker rm -f lends odd; docker run -d --name lends --ipc shareable python:3.13-alpine sleep 9999")
    sh(f"docker run -d --name odd --{share} container:lends python:3.13-alpine sleep 9999")
    r = run("move", "lends", *a.flags)
    check(r.returncode == 1 and f"the container odd is {where}" in r.stderr, f"nobody is left behind by --{share}: {r.stderr.strip()[-150:]}")
sh("docker rm -f lends")
sh("docker rm -f odd; docker network create --ipv6 six && docker run -d --name odd --network six python:3.13-alpine sleep 9999")
r = run("move", "odd", *a.flags)
check(r.returncode == 1 and "IPv6" in r.stderr, f"refused with IPv6: {r.stderr.strip()[-150:]}")
sh("docker rm -f odd; docker network rm six")

# A helper that has done its work and ends as soon as it runs in the machine is no reason to give up. One that crashes there is, if it does
# so before the machine says that all of them run. On a slow server it may take longer, so it gets three tries.
HELPER = "import os, signal, time\nkernel = os.uname().release\nif os.fork() == 0:\n  while os.uname().release == kernel: time.sleep(0.001)\n  %s\nwhile True: time.sleep(9)"
for end, good in ("os._exit(0)", True), ("os.kill(os.getpid(), signal.SIGSEGV)", False):
    sh("docker rm -f helper", check=False)
    subprocess.run(["docker", "run", "-d", "--name", "helper", "python:3.13-alpine", "python", "-c", HELPER % end], check=True, capture_output=True)
    time.sleep(1)
    for _ in range(1 if good else 3):
        r = run("move", "helper", "--rehearse", *a.flags)
        said = [line for line in r.stderr.splitlines() if "ended" in line or "crashed" in line]
        if said:
            break
    check(len(said) == 1 and (r.returncode == 0 and "had finished" in said[0] if good else r.returncode == 1 and "crashed" in said[0]) and
          len(sh("docker top helper").splitlines()) == 3, f"a helper that {'ends' if good else 'crashes'} there: {said or r.stderr[-300:]}")
sh("docker rm -f helper")

# Its limits are changed while it runs. The file that the runtime got when it started does not say so.
sh("docker update --memory 300m --memory-swap 400m --memory-reservation 200m --cpus 1.5 --cpu-shares 700 --cpuset-cpus 1 --pids-limit 200 ledger")
ask = f"ip netns exec outside python3 {here}/ask.py 192.0.2.1 about"
was = json.loads(sh(ask))
r = run("move", "ledger", "--json", *a.flags)
if r.returncode:
    raise SystemExit(r.stderr)
machine, address = json.loads(r.stdout)["machine"], json.loads(r.stdout)["address"]
well("after the move")
now = json.loads(sh(ask))
differ = {k: (was[k], now.get(k)) for k in was if was[k] != now.get(k)}
check(not differ and was["cpu.max"] == "150000 100000", f"its limits, rights, signals, priority and score for the kernel's memory killer are what they were {differ or ''}")

r = run("recover")
check(r.returncode == 0 and not r.stderr, f"recover has nothing to do {r.stderr}")

table = next(t for t in sh("nft list tables netdev").split() if t.startswith("transplant_"))
sh(f"nft delete table netdev {table}; nft delete table inet {table}; nft delete table bridge {table}", check=False)
state = json.loads(run("status").stdout)[0]
check(state["Owner"] == "moved", f"with its firewall rules gone, the host still knows who has the connection: {state['Owner']}")
r = run("recover")
check(r.returncode == 0 and "made again" in r.stderr and "chain moved" in sh(f"nft list table netdev {table}"), f"recover makes them again: {r.stderr.strip()}")
well("after the firewall was wiped")

sh("ip link del $(ip -o link show type vxlan | grep -o 'tp[0-9a-f]*' | head -1)")
sh(f"nft delete table netdev {table}")
r = run("recover")
check(r.returncode == 0, f"the tunnel gone too: {r.stderr.strip()}")
well("after the tunnel was lost")

# The old copy, started again beside the new one.
sh("docker unpause ledger")
time.sleep(1)
well("with the original unpaused by hand")
sh("docker pause ledger")

# A second container moves while somebody runs recover for the first.
sh("docker rm -f other", check=False)
sh("docker run -d --name other python:3.13-alpine python -c 'import time; time.sleep(9999)'")
other = subprocess.Popen([a.transplant, "move", "other", "--rehearse"], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
time.sleep(3)
r = run("recover")
said = other.communicate()[1]
check("under way" in r.stderr and other.returncode == 0, f"recover leaves a move alone that is under way: {r.stderr.strip()} {said[-200:] if other.returncode else ''}")
sh("docker rm -f other")

last = world.end()
check(not last["wrong"], f"{last['answered']} requests answered, none lost or repeated {last['wrong'] or ''}")

# Somebody restarts the original, which has not forgotten its address. New clients must get the copy, every time.
sh("docker unpause ledger; docker restart -t 1 ledger")
answers = sh(f"for i in $(seq 30); do ip netns exec outside python3 {here}/ask.py 192.0.2.1; sleep 0.05; done").splitlines()
good = [x for x in answers if len(x.split()) == 6 and x.split()[4] == last["last"]]
runs = sh("docker inspect -f '{{.State.Running}}' ledger")
check(runs == "true" and len(good) == 30, f"with the original restarted by hand, {len(good)} of {len(answers)} new clients reach the copy {'' if len(good) == 30 else answers[:5]}")

# Forget: nothing of the move is left on this host.
r = run("forget", "ledger", "--yes")
left = sh("nft list tables | grep transplant_; ip -o link | grep ' tp[0-9a-f]'; ip rule | grep fwmark; docker ps -aq --filter name=ledger", check=False)
check(r.returncode == 0 and not left, f"forget leaves nothing behind {r.stderr} {left}")
drop(machine)

# The original ends by itself while it is paused for the move, when its restart policy is set aside.
world = World()
was = patient()
halted = subprocess.Popen([a.transplant, "move", "ledger", *a.flags], env=dict(os.environ, TRANSPLANT_WORKER="1", TRANSPLANT_HALT="copy:before"), stderr=subprocess.PIPE, text=True)
while open(f"/proc/{halted.pid}/stat").read().rsplit(")", 1)[1].split()[0] != "T":
    time.sleep(0.02)
sh("kill -9 $(docker inspect -f '{{.State.Pid}}' ledger)")
time.sleep(0.5)
os.kill(halted.pid, signal.SIGCONT)
said = halted.communicate()[1]
world.clients.kill()
answer, policy = patient(), sh("docker inspect -f '{{.HostConfig.RestartPolicy.Name}} {{.State.Paused}}' ledger")
check(halted.returncode == 1 and "is started again" in said and answer.split()[3:4] not in ([], was.split()[3:4]) and answer.split()[4:5] == [os.uname().release] and policy == "unless-stopped false" and run("status").stdout.strip() == "[]",
      f"the original ended during the pause: it is started again, as its restart policy wants ({answer}) {policy} {said if 'is started again' not in said else ''}")

# The machine ends exactly between the commit and the release. The copy never spoke, so the original goes on by itself.
world = World()
halted = subprocess.Popen([a.transplant, "move", "ledger"], env=dict(os.environ, TRANSPLANT_WORKER="1", TRANSPLANT_HALT="commit:before"), stderr=subprocess.PIPE, text=True)
while open(f"/proc/{halted.pid}/stat").read().rsplit(")", 1)[1].split()[0] != "T":
    time.sleep(0.02)
sh(f"vx machine stop {json.loads(run('status').stdout)[0]['MachineID']} --force --wait")
os.kill(halted.pid, signal.SIGCONT)
said = halted.communicate()[1].strip().splitlines()
time.sleep(1)
last = world.end()
left = sh("nft list tables | grep transplant_; ip -o link | grep ' tp[0-9a-f]'; ls /var/lib/transplant/*/journal.json 2>/dev/null; vx machine list --json | jq -r '.machines[].name'", check=False)
check(halted.returncode == 1 and not last["wrong"] and last["last"] == os.uname().release and last["secrets"] == 1 and not left,
      f"the machine ended between commit and release: the original goes on, {last['answered']} requests, none lost, longest wait {last['longest_ms']} ms {said[-2:] if last['wrong'] or left else ''} {last['wrong'] or ''} {left}")

# The same after the copy has spoken. Now the original must stay silent, and the machine brings the copy back.
world = World()
subprocess.run([a.transplant, "move", "ledger"], env=dict(os.environ, TRANSPLANT_WORKER="1", TRANSPLANT_DIE="release:after"), capture_output=True)
m = json.loads(run("status").stdout)[0]["MachineID"]
sh(f"vx machine stop {m} --force --wait")
r = run("recover")
world.clients.kill()
silent = sh(f"ip netns exec outside python3 {here}/ask.py 192.0.2.1")
sh(f"vx machine start {m} --wait")
again = run("recover")
answer = patient()
check(r.returncode == 1 and "does not go on for it" in r.stderr and silent.startswith("nobody") and again.returncode == 0 and len(answer.split()) == 6 and answer.split()[4] != os.uname().release,
      f"the machine ended after the copy spoke: the original keeps silent ({silent}), and the machine started again answers ({answer}) {again.stderr if again.returncode else ''}")
run("forget", "ledger", "--yes")
drop(m)

# A fork that is killed when it is done, and then this host loses its gate, as in a restart. The address stays with the original.
world = World()
subprocess.run([a.transplant, "fork", "ledger"], env=dict(os.environ, TRANSPLANT_WORKER="1", TRANSPLANT_DIE="fork:after"), capture_output=True)
owner = json.loads(run("status").stdout)[0]["Owner"]
sh("for f in netdev inet bridge; do nft delete table $f transplant_$(docker inspect -f '{{.Id}}' ledger | cut -c-12); done", check=False)
r = run("recover")
last = world.end()
check(owner == "nobody" and r.returncode == 0 and not last["wrong"] and last["last"] == os.uname().release and "[]" in run("status").stdout,
      f"a fork that was killed and lost its gate leaves the address with the original: {last['answered']} requests, {last['wrong'] or 'none lost'} {r.stderr if r.returncode else ''}")

# virtax fails while the disk is made that machines start from. A CRIU with one byte more counts as another version of it.
def names():
    return sorted(sh(f"vx {kind} list --json | jq -r '.{kind}s[].name'") for kind in ("disk", "machine"))


with tempfile.TemporaryDirectory() as odd:
    sh(f"cp {os.path.dirname(a.transplant)}/criu {odd}/criu; echo >> {odd}/criu; printf '#!/bin/sh\\ncase \"$1 $2\" in \"machine exec\") echo no luck >&2; exit 1;; esac; exec {sh('command -v vx')} \"$@\"\\n' > {odd}/vx; chmod +x {odd}/vx")
    before = names()
    r = subprocess.run([a.transplant, "move", "ledger", "--criu", f"{odd}/criu"], capture_output=True, text=True, env=dict(os.environ, PATH=f"{odd}:{os.environ['PATH']}"))
    check(r.returncode == 1 and "no luck" in r.stderr and names() == before, f"a first move that fails leaves nothing in virtax: {r.stderr.strip().splitlines()[-1]} {names() if names() != before else ''}")
sh("docker rm -f ledger")
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
