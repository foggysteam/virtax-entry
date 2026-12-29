# What goes wrong without anybody being killed, and what must not get lost on the way: a step that fails, a network that is
# cut, a client that waits for a slow answer, a way back that was a mistake, and somebody who works on the old copy in Docker.
# Runs as root on the old host.
#   unhappy.py [--only WORD] [--transplant PATH]
import argparse, glob, json, os, signal, socket, subprocess, sys, threading, time

from moves import Asker, World, drop, here, outside, patient, sh

p = argparse.ArgumentParser()
p.add_argument("--only", default="")
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
a = p.parse_args()
wrong, host = [], os.uname().release


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def run(*words, **env):
    r = subprocess.run([a.transplant, *words], capture_output=True, text=True, env=os.environ | env)
    r.said = r.stderr.strip().splitlines()
    return r


def halted(guard):
    """Waits until the mover has stopped itself where TRANSPLANT_HALT says, and returns its process id."""
    end = time.monotonic() + 120
    while not (pid := sh(f"pgrep -P {guard.pid} transplant", check=False)) or open(f"/proc/{pid}/stat").read().rsplit(")", 1)[1].split()[0] != "T":
        if guard.poll() is not None or time.monotonic() > end:
            guard.kill()
            raise SystemExit(f"the move did not get to where it was to stop: {guard.communicate()[1][-600:]}")
        time.sleep(0.02)
    return int(pid)


def status():
    return json.loads(run("status").stdout)


def inspect(name, what):
    return sh(f"docker inspect -f '{{{{{what}}}}}' {name}", check=False)


def leftovers():
    found = sh("nft list tables | grep transplant_; ip -o link | grep ' tp[0-9a-f]'; ip rule | grep fwmark; ls /var/lib/transplant/*/journal.json 2>/dev/null", check=False)
    return found + "".join(m["name"] for m in json.loads(sh("vx machine list --json"))["machines"] if m["name"].startswith("ledger"))


def gone():
    """Ends what a part has left on purpose."""
    for s in status():
        run("forget", s["Container"], "--yes")
        drop(s["MachineID"])


def failing_steps():
    # The mover itself goes on, but something fails, and for some also what cleans up after it.
    for fails, copy in {"prepare,undo": False, "copy,undo": False, "restore": False, "restore,undo": False, "commit": True, "release": True}.items():
        world = World()
        r = run("move", "ledger", TRANSPLANT_FAIL=fails)
        time.sleep(1)
        last = world.end()
        good = r.returncode == (1 if fails == "restore" else 3) and not last["wrong"] and (last["last"] != host) == copy and last["longest_ms"] < 5000
        left = "" if copy else leftovers()
        check(good and not left, f"{' and '.join(fails.split(','))} fail{'s' if ',' not in fails else ''}: the {'copy' if copy else 'original'} goes on, {last['answered']} requests, none lost, longest wait {last['longest_ms']} ms {'' if good else (r.returncode, r.said[-4:], last['wrong'])} {left}")
        gone()


def cut_network():
    # Nothing goes from here to the machine, or to the server it is on, for 17 seconds, and the mover gives up after 15. While the program
    # stands still it does so earlier: in the pause, and also in a round before it, when CRIU has just stopped the program.
    for at, copy in {"memory:stopped": False, "copy:before": False, "commit:after": True}.items():
        world = World()
        guard = subprocess.Popen([a.transplant, "move", "ledger"], env=os.environ | {"TRANSPLANT_HALT": at}, stderr=subprocess.PIPE, text=True)
        pid = halted(guard)
        agent = json.load(open(sh("ls /var/lib/transplant/*/journal.json")))["Machine"]["Agent"].rsplit(":", 1)[0]
        sh(f"nft 'add table inet cut; add chain inet cut o {{ type filter hook output priority -400; }}; add rule inet cut o ip daddr {agent} drop'")
        os.kill(pid, signal.SIGCONT)
        began = time.monotonic()
        time.sleep(17)
        during = world.say("look")
        sh("nft delete table inet cut")
        said = guard.communicate()[1].strip().splitlines()
        took = time.monotonic() - began
        time.sleep(3)
        run("recover")
        last = world.end()
        good = not last["wrong"] and (last["last"] != host) == copy and took < 90 and (copy or last["longest_ms"] < 7000)
        left = "" if copy else leftovers()
        waited = f"which waited {during['waiting_ms'] / 1000:.1f} s at that moment" if copy else f"longest wait {last['longest_ms'] / 1000:.1f} s"
        check(good and not left, f"the network is cut for 17 s at {at}: the {'copy' if copy else 'original'} goes on, {last['answered']} requests, none lost, {waited}; ended after {took:.0f} s {'' if good else (guard.returncode, said[-6:], last['wrong'])} {left}")
        gone()


