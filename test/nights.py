# Kills transplant while it puts a container to sleep, wakes it or takes it back to a point: at every step of each, and at
# random moments. After each, transplant recover has to bring it back to one of the two states that it went between, with no
# request lost or done twice on the way, and with the connections open that said nothing. Runs as root on the old host.
#   nights.py [--random N] [--seed S] [--transplant PATH]
import argparse, json, os, random, shlex, shutil, signal, subprocess, sys, tempfile, threading, time

from moves import Asker, World, drop, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--random", type=int, default=20)
p.add_argument("--seed", type=int, default=int(time.time()))
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
a = p.parse_args()
a.flags, rng, failed = [], random.Random(a.seed), 0
print("seed", a.seed, flush=True)


def point_there():
    """Virtax's storage may be nearly full for a moment, after so many points: it gives back slowly what is not used any more."""
    for _ in range(60):
        said, code = transplant("point ledger there")
        if not code:
            return
        time.sleep(1)
    raise SystemExit(f"FAIL no point for a minute: {said}")


def transplant(words, die="", after=None, how=signal.SIGKILL, env={}):
    p = subprocess.Popen([a.transplant, *words.split()], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=os.environ | {"TRANSPLANT_DIE": die} | env, start_new_session=True)
    if after is not None:
        time.sleep(after)
        p.send_signal(how)
    return p.communicate()[0].strip(), p.returncode


world = World(workers=1)
world.end()
out, code = transplant("move ledger --json")
if code:
    raise SystemExit(out)
machine = json.loads(out[out.index("\n{"):])["machine"]
transplant("watch --install")
sh("systemctl stop transplant")  # it would end what is cut off sooner than this can look
total = Asker(outside=True).ask()["total"]
trials = [(command, f"{step}:{when}") for command, steps in {
    "sleep": ["hush:before", "hush:after", "hibernate:after"], "wake": ["wake:after", "speak:after"],
    "back": ["still:before", "still:after", "removed:after", "made:after", "settled:after", "said:after", "spoke:after"]}.items() for step, when in [s.split(":") for s in steps]]
# At random: each of the three in turn, at a moment within the time that it took when it was last left alone.
trials += [(["sleep", "wake", "back"][i % 3], None) for i in range(a.random)]
takes, hits = {}, {"sleep": 0, "wake": 0, "back": 0}


def alone(command, words):
    began = time.monotonic()
    out, code = transplant(words)
    if code:
        raise SystemExit(out)
    takes[command] = time.monotonic() - began


point_there()
for _ in range(2):  # the first time it takes longer, because virtax writes down all of the memory
    alone("sleep", "sleep ledger --now")
    alone("wake", "wake ledger")
    alone("back", "back ledger there")
print("left alone they take", {k: round(v, 2) for k, v in takes.items()}, "s", flush=True)
total = Asker(outside=True).ask()["total"]
transplant("drop ledger " + " ".join(p["name"] for p in json.loads(transplant("points ledger --json")[0])))
for number, (command, step) in enumerate(trials):
    quiet, asker = Asker(outside=True, probes=True), Asker(outside=True)
    if quiet.ask().get("total") != total + 1:
        print("FAIL before it began", flush=True)
        failed += 1
        break
    total += 1
    point = total
    point_there()
    total = asker.ask(rng.randint(1, 9))["total"]
    if command == "wake":
        transplant("sleep ledger --now")
    began, after = time.monotonic(), None if step else rng.uniform(0, takes[command])
    out, code = transplant({"back": "back ledger there", "sleep": "sleep ledger --now", "wake": "wake ledger"}[command], step or "", after)
    ended = code != -signal.SIGKILL
    if not step:
        hits[command] += not ended
        if ended:
            takes[command] = min(takes[command], after)
    if rng.random() < 0.5:  # sometimes a client comes before anybody has cleaned up
        early = subprocess.Popen(["ip", "netns", "exec", "outside", "python3", f"{here}/ask.py", "192.0.2.1"], stdout=subprocess.PIPE, text=True)
    else:
        early = None
    said, rcode = transplant("recover")
    took = time.monotonic() - began
    came = early and early.communicate()[0].split()
    new = Asker(outside=True)
    got = new.ask() if new.open else {"error": "nobody answers"}
    now, seen = got.get("total", 0), []
    if rcode:
        seen.append(f"recover failed: {said}")
    if early:
        if len(came) != 6:
            seen.append(f"a client that came early got {came}")
        now -= 1
    went = command == "back" and now == point + 1
    if now != total + 1 and not went:
        seen.append(f"it had counted {total}, the point was at {point}, and it says {now}")
    again = quiet.ask()
    if again.get("here") != 2:
        seen.append(f"the quiet connection: {again}")
    used = asker.hear() if went else asker.ask()
    if went and "reset" not in used.get("error", ""):
        seen.append(f"a connection that was used since the point: {used}")
    if not went and "total" not in used:
        seen.append(f"a connection that goes on: {used}")
    total = got.get("total", 0) + 1 + (not went)
    for _ in range(50):  # the watcher that "transplant sleep" started may be about to wake it
        s = json.loads(transplant("status")[0])[0]
        if not s.get("Asleep"):
            break
        time.sleep(0.1)
    if s["Owner"] != "moved" or s.get("CopyError") or s.get("Asleep"):
        seen.append(f"status {s}")
    machine = s["MachineID"]
    machines = [m["name"] for m in json.loads(sh("vx machine list --json"))["machines"] if m["name"].startswith("ledger")]
    if len(machines) != 1:
        seen.append(f"machines {machines}")
    transplant("drop ledger " + " ".join(p["name"] for p in s.get("Points", [])))
    failed += bool(seen)
    print(f"{'FAIL' if seen else 'ok  '} {number + 1:3} {command:5} killed {step or f'after {after:.2f} s'}{', but it had ended' if ended else ''}: {'at the point' if went else 'as it was'}, after {took:.1f} s. {'; '.join(seen)}", flush=True)


