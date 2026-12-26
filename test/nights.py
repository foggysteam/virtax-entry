# Kills transplant while it puts a container to sleep, wakes it or takes it back to a point: at every step of each, and at
# random moments. After each, transplant recover has to bring it back to one of the two states that it went between, with no
# request lost or done twice on the way, and with the connections open that said nothing. Runs as root on the old host.
#   nights.py [--random N] [--seed S] [--transplant PATH]
import argparse, json, os, random, subprocess, sys, time

from moves import Asker, World, drop, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--random", type=int, default=20)
p.add_argument("--seed", type=int, default=int(time.time()))
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
a = p.parse_args()
a.flags, rng, failed = [], random.Random(a.seed), 0
print("seed", a.seed, flush=True)


def transplant(words, die="", after=None):
    p = subprocess.Popen([a.transplant, *words.split()], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=os.environ | {"TRANSPLANT_DIE": die}, start_new_session=True)
    if after is not None:
        time.sleep(after)
        p.kill()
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
    "back": ["still:before", "still:after", "removed:after", "made:after", "settled:after"]}.items() for step, when in [s.split(":") for s in steps]]
trials += [(rng.choice(["sleep", "wake", "back", "back"]), None) for _ in range(a.random)]
for number, (command, step) in enumerate(trials):
    quiet, asker = Asker(outside=True, probes=True), Asker(outside=True)
    if quiet.ask().get("total") != total + 1:
        print("FAIL before it began", flush=True)
        failed += 1
        break
    total += 1
    point = total
    transplant("point ledger there")
    total = asker.ask(rng.randint(1, 9))["total"]
    if command == "wake":
        transplant("sleep ledger --now")
    began, after = time.monotonic(), None if step else rng.uniform(0, 3 if command == "sleep" else 1)
    out, code = transplant({"back": "back ledger there", "sleep": "sleep ledger --now", "wake": "wake ledger"}[command], step or "", after)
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
    s = json.loads(transplant("status")[0])[0]
    if s["Owner"] != "moved" or s.get("CopyError") or s.get("Asleep"):
        seen.append(f"status {s}")
    machine = s["MachineID"]
    machines = [m["name"] for m in json.loads(sh("vx machine list --json"))["machines"] if m["name"].startswith("ledger")]
    if len(machines) != 1:
        seen.append(f"machines {machines}")
    transplant("drop ledger " + " ".join(p["name"] for p in s["Points"]))
    failed += bool(seen)
    print(f"{'FAIL' if seen else 'ok  '} {number + 1:3} {command:5} killed {step or f'after {after:.2f} s'}{'' if code else ', but it had ended'}: {'at the point' if went else 'as it was'}, after {took:.1f} s. {'; '.join(seen)}", flush=True)
sh(f"systemctl disable --now transplant; rm -f /etc/systemd/system/transplant.service; systemctl daemon-reload; {a.transplant} forget ledger")
drop(a, machine)
print(json.dumps({"trials": len(trials), "failed": failed}))
sys.exit(1 if failed else 0)