def machine_gone():
    # The machine ends. In a round when CRIU has just stopped the program, at the start of the pause, and right after the commit, when nobody
    # has heard the copy yet. Each time the original goes on, and soon: nobody waits until a connection to a dead machine gives up.
    for at in "memory:stopped", "copy:before", "commit:after":
        world = World()
        guard = subprocess.Popen([a.transplant, "move", "ledger"], env=os.environ | {"TRANSPLANT_HALT": at}, stderr=subprocess.PIPE, text=True)
        pid = halted(guard)
        sh(f"vx machine stop {status()[0]['MachineID']} --force --wait")
        os.kill(pid, signal.SIGCONT)
        began = time.monotonic()
        said = guard.communicate()[1].strip().splitlines()
        took = time.monotonic() - began
        time.sleep(1)
        last = world.end()
        check(not last["wrong"] and last["last"] == host and took < 5 and last["longest_ms"] < 3000 and not leftovers(),
              f"the machine stops at {at}: the original goes on, {last['answered']} requests, none lost, longest wait {last['longest_ms']} ms, over after {took:.1f} s: {said[-1:]} {leftovers()}")
        gone()


def lost_machine():
    # Clients have answers from the copy, and then nobody can reach its agent, before the move is complete. The copy goes on meanwhile. If
    # somebody says that its machine will never run again, virtax knows better. Then the machine is really gone, and nothing but that word
    # lets the original go on.
    world = World()
    guard = subprocess.Popen([a.transplant, "move", "ledger"], env=os.environ | {"TRANSPLANT_HALT": "release:after"}, stderr=subprocess.PIPE, text=True)
    pid = halted(guard)
    x = json.load(open(sh("ls /var/lib/transplant/*/journal.json")))["Machine"]
    agent, port = x["Agent"].rsplit(":", 1)
    sh(f"nft 'add table inet cut; add chain inet cut o {{ type filter hook output priority -400; }}; add rule inet cut o ip daddr {agent} tcp dport {port} drop'")
    os.kill(pid, signal.SIGKILL)
    time.sleep(20)
    goes_on = guard.poll() is None  # it would try for ten minutes. Here nobody waits for that
    guard.kill()
    guard.communicate()
    r = run("recover", "ledger", "--original")
    last = world.end()
    check(goes_on and r.returncode and "vx machine stop" in r.said[-1] and not last["wrong"] and last["last"] != host and inspect("ledger", ".State.Paused") == "true" and status()[0]["MachineID"] == x["ID"],
          f"nobody reaches the machine's agent, but virtax says that it runs: the original does not go on, whoever asks for it. The copy does: {last['answered']} requests, none lost {last['wrong'] or ''} {goes_on} {r.said[-1:]}")
    sh(f"vx machine stop {x['ID']} --force --wait")
    r = run("recover")
    check(r.returncode and "--original" in r.said[-1] and inspect("ledger", ".State.Paused") == "true", f"the machine has stopped for good: the original waits until somebody says so {r.said[-1:]}")
    r = run("recover", "ledger", "--original")
    now = patient().split()
    check(r.returncode == 0 and len(now) == 6 and now[4] == host and not leftovers(), f"somebody says so: the original goes on and answers new clients {now} {r.said[-2:]} {leftovers()}")
    sh("nft delete table inet cut", check=False)
    gone()


def silent_virtax():
    # The mover is killed while the program stands still, and at that moment virtax takes questions and answers none. What the mover had asked
    # must not hold up the one who comes after it.
    world = World()
    guard = subprocess.Popen([a.transplant, "move", "ledger"], env=os.environ | {"TRANSPLANT_HALT": "copy:before"}, stderr=subprocess.PIPE, text=True)
    pid = halted(guard)
    sh("systemctl kill -s STOP virtax-control")
    time.sleep(0.4)  # the mover asks 0.3 s after it began to hold the program. A short pause can be over by then, and here it must not be

    def asks():
        for path in glob.glob(f"/proc/{pid}/task/*/children"):
            try:
                if any(open(f"/proc/{child}/comm").read() == "vx\n" for child in open(path).read().split()):
                    return True
            except OSError:
                pass

    os.kill(pid, signal.SIGCONT)
    end = time.monotonic() + 5
    while not (hit := asks()) and time.monotonic() < end and guard.poll() is None:
        pass
    os.kill(pid, signal.SIGKILL)
    time.sleep(9)
    sh("systemctl kill -s CONT virtax-control")
    said = guard.communicate()[1].strip().splitlines()
    run("recover")
    last = world.end()
    check(hit and not last["wrong"] and last["last"] == host and last["longest_ms"] < 3000 and not leftovers(),
          f"virtax is silent when the mover is killed in the pause: the original goes on, {last['answered']} requests, none lost, longest wait {last['longest_ms']} ms {'' if hit else 'the moment was missed'} {last['wrong'] or ''} {said[-3:]} {leftovers()}")
    gone()


