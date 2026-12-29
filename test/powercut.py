# The old host loses its power in the middle of a move. Two halves, with the power cut between them. Runs as root on the old host.
#   powercut.py cut STEP:before|after [--transplant PATH] -- FLAGS FOR transplant move     the machine is gone after this
#   powercut.py judge [--lost]                                                             after it has started again
# With --lost nobody reaches the machine's agent any more, and then the machine is stopped for good: "recover NAME --original" is what is left.
# The program appends to a file and makes sure that it is on the disk before it answers. So every answer has to be found later
# in the files of whoever goes on. The answers are kept on the disk too, by a client that makes sure of each before the next.
import argparse, json, os, signal, subprocess, sys, time

from moves import sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("half", choices=["cut", "judge"])
p.add_argument("at", nargs="?", default="commit:after")
p.add_argument("--policy", default="unless-stopped", help="when Docker starts the program again")
p.add_argument("--lost", action="store_true")
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("flags", nargs="*")
a = p.parse_args()
KEPT = "/var/tmp/powercut.json"

PROGRAM = """
import os, socket, sys
f = open('/data/log', 'a+'); f.seek(0); n = len(f.readlines())
s = socket.create_server(('', 7000))
while True:
    c, _ = s.accept()
    for line in c.makefile('r'):
        n += 1
        f.write(line); f.flush(); os.fsync(f.fileno())
        c.sendall(f'{n} {os.uname().release}\\\\n'.encode())
"""
CLIENT = """
import os, socket, sys
s = socket.create_connection(('paper', 7000), 5); f = s.makefile('r'); out = os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | os.O_TRUNC)
for n in range(1, 10**9):
    s.sendall(f'{n}\\\\n'.encode())
    answer = f.readline(); os.pwrite(out, (answer.strip() + ' ' * 40 + '\\\\n').encode(), 0); os.fsync(out)
"""

if a.half == "cut":
    sh("docker rm -fv paper paper-client; docker volume rm paper; docker network create paper; docker volume create paper", check=False)
    sh(f'docker run -d --name paper --network paper --restart {a.policy} -v paper:/data python:3.13-alpine python -uc "{PROGRAM}"')
    time.sleep(1)
    sh(f'docker run -d --name paper-client --network paper -v /var/tmp:/kept python:3.13-alpine python -uc "{CLIENT}" /kept/powercut.answers')
    time.sleep(1)
    said = open("/var/tmp/powercut.log", "w+")
    move = subprocess.Popen([a.transplant, "move", "paper", *a.flags], env=dict(os.environ, TRANSPLANT_WORKER="1", TRANSPLANT_HALT=a.at), stderr=said)
    began = time.monotonic()
    while open(f"/proc/{move.pid}/stat").read().rsplit(")", 1)[1].split()[0] != "T":
        if move.poll() is not None:
            sys.exit(f"the move ended before it came to {a.at}: {open(said.name).read()}")
        if time.monotonic() - began > 900:  # on a server that is a virtual one inside a virtual one, minutes are normal
            pressure = "".join(f"{x}: {open('/proc/pressure/' + x).readline()}" for x in ("cpu", "io", "memory"))
            move.send_signal(signal.SIGQUIT)  # Go says then what each part of it is waiting for
            move.wait()
            sys.exit(f"the move does not come to {a.at}: {open(said.name).read()}\n{pressure}")
        time.sleep(0.01)
    s = json.loads(sh(f"{a.transplant} status"))[0]
    with open(KEPT, "w") as f:
        json.dump({"at": a.at, "owner": s["Owner"], "released": s["Copy"]["Released"], "machine": s["MachineID"], "kernel": os.uname().release, "policy": a.policy}, f)
        f.flush()
        os.fsync(f.fileno())
    print(f"halted at {a.at}: {s['Owner']} has the connection, the copy {'was' if s['Copy']['Released'] else 'was not'} released. The power goes now", flush=True)
    time.sleep(0.3)  # not a sync: what is not on the disk now is lost
    open("/proc/sysrq-trigger", "w").write("b")

