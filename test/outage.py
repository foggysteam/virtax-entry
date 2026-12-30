# The old host goes down. It is a virtual machine here (OLD=1 test/cluster-up.sh), and this drives it from outside.
#   outage.py power      it loses its power at every moment of a move that matters, starts again, and has to know who goes on
#   outage.py restart    its Docker, the watcher and all of it start again after a move
#   outage.py shop       a stack of docker compose, one of three moved, goes through what happens to a stack, two restarts among it
#   outage.py off        a container leaves it, and then it is switched off for good
#   outage.py left       a container leaves it, and in the next moment it loses its power
#   outage.py away       a program of many processes moves to a machine that is far away
#   outage.py alone      virtax is on it as well (ALONE=1 test/cluster-up.sh), and all of it starts again, twice
# The first one goes there too, and then virtax and its machines lose their power with it.
import json, os, shlex, signal, subprocess, sys, time

from moves import Asker, drop, sh

here = os.path.dirname(os.path.abspath(__file__))
OLD, KEY = os.environ["OLD"], os.environ["OLD_KEY"]
SSH = ["-i", KEY, "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR", "-o", "ConnectTimeout=3", "-o", "ServerAliveInterval=2", "-o", "ServerAliveCountMax=3"]
wrong = 0


def check(good, text):
    global wrong
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    wrong += not good


def old(command):
    return subprocess.run(["ssh", *SSH, f"ubuntu@{OLD}", "sudo bash -c " + shlex.quote(f". /root/virtax.env; cd /root/transplant; {command}")], capture_output=True, text=True)


def boot():
    return old("cat /proc/sys/kernel/random/boot_id").stdout.strip()


def again(before):
    """Waits until it has started again."""
    began = time.monotonic()
    while boot() in ("", before) or old("docker info").returncode:
        if time.monotonic() - began > 180:
            raise SystemExit("the old host does not come back")
        time.sleep(1)


def said(r):
    print("      " + "\n      ".join((r.stdout + r.stderr).strip().splitlines()), flush=True)


subprocess.run(["scp", "-q", "-r", *SSH, os.path.join(here, "..", "out"), here, f"ubuntu@{OLD}:"], check=True)
subprocess.run(["ssh", *SSH, f"ubuntu@{OLD}", "sudo sh -c 'mkdir -p /root/transplant; rm -rf /root/transplant/*; mv out test /root/transplant/; chown -R root: /root/transplant'"], check=True)
ALONE = "VIRTAX_API" not in os.environ
print("the old host: " + old(f"echo $(uname -r), Docker $(docker version -f '{{{{.Server.Version}}}}'), {'and all of virtax:' if ALONE else 'and of virtax only'} $(vx version | head -1)").stdout.strip(), flush=True)

if sys.argv[1] == "power":
    # The first move on a server makes the disk that all machines start from. That downloads a system, and has nothing to do with this.
    began = time.monotonic()
    r = old("docker run -d --name first python:3.13-alpine sleep infinity && out/transplant move first --rehearse; docker rm -f first")
    said(r)
    print(f"      that was the first rehearsal, and took {time.monotonic() - began:.0f} s", flush=True)
    for at in sys.argv[2:] or ["pause:after", "copy:after", "restore:after", "commit:before", "commit:after", "release:before", "release:after"]:
        before = boot()
        lost, at = at.startswith("lost:"), at.removeprefix("lost:")
        r = old(f"python3 -u test/powercut.py cut {at} --policy {'no' if lost else 'unless-stopped'}")
        said(r)
        if "The power goes now" not in r.stdout:
            check(False, f"the power did not go at {at}")
            said(old("out/transplant recover; out/transplant status; vx cluster pool; vx machine list; dmesg | tail -5"))
            continue
        again(before)
        r = old(f"python3 -u test/powercut.py judge{' --lost' if lost else ''}")
        if lost:
            said(r)
        check(r.returncode == 0, r.stdout.strip().splitlines()[-1] if r.stdout.strip() else r.stderr[-500:])
        if r.returncode:
            said(r)
        old("out/transplant forget paper --yes")
        old("for m in $(vx machine list --json | jq -r '.machines[].id'); do vx machine stop $m --force --wait; vx machine remove $m --disks all; done; sleep 2")