def slow_answer():
    # The client has asked, and the answer takes longer than the move. Nobody may take that for a container with nothing to do.
    program = "import socket, time; s = socket.create_server((\"\", 7000)); c, _ = s.accept(); f = c.makefile(\"r\"); [(time.sleep(float(x)), c.sendall(b\"done\\n\")) for x in f]"
    sh(f"docker rm -f slow; docker run -d --name slow python:3.13-alpine python -u -c '{program}'", check=False)
    time.sleep(1)
    c = socket.create_connection((inspect("slow", ".NetworkSettings.Networks.bridge.IPAddress"), 7000), 5)
    c.settimeout(60)
    began = time.monotonic()
    c.sendall(b"25\n")
    r = run("move", "slow")
    r.returncode and check(False, f"slow does not move: {r.said}")
    moved = time.monotonic() - began
    run("sleep", "slow", "--after", "2s")
    time.sleep(6)
    phase = json.loads(sh(f"vx machine get {status()[0]['MachineID']} --json"))["phase"]
    r = run("sleep", "slow")
    answer, took = c.recv(10), time.monotonic() - began
    check(moved < 17 and phase == "running" and r.returncode == 1 and "client spoke last" in r.stderr and answer == b"done\n" and took < 27,
          f"a client that asked before the move still waits after it, so it does not fall asleep: {r.said[-1:]} The answer that takes 25 s came after {took:.1f} s")
    for _ in range(40):
        time.sleep(0.5)
        if (phase := json.loads(sh(f"vx machine get {status()[0]['MachineID']} --json"))["phase"]) == "hibernated":
            break
    began = time.monotonic()
    c.sendall(b"0\n")
    check(phase == "hibernated" and c.recv(10) == b"done\n", f"once it has answered it falls asleep, and wakes for the next question: {time.monotonic() - began:.2f} s")
    gone()
    sh("docker rm -f slow")


def mptcp():
    # A server that listens with MPTCP, as those written in Go do. Ordinary clients come along, and one that speaks MPTCP holds it back.
    program = """
import os, socket, threading
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM, 262); s.bind(('', 7000)); s.listen()
def serve(c):
    for _ in c.makefile(): c.sendall(os.uname().release.encode() + b'\\n')
while True: threading.Thread(target=serve, args=s.accept()[:1]).start()
"""
    sh("docker rm -f multi", check=False)
    subprocess.run(["docker", "run", "-d", "--name", "multi", "python:3.13-alpine", "python", "-uc", program], check=True, stdout=subprocess.DEVNULL)
    time.sleep(1)
    address = inspect("multi", ".NetworkSettings.Networks.bridge.IPAddress")

    def client(protocol):
        c = socket.socket(socket.AF_INET, socket.SOCK_STREAM, protocol)
        c.settimeout(20)
        c.connect((address, 7000))
        return c

    def ask(c):
        c.sendall(b"who\n")
        return c.recv(100).decode().strip()

    plain, special = client(6), client(262)
    special.getsockopt(284, 1, 100)  # MPTCP_INFO: an error if it has fallen back to TCP
    before = ask(plain), ask(special)
    r = run("move", "multi")
    after = ask(plain), ask(special)
    check(r.returncode == 1 and before == after == (host, host), f"a client that speaks MPTCP holds its server back, and the original goes on for all: {[x for x in r.said if 'MPTCP' in x or 'proto' in x][:1] or r.said[-3:]}")
    special.close()
    time.sleep(1)
    r = run("move", "multi")
    now = [ask(plain), ask(client(6)), ask(client(262))]
    check(r.returncode == 0 and host not in now and len(set(now)) == 1, f"without it the server moves, and the connection from before, a new one and one that would like MPTCP are answered: {now} {r.said if r.returncode else ''}")
    gone()
    sh("docker rm -f multi")