was = json.load(open(KEPT))
answered = int((open("/var/tmp/powercut.answers").read().split() or ["0"])[0])
state = lambda: sh("docker inspect -f '{{.State.Running}} {{.HostConfig.RestartPolicy.Name}}' paper")


def lines(log):
    """The numbers in the file. The program may have been stopped after it wrote a line and before it made sure that it is on the disk. Nobody was
    told about that one, and after a power cut the file system may have its length and not its text. No more than this one line may be like that."""
    all = log.split()
    if all and "\0" in all[-1] and len(all[-1]) <= len(f"{len(all)}\n"):
        print(f"line {len(all)}, which nobody was told about, was not on the disk yet", flush=True)
        all.pop()
    return [int(x) if x.isdigit() else x for x in all]


if a.lost:
    wrong = []
    agent, port = json.loads(sh("cat /var/lib/transplant/*/journal.json"))["Machine"]["Agent"].rsplit(":", 1)
    sh(f"nft 'add table inet cut; add chain inet cut o {{ type filter hook output priority -400; }}; add rule inet cut o ip daddr {agent} tcp dport {port} drop'")

    def ends(words, good, has, what):
        r = subprocess.run([a.transplant, "recover", *words], capture_output=True, text=True)
        now = state()
        print(f"{what}: {r.stderr.strip()} [{now}]", flush=True)
        if (r.returncode == 0) != good or has not in r.stderr or now.startswith("true") != good:
            wrong.append(what)

    ends([], False, "paper --original", "nobody can say whether it has moved")
    ends(["paper", "--original"], False, "vx machine stop", "somebody says that the machine will never run again, and virtax says that it runs")
    sh(f"vx machine stop {was['machine']} --force --wait")
    ends(["paper", "--original"], True, "is started", "the machine is stopped for good, and somebody says so")
    sh("nft delete table inet cut")
    there = lines(sh("docker run --rm -v paper:/data python:3.13-alpine cat /data/log"))
    if len(there) < 20 or there != list(range(1, len(there) + 1)):
        wrong.append(f"the file of the original has {len(there)} lines, the last ones are {there[-3:]}")
    if not was["released"] and len(there) < answered:  # or the copy has given some of the answers
        wrong.append(f"{answered} answers were given, and the file has {len(there)} lines")
    if state().split()[1:] != [was["policy"]] or was["machine"] in sh("vx machine list --json"):
        wrong.append(f"not all is as it was: {state()}")
    print(f"{'FAIL' if wrong else 'PASS'}  the power went at {was['at']}, and then the machine was lost: the original goes on only when somebody says so and virtax does not know better {wrong or ''}")
    sys.exit(1 if wrong else 0)

began = time.monotonic()
while (r := subprocess.run([a.transplant, "recover"], capture_output=True, text=True)).returncode and time.monotonic() - began < 240:
    time.sleep(5)  # as transplant watch does. If virtax is on this server too, it needs a while
print(r.stderr.strip() + f"  ({time.monotonic() - began:.0f} s)")
wrong = [] if r.returncode == 0 else ["recover failed"]
state = state()
machines = [m["id"] for m in json.loads(sh("vx machine list --json")).get("machines", [])]
if was["released"]:
    log = sh(f"vx machine exec --no-terminal {was['machine']} -- sh -c 'cat /var/lib/transplant/binds/*/log'")
    if state.startswith("true"):
        wrong.append("the original runs beside the copy")
else:
    log = sh("docker run --rm -v paper:/data python:3.13-alpine cat /data/log")
    if state != f"true {was['policy']}":
        wrong.append(f"the original does not run: {state}")
    if was["machine"] in machines:
        wrong.append("the machine is left over")
there = lines(log)
if answered < 20:
    wrong.append(f"only {answered} answers were written down, which proves nothing")
if there != list(range(1, len(there) + 1)) or len(there) < answered:
    wrong.append(f"{answered} answers were given, and the file has {len(there)} lines, the last ones are {there[-3:]}")
print(f"{'FAIL' if wrong else 'PASS'}  the power went at {was['at']}: {'the copy' if was['released'] else 'the original'} goes on, with all {answered} answers in its file {wrong or ''}")
sys.exit(1 if wrong else 0)