if sys.argv[1] == "left":
    for n in range(int((sys.argv[2:] or ["4"])[0])):
        r = old("docker run -d --name ledger --restart unless-stopped -p 7000:7000 -v /root/transplant/test/ledger.py:/ledger.py:ro python:3.13-alpine python -u /ledger.py")
        id = r.stdout.strip()[-64:]
        check(r.returncode == 0, f"a container of that name starts: {id[:12]} {r.stderr.strip()[-300:]}")
        time.sleep(2)
        r = old("out/transplant move ledger 2>&1 && out/transplant open ledger --from 10.200.0.1 2>&1 && out/transplant leave ledger --quiet-for 1s 2>&1")
        check(r.returncode == 0, "it moves and leaves: " + r.stdout.strip().splitlines()[-1])
        before = boot()
        old("echo b > /proc/sysrq-trigger")
        again(before)
        r = old("docker ps -aq --no-trunc; ls /var/lib/docker/containers; ls /var/lib/transplant; docker ps -a")
        check(id not in r.stdout, f"after the power cut Docker does not know it any more: {r.stdout.split()}")
        old("systemctl stop docker.socket docker; rm -rf /var/lib/docker/containers/*; systemctl start docker")  # for the next try, if it does
        old("for m in $(vx machine list --json | jq -r '.machines[].id'); do vx machine stop $m --force --wait; vx machine remove $m --disks all; done; sleep 2")

if sys.argv[1] == "away":
    # All that goes to the old host comes later, by so many milliseconds. Its network card is a device of this host.
    for later in sys.argv[2:] or ["0", "20"]:
        if later != "0":
            sh(f"modprobe sch_netem; tc qdisc replace dev old root netem delay {later}ms limit 100000")
        rtt = subprocess.run(["ping", "-c", "3", "-q", OLD], capture_output=True, text=True).stdout.strip().splitlines()[-1]
        print(f"      {later} ms later: {rtt}", flush=True)
        r = old("python3 -u test/away.py")
        said(r)
        check(r.returncode == 0, f"test/away.py, {later} ms later")

parts = {"restart": ("services", "asleep", "judge"), "shop": ("first", "second", "last"), "alone": ("first", "second", "last")}.get(sys.argv[1], ())
if sys.argv[1] == "shop":
    r = old("DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends docker-compose-v2 docker-buildx >/dev/null && docker compose version")
    check(r.returncode == 0, f"the old host has docker compose: {(r.stdout + r.stderr).strip()[-300:]}")
for part in parts:
    before = boot()
    r = old(f"python3 -u test/{sys.argv[1]}.py {part}")
    said(r)
    good = '"failed": 0' in r.stdout and "FAIL" not in r.stdout
    check(good, f"test/{sys.argv[1]}.py {part}")
    if not good:
        said(old("journalctl -u transplant -b --no-pager | tail -30; out/transplant status; docker ps -a; vx node list; vx machine list; ip route; ip -br addr; nft list tables"))
    if part != parts[-1]:
        again(before)

if sys.argv[1] == "off":
    old("docker run -d --name ledger --restart unless-stopped -p 7000:7000 -v /root/transplant/test/ledger.py:/ledger.py:ro python:3.13-alpine python -u /ledger.py")
    time.sleep(2)
    first = Asker(f"{OLD}:7000")
    began = first.ask()
    said(old("out/transplant move ledger"))
    now = first.ask()
    check(now.get("here") == 2 and now["secret"] == began["secret"] and now["kernel"] != began["kernel"], f"moved, and the connection to the old host goes on: {now}")
    r = old("out/transplant open ledger --from 10.200.0.1 --json")
    at = json.loads(r.stdout)["7000"]
    second = Asker(at)
    check(second.ask().get("secret") == began["secret"], f"it answers at {at} as well")
    first.p.kill()
    time.sleep(3)
    r = old("out/transplant leave ledger --quiet-for 2s")
    check(r.returncode == 0, r.stderr.strip())
    machine = next(p["to"]["machine"] for p in json.loads(sh("vx port list --json"))["ports"] if "transplant-open" in p["labels"])
    os.kill(int(open(os.environ["OLD_PID"]).read()), signal.SIGKILL)
    time.sleep(1)
    check(subprocess.run(["ping", "-c", "2", "-W", "1", OLD], capture_output=True).returncode != 0, "the old host is switched off, and answers nobody")
    longest, asked, until = 0, 0, time.monotonic() + 30
    while time.monotonic() < until:
        began_at = time.monotonic()
        now = second.ask()
        longest, asked = max(longest, time.monotonic() - began_at), asked + 1
        if now.get("here") != asked + 1 or now["total"] != asked + 3 or now["secret"] != began["secret"]:
            break
        time.sleep(0.02)
    check(now.get("total") == asked + 3 and time.monotonic() >= until, f"{asked} more requests in 30 s on the connection from before that, none lost, longest wait {1000 * longest:.0f} ms: {now}")
    fresh = Asker(at).ask()
    check(fresh.get("secret") == began["secret"] and fresh["total"] == now["total"] + 1, f"and a new connection finds the same program: {fresh}")
    drop(machine)

print(json.dumps({"failed": wrong}))
sys.exit(1 if wrong else 0)