def kernel_files():
    # What the machine's kernel does not have becomes an empty file. What /proc says of a thread is opened again once the thread is made,
    # and both descriptors of it stay one file. If a second process has it too that cannot be done, and the original has to go on.
    program = """
import os, socket, threading, time
ids = []
threading.Thread(target=lambda: (ids.append(threading.get_native_id()), time.sleep(99999)), daemon=True).start()
while not ids: time.sleep(0.01)
one, load = os.open(f'/proc/{os.getpid()}/task/{ids[0]}/stat', os.O_RDONLY), os.open('/proc/pressure/memory', os.O_RDONLY)
two, child = os.dup(one), os.fork()
while not child: time.sleep(99999)
c = socket.create_server(('', 7000)).accept()[0]
for line in c.makefile():
    if line == 'alone\\n': os.kill(child, 9); os.waitpid(child, 0)
    os.lseek(one, 0, 0)
    said = os.read(one, 3) + os.read(two, 999)
    good = said.startswith(b'%d (python' % ids[0]) and len(said.split()) > 40
    c.sendall(f"{os.uname().release} {good} {len(os.pread(load, 999, 0))} {os.get_inheritable(one)} {os.readlink(f'/proc/self/fd/{two}')}\\n".encode())
"""
    sh("docker rm -f files", check=False)
    subprocess.run(["docker", "run", "-d", "--name", "files", "python:3.13-alpine", "python", "-uc", program], check=True, stdout=subprocess.DEVNULL)
    time.sleep(1)
    c = socket.create_connection((inspect("files", ".NetworkSettings.Networks.bridge.IPAddress"), 7000), 20)

    def ask(word="look"):
        c.sendall(word.encode() + b"\n")
        kernel, good, load, *rest = c.recv(200).decode().split()
        return kernel, good == "True", int(load) > 0, *rest

    before = ask()
    r = run("move", "files")
    check(r.returncode == 1 and before == ask() and before[:3] == (host, True, True), f"if two processes watch a thread by one open file they cannot move, and go on: {[x for x in r.said if '/task/' in x][:1] or r.said[-3:]}")
    ask("alone")
    r = run("move", "files")
    now = ask()
    check(r.returncode == 0 and now[0] != host and now[1:] == (True, False, *before[3:]), f"one that watches its own thread moves, and still sees it. A file that the machine's kernel does not have is empty: {now} {r.said[-3:] if r.returncode else ''}")
    gone()
    sh("docker rm -f files")