def check(good, text):
    global failed
    failed += not good
    print(f"{'ok  ' if good else 'FAIL'} {text}", flush=True)


# Ctrl-C, or the terminal is gone: what has begun ends all the same.
asker = Asker(outside=True)
for how in signal.SIGINT, signal.SIGHUP, signal.SIGTERM:
    point = asker.ask()["total"]
    point_there()
    asker.ask(5)
    out, code = transplant("back ledger there", after=rng.uniform(0.05, 0.8), how=how)
    asker = Asker(outside=True)
    now = asker.ask()
    check(code == 0 and now.get("total") == point + 1, f"back goes through although {how.name} comes: {now} {out if code else ''}")
    transplant("drop ledger " + " ".join(p["name"] for p in json.loads(transplant("points ledger --json")[0])))

# Told to sleep at once while the program works on an answer: the client will not ask again, so the answer has to come first.
def program(sign):
    look = f"for p in /proc/[0-9]*; do tr '\\0' ' ' < $p/cmdline 2>/dev/null | grep -q '^python.*ledge[r].py' && kill -{sign} ${{p#/proc/}}; done; true"
    sh(f"vx machine exec {json.loads(transplant('status')[0])[0]['MachineID']} -- sh -c {shlex.quote(look)}")


got = {}
program("STOP")
began = time.monotonic()
asking = threading.Thread(target=lambda: got.update(asker.ask(), took=time.monotonic() - began))
asking.start()
time.sleep(0.3)
goes_on = threading.Timer(0.7, program, ["CONT"])
goes_on.start()
out, code = transplant("sleep ledger --now")
goes_on.join()
asking.join()
check(code == 0 and "total" in got and got["took"] < 5, f"told to sleep at once, it gives the answer first that it works on: {got} {out}")

# Clients that only make sure that it is there do not keep it awake, also when they do so just while it is put away.
probing = []
for _ in range(5):
    probing.append(Asker(outside=True, probes=True))
    probing[-1].ask()
    time.sleep(0.2)
slept_on = []
for _ in range(5):
    out, code = transplant("sleep ledger")
    time.sleep(2.5)
    slept_on.append(code == 0 and bool(json.loads(transplant("status")[0])[0].get("Asleep")))
    asker.ask()
check(all(slept_on), f"it sleeps on, though every 0.2 s one of five clients makes sure that it is there: {slept_on} {out}")
check(all("total" in p.ask() for p in probing), "and their connections go on")

# Somebody asks all the time, and it is told to sleep again and again. Each answer has to arrive, also one that was on its way.
# How soon is up to the disk: every few times virtax writes all of the memory, and reads it again.
waits, stop = [], threading.Event()


def keeps_asking():
    while not stop.is_set():
        began = time.monotonic()
        got = asker.ask()
        waits.append((time.monotonic() - began, got.get("error", "")))
        time.sleep(random.uniform(0, 0.02))