def sleepers():
    # A move stops the program some times for a moment. Who sleeps then, or waits with a time limit, must not notice, in the original and in the
    # copy. The sleep of busybox ends at once if something wakes it, and with it a container that has nothing else. Only a nanosleep() without a place
    # for the time that is left may wake too early, once: after the pause nothing says for certain which call it was.
    sh("docker rm -f only naps", check=False)
    sh("docker run -d --name only python:3.13-alpine sleep 9999")
    time.sleep(1)
    begun = inspect("only", ".State.StartedAt")
    r = run("move", "only", "--rehearse")
    runs = inspect("only", ".State.Running") == "true" and inspect("only", ".State.StartedAt") == begun
    check(r.returncode == 0 and runs, f"a container that only sleeps goes on after a rehearsal {r.said[-3:] if r.returncode or not runs else ''}")
    r = run("move", "only", "--json")
    check(r.returncode == 0 and json.loads(r.stdout)["processes"] == 1, f"and it moves {r.said[-3:] if r.returncode else ''}")
    gone()

    program = """
import ctypes, glob, os, socket, threading, time
c, ended, long = ctypes.CDLL(None, use_errno=True), {}, 90
class T(ctypes.Structure): _fields_ = [('s', ctypes.c_long), ('ns', ctypes.c_long)]
class P(ctypes.Structure): _fields_ = [('fd', ctypes.c_int), ('events', ctypes.c_short), ('revents', ctypes.c_short)]
nothing = os.pipe()[0]
def nanosleep(): t = T(long, 0); return c.nanosleep(ctypes.byref(t), None)
def clock(): t = T(long, 0); return c.clock_nanosleep(1, 0, ctypes.byref(t), ctypes.byref(t))
def poll(ms): return c.poll(ctypes.byref(P(nothing, 1, 0)), 1, ms)
def do(name, what):
    began = time.monotonic(); r = what(); ended[name] = f'{r}/{ctypes.get_errno()}/{time.monotonic() - began:.1f}'
for name, what in {'sleep': lambda: c.sleep(long), 'clock': clock, 'nanosleep': nanosleep, 'poll': lambda: poll(long * 1000), 'for-ever': lambda: poll(-1)}.items():
    threading.Thread(target=do, args=(name, what), daemon=True).start()
s = socket.create_server(('', 7000)).accept()[0]
for line in s.makefile():
    sleeps = sum(open(p).read().startswith('sleep') for p in glob.glob('/proc/[0-9]*/cmdline'))
    s.sendall(f"{os.uname().release} {sleeps} {' '.join(f'{k}={v}' for k, v in ended.items())}\\n".encode())
"""
    subprocess.run(["docker", "run", "-d", "--name", "naps", "python:3.13-alpine", "sh", "-c", 'sleep 9998 & sleep 9999 & exec python -uc "$0"', program], check=True, stdout=subprocess.DEVNULL)
    time.sleep(2)
    began = time.monotonic()
    c = socket.create_connection((inspect("naps", ".NetworkSettings.Networks.bridge.IPAddress"), 7000), 20)

    def ask():
        c.sendall(b"look\n")
        kernel, sleeps, *ended = c.recv(500).decode().split()
        ended = dict(x.split("=") for x in ended)
        early = ended.pop("nanosleep", "0/0/90")
        assert early.startswith(("0/0/", "-1/4/")), early
        return kernel == host, sleeps, ended

    r = run("move", "naps", "--rehearse")
    said = ask()
    check(r.returncode == 0 and said == (True, "2", {}), f"after a rehearsal all that slept or waited in the original still does, {time.monotonic() - began:.0f} s after it began: {said} {r.said[-3:] if r.returncode else ''}")
    r = run("move", "naps")
    said, at = ask(), time.monotonic() - began
    check(r.returncode == 0 and said == (False, "2", {}) and at < 85, f"after the move it still does in the copy, {at:.0f} s after it began: {said} {r.said[-3:] if r.returncode else ''}")
    time.sleep(max(0, 102 - (time.monotonic() - began)))
    _, sleeps, ended = ask()
    exact = [ended.get(x, "").split("/") for x in ("sleep", "clock")]
    check(sleeps == "2" and all(x[0] == "0" and 89.9 < float(x[2]) < 98 for x in exact), f"those that say where the time that is left belongs wake when they wanted to, after 90 s: {ended}")
    time.sleep(max(0, 90 + at + 10 - (time.monotonic() - began)))
    _, _, ended = ask()
    late = ended.get("poll", "").split("/")
    check(late[0] == "0" and 89.9 < float(late[2]) < 90 + at + 8 and "for-ever" not in ended, f"a poll wakes later, but not too early, and one without a limit still waits: {ended}")
    gone()
    sh("docker rm -f only naps")


def alarms():
    # Many programs wait for ever, each in one of the ways to do so, and only an alarm wakes them, every quarter of a second. If one of them is
    # lost, because it rang while the program was held or copied, or if the kernel makes the call again instead of ending it, that program waits
    # for good. And nothing else may wake them. One more has an alarm that has rung and is held back, and has set the next one since.
    program = """
import ctypes, mmap, os, signal, socket, struct, time
c, each = ctypes.CDLL(None), 5
kinds = ['poll', 'poll-none', 'sleep', 'clock', 'select', 'pause', 'accept', 'recv', 'read']
class T(ctypes.Structure): _fields_ = [('s', ctypes.c_long), ('ns', ctypes.c_long)]
class P(ctypes.Structure): _fields_ = [('fd', ctypes.c_int), ('events', ctypes.c_short), ('revents', ctypes.c_short)]
class I(ctypes.Structure): _fields_ = [('again', T), ('first', T)]
seen = mmap.mmap(-1, 16 * len(kinds) * each + 8)
def counted():
    rang = [0]
    def ring(*_): rang[0] += 1
    signal.signal(signal.SIGALRM, ring)
    return rang
def waits(at, kind):
    rang, nothing, t, soon = counted(), P(os.pipe()[0], 1, 0), T(1000, 0), I(T(0, 0), T(0, 200000 + 3000 * at))
    pair, listens, some = socket.socketpair(), socket.create_server(('127.0.0.1', 0)), ctypes.create_string_buffer(8)
    p, q, r = ctypes.byref(nothing), ctypes.byref(t), ctypes.byref(soon)
    call = {'poll': lambda: c.poll(p, 1, -1), 'poll-none': lambda: c.poll(None, 0, -1), 'sleep': lambda: c.sleep(1000), 'clock': lambda: c.clock_nanosleep(1, 0, q, q),
            'select': lambda: c.select(0, None, None, None, None), 'pause': c.pause, 'accept': lambda: c.accept(listens.fileno(), None, None),
            'recv': lambda: c.recv(pair[0].fileno(), some, 1, 0), 'read': lambda: c.read(nothing.fd, some, 1)}[kind]
    turns = unasked = 0
    while True:
        t.s, before = 1000, rang[0]
        c.setitimer(0, r, None); call()
        turns += 1; unasked += rang[0] == before
        struct.pack_into('qq', seen, 16 * at, turns, unasked)
def twice(after):
    rang, here = counted(), os.uname().release
    signal.pthread_sigmask(signal.SIG_BLOCK, [signal.SIGALRM])
    signal.setitimer(signal.ITIMER_REAL, 0.1); time.sleep(0.5); signal.setitimer(signal.ITIMER_REAL, after)
    while os.uname().release == here: time.sleep(0.05)
    signal.pthread_sigmask(signal.SIG_UNBLOCK, [signal.SIGALRM])
    while True: struct.pack_into('q', seen, 16 * len(kinds) * each, rang[0]); time.sleep(0.05)
for at in range(len(kinds) * each):
    if not os.fork(): waits(at, kinds[at // each])
s = socket.create_server(('', 7000)).accept()[0]
for line in s.makefile():
    if line.startswith('twice') and not os.fork(): twice(float(line.split()[1]))
    all = struct.iter_unpack('qq', seen[:-8])
    s.sendall((f"{os.uname().release} {struct.unpack('q', seen[-8:])[0]} " + ' '.join(f"{kinds[i // each]}:{t}:{u}" for i, (t, u) in enumerate(all)) + '\\n').encode())
"""

    def look(what="look"):
        c.sendall(what.encode() + b"\n")
        kernel, rang, *all = c.makefile().readline().split()
        return kernel, [(kind, int(turns), int(unasked)) for kind, turns, unasked in (x.split(":") for x in all)], int(rang)

    def well(what, moved):
        kernel, one, _ = look()
        time.sleep(1.5)
        _, two, _ = look()
        hang = [a[0] for a, b in zip(one, two) if a[1] == b[1]]
        early = [f"{kind} {unasked} times" for kind, _, unasked in two if unasked]
        check(len(two) == 45 and (kernel != host) == moved and not hang and not early, f"{what}, all {len(two)} programs that wait for an alarm get theirs. Of {sum(x[1] for x in two)}, {len(hang)} hang {hang or ''}, and nothing else woke them {early or ''}")

    # Four times, because an alarm has to ring within a few ms of a copy to be lost.
    for copy in range(1, 5):
        sh("docker rm -f alarms", check=False)
        subprocess.run(["docker", "run", "-d", "--name", "alarms", "python:3.13-alpine", "python", "-uc", program], check=True, stdout=subprocess.DEVNULL)
        time.sleep(2)
        c = socket.create_connection((inspect("alarms", ".NetworkSettings.Networks.bridge.IPAddress"), 7000), 20)
        well("before the move", False)
        for n in range(1, 5 if copy == 1 else 1):
            r = run("move", "alarms", "--rehearse")
            r.returncode and check(False, f"it does not rehearse: {r.said[-3:]}")
            well(f"after rehearsal {n}", False)
        look("twice 35")
        began = time.monotonic()
        time.sleep(1)
        r = run("move", "alarms")
        r.returncode and check(False, f"it does not move: {r.said[-3:]}")
        well(f"after move {copy}", True)
        if copy == 1:
            soon, took = look()[2], time.monotonic() - began
            time.sleep(max(0, 39 - took))
            later = look()[2]
            check((soon, later) == (1, 2) or took > 33, f"an alarm that had rung and was held back comes after the move, and so does the next one, that was set before it: {soon} of 1 after {took:.0f} s, then {later} of 2")
        c.close()
        gone()
    sh("docker rm -f alarms")