thread = threading.Thread(target=keeps_asking)
thread.start()
slept = [transplant("sleep ledger" + how)[1] == 0 for how in ["", " --now"] * 10]
stop.set()
thread.join()
check(max(waits)[0] < 20 and not any(error for _, error in waits) and any(slept), f"it fell asleep {sum(slept)} times of 20 while somebody asked: {len(waits)} answers, the slowest after {max(waits)[0]:.2f} s {[w for w in waits if w[1]][:3]}")

# virtax does not come back from putting it to sleep. Whoever needs it must not wait for that.
with tempfile.TemporaryDirectory() as odd:
    sh(f"printf '#!/bin/sh\\ncase \"$1 $2\" in \"machine hibernate\") exec sleep 9999;; esac; exec {sh('command -v vx')} \"$@\"\\n' > {odd}/vx; chmod +x {odd}/vx")
    began = time.monotonic()
    out, code = transplant("sleep ledger", env={"PATH": f"{odd}:{os.environ['PATH']}"})
    now = asker.ask()
    check(code == 1 and "within a minute" in out and "total" in now, f"virtax hangs: given up after {time.monotonic() - began:.0f} s, and it answers: {now} {out}")

# Its forks take their time. Whoever needs the sleeping original must not wait for that either.
with tempfile.TemporaryDirectory() as odd:
    sh(f"printf '#!/bin/sh\\ncase \"$1 $2\" in \"machine create\") sleep 12;; esac; exec {sh('command -v vx')} \"$@\"\\n' > {odd}/vx; chmod +x {odd}/vx")
    transplant("point ledger there")
    transplant("sleep ledger")
    fork = subprocess.Popen([a.transplant, "fork", "ledger", "beside", "--point", "there"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=os.environ | {"PATH": f"{odd}:{os.environ['PATH']}"})
    time.sleep(3)
    began = time.monotonic()
    now, took, early = asker.ask(), time.monotonic() - began, fork.poll() is None
    out = fork.communicate()[0]
    check("total" in now and took < 10 and early and fork.returncode == 0, f"asked while a fork of it was being made, it wakes and answers after {took:.2f} s: {now} {out if fork.returncode else ''}")
    transplant("drop ledger beside there")

# The watcher that was started for a sleeper ends when nobody needs it any more, and the next sleeper gets another one.
sh("systemctl stop transplant; rm -f /etc/systemd/system/transplant.service; systemctl daemon-reload")
transplant("sleep ledger")
first = asker.ask()
began = time.monotonic()
while sh("systemctl is-active transplant", check=False) == "active" and time.monotonic() - began < 60:
    time.sleep(0.5)
ended = time.monotonic() - began
transplant("sleep ledger")
time.sleep(1)
now = asker.ask()
check("total" in first and ended < 60 and "total" in now, f"a watcher of its own woke it, ended by itself after {ended:.0f} s, and the next one woke it again: {now}")

# The service runs what only root can change, wherever it was installed from, and knows what vx has to know.
with tempfile.TemporaryDirectory(prefix="odd 100%h $HOME ") as odd:
    shutil.copy(a.transplant, odd)
    r = subprocess.run([f"{odd}/transplant", "watch", "--install"], capture_output=True, text=True, env=os.environ | {"VIRTAX_ODD": 'a "b" $HOME \\ `c` %h'})
    pid = sh("systemctl show -p MainPID --value transplant")
    at = os.readlink(f"/proc/{pid}/exe") if r.returncode == 0 else ""
    knows = at and 'VIRTAX_ODD=a "b" $HOME \\ `c` %h' in open(f"/proc/{pid}/environ").read().split("\0")
    check(at == "/usr/local/lib/transplant/transplant" and os.stat(at).st_uid == 0 and knows, f"the service that was installed from {odd!r} runs {at} {r.stderr}")
    sh("systemctl disable --now transplant")
machine = json.loads(transplant("status")[0])[0]["MachineID"]  # each way back made another one
sh(f"systemctl disable --now transplant; rm -f /etc/systemd/system/transplant.service; systemctl daemon-reload; {a.transplant} forget ledger --yes")
drop(machine)
print(json.dumps({"trials": len(trials), "killed at a step": len(trials) - a.random, "killed at random": hits, "failed": failed}))
sys.exit(1 if failed else 0)