def refused():
    # What cannot move without harm to the original is refused before anything is done to it. This one holds more than it may have in memory, and the
    # rest is in swap. CRIU has to have all of it in memory at once, and the kernel would end the original for that.
    if not open("/proc/swaps").read().count("\n") > 1:
        sh("fallocate -l 1G /swap-for-this && chmod 600 /swap-for-this && mkswap /swap-for-this && swapon /swap-for-this")
    program = """
import hashlib, os, socket, sys, time
all = [os.urandom(1 << 20) for _ in range(int(sys.argv[1]))]
for _ in range(int(sys.argv[2])):
    if not os.fork(): time.sleep(9999)
c = socket.create_server(('', 7000)).accept()[0]
for line in c.makefile():
    c.sendall(f"{os.uname().release} {hashlib.sha1(b''.join(hashlib.sha1(x).digest() for x in all)).hexdigest()} {open('/sys/fs/cgroup/memory.max').read()}".encode())
"""

    def start(name, image, *words):
        sh(f"docker rm -f {name}", check=False)
        subprocess.run(["docker", "run", "-d", "--name", name, *words[0], image, "python", "-uc", program, *words[1:]], check=True, stdout=subprocess.DEVNULL)
        for _ in range(60):
            time.sleep(0.5)
            try:
                c = socket.create_connection((inspect(name, ".NetworkSettings.Networks.bridge.IPAddress"), 7000), 2)
                c.settimeout(60)
                return c
            except OSError:
                pass
        raise SystemExit(f"{name} does not even run here: " + sh(f"docker logs {name} 2>&1; docker inspect -f '{{{{.State}}}}' {name}", check=False)[-300:])

    def ask():
        c.sendall(b"look\n")
        return c.recv(200).decode().split()

    c = start("swapped", "python:3.13-alpine", ["--memory", "64m", "--memory-swap", "256m"], "90", "0")
    before = ask()
    out = int(sh(f"cat /sys/fs/cgroup/system.slice/docker-{inspect('swapped', '.Id')}.scope/memory.swap.current")) >> 20
    for words in ["--rehearse"], []:
        r = run("move", "swapped", *words)
        check(out > 20 and r.returncode == 1 and "docker update --memory" in r.said[-1] and ask() == before, f"a container with {out} MiB in swap that has to fit into 64 does not {'rehearse' if words else 'move'}, and goes on: {r.said[-1]}")
    how = r.said[-1][r.said[-1].index("docker update"):]
    sh(how)
    r = run("move", "swapped")
    after = ask() if r.returncode == 0 else [host, "", "0"]
    check(after[0] != host and after[1] == before[1], f"after {how} it moves, and all of its memory is right {r.said[-3:] if r.returncode else ''}")
    gone()

    # Processes that were forked have much in common, and in the machine each has it for itself. That is more than the container may have here.
    c = start("swapped", "python:3.13-alpine", ["--memory", "100m", "--memory-swap", "100m"], "5", "24")
    before = ask()
    r = run("move", "swapped")
    after = ask() if r.returncode == 0 else [host, "", "0"]
    check(after[0] != host and after[1] == before[1] and int(after[2]) > 100 << 20, f"25 processes with a limit of 100 MiB move, and may have {int(after[2]) >> 20} there {r.said[-3:] if r.returncode else ''}")
    gone()
    sh("docker rm -f swapped")

    # The kernel of a machine does not run these.
    c = start("bits", "i386/python:3.13-alpine", [], "1", "0")
    before = ask()
    r = run("move", "bits", "--rehearse")
    check(r.returncode == 1 and "32-bit" in r.said[-1] and ask() == before, f"a 32-bit program does not move, and goes on: {r.said[-1]}")
    sh("docker rm -f bits")


def way_back():
    # Somebody writes all the time while it goes back. Whatever was confirmed until then has to be in the point before.
    world = World(workers=1)
    world.end()
    r = run("move", "ledger")
    r.returncode and check(False, f"ledger does not move: {r.said}")
    for _ in range(4):
        run("point", "ledger", "there")
        asker, confirmed, stop = Asker(outside=True), [0], threading.Event()

        def writes():
            while not stop.is_set() and "total" in (got := asker.ask()):
                confirmed.append(got["total"])

        thread = threading.Thread(target=writes)
        thread.start()
        time.sleep(1)
        r = run("back", "ledger", "there")
        stop.set()
        thread.join()
        safe = [p["name"] for p in json.loads(run("points", "ledger", "--json").stdout) if p["name"].startswith("before-back")][0]
        at = Asker(outside=True).ask().get("total")
        again = run("back", "ledger", safe)
        now = Asker(outside=True).ask().get("total", 0)
        check(r.returncode == again.returncode == 0 and at < max(confirmed) < now <= max(confirmed) + 2, f"back while a client writes: {max(confirmed)} confirmed, {at} at the point, and {now} at the moment before it, with this question {'' if r.returncode == 0 else r.said}")
        run("drop", "ledger", *[p["name"] for p in json.loads(run("points", "ledger", "--json").stdout)])
    gone()


def forget_asks():
    world = World(workers=1)
    world.end()
    run("move", "ledger")
    r = run("forget", "ledger")
    machine = status()[0]["MachineID"]
    check(r.returncode == 1 and "lose it" in r.stderr and len(patient(host).split()) == 6, f"forget does nothing before somebody is sure: {r.said}")
    # The machine is lost, while the container sleeps, and then what is here can still go.
    run("sleep", "ledger", "--now")
    drop(machine)
    r = run("forget", "ledger")
    sh("systemctl stop transplant", check=False)
    check(r.returncode == 0 and not leftovers(), f"without its machine there is nothing to lose, and forget works {r.said} {leftovers()}")


def old_copy():
    # Its memory is given back while clients go on, and somebody makes a second one of it.
    sh("docker volume create ledger-files")
    world = World("--network shop -v ledger-files:/data", workers=1)
    world.end()
    inside = Asker(inspect("ledger", ".NetworkSettings.Networks.shop.IPAddress"))
    through = Asker(outside=True)
    here_too = Asker("127.0.0.1")  # by way of Docker's proxy
    inside.ask(), through.ask(), here_too.ask()
    run("move", "ledger")
    run("watch", "--install")
    address, cgroup = inspect("ledger", ".NetworkSettings.Networks.shop.IPAddress"), "/sys/fs/cgroup/system.slice/docker-" + inspect("ledger", ".Id") + ".scope/memory.current"
    held = int(open(cgroup).read()) if os.path.exists(cgroup) else 0
    began = time.monotonic()
    r = run("free", "ledger")
    answer = patient(host)
    took = time.monotonic() - began
    direct, outer, own = inside.ask(), through.ask(), here_too.ask()
    check(r.returncode == 0 and inspect("ledger", ".State.Running") == "false" and len(answer.split()) == 6 and "total" in direct and "total" in outer,
          f"free: the old copy has ended, {held >> 20} MiB are free again, new clients are answered after {took:.1f} s; connections on the container's network and through the published port go on; one from this host to its own published port: {own.get('error') or 'goes on'} {r.said}")
    # The next one is made by somebody who does not know of the move, with the same files. Both ways it could come to Docker.
    sh(f"docker rm ledger; docker run -d --name ledger --network shop -v ledger-files:/data -v {here}/ledger.py:/ledger.py:ro python:3.13-alpine python -u /ledger.py")
    began = time.monotonic()
    while inspect("ledger", ".State.Running") == "true" and time.monotonic() - began < 20:
        time.sleep(0.2)
    check(inspect("ledger", ".State.Running") == "false" and "total" in inside.ask() and len(patient(host).split()) == 6, f"a second one with the old files is stopped after {time.monotonic() - began:.0f} s, and the moved one goes on")
    sh("docker rm -f ledger")
    # Somebody else gets the address from Docker, and transplant is killed while that one is off its network.
    sh("systemctl stop transplant; docker rm -f $(docker ps -aq --filter name=transplant-)")
    sh("docker rm -f squatter; docker run -d --name squatter --network shop python:3.13-alpine sleep 9999", check=False)
    had = inspect("squatter", ".NetworkSettings.Networks.shop.IPAddress")
    subprocess.run([a.transplant, "recover"], env=os.environ | {"TRANSPLANT_DIE": "neighbour:after"}, capture_output=True)
    off = sh("docker inspect squatter | jq '.[0].NetworkSettings.Networks | length'")
    r = run("recover")
    now, stand_in = inspect("squatter", ".NetworkSettings.Networks.shop.IPAddress"), sh("docker ps -q --filter name=transplant-")
    check(had == address and off == "0" and now not in ("", address, "<no value>") and stand_in and "total" in inside.ask(),
          f"a neighbour that had got its address {had} was off its network when transplant was killed, and is there again at {now} {r.said if now in ('', address) else ''}")
    sh("systemctl disable --now transplant; rm -f /etc/systemd/system/transplant.service; systemctl daemon-reload; docker rm -f squatter")
    gone()


sh("docker network create shop; docker rm -f ledger slow squatter", check=False)
outside()
for part in failing_steps, cut_network, machine_gone, lost_machine, silent_virtax, slow_answer, mptcp, kernel_files, sleepers, alarms, refused, way_back, forget_asks, old_copy:
    if a.only in part.__name__:
        part()
sh("docker rm -f ledger; docker network rm shop; docker volume rm ledger-files", check=False)
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
