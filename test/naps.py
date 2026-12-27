# Puts a container that has moved to sleep again and again under full load. Each time it has to wake at once, every connection
# has to go on, and nobody who comes in the meantime may be turned away. Runs as root on the old host.
#   naps.py [--times 40] [--transplant PATH]
import argparse, json, os, subprocess, sys, time

from moves import World, here

p = argparse.ArgumentParser()
p.add_argument("--times", type=int, default=40)
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
a = p.parse_args()


def transplant(*words):
    began = time.monotonic()
    r = subprocess.run([a.transplant, *words], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit(f"transplant {' '.join(words)}: {r.stderr}")
    return time.monotonic() - began, " ".join((r.stdout + r.stderr).split())


world, known, failed, waits = World(), 0, 0, []
transplant("move", "ledger", "--json")
for number in range(1, a.times + 1):
    world.say("mark")
    took, said = transplant("sleep", "ledger", "--now")
    time.sleep(1.2)
    seen = world.say("slept")
    new, known = seen["wrong"][known:], len(seen["wrong"])
    waits.append(seen["longest_ms"])
    if seen["longest_ms"] > 1500:
        print(f"      nap {number}: longest wait {seen['longest_ms']} ms, and transplant took {1000 * took:.0f} ms to put it to sleep: {said}", flush=True)
    if new or seen["waiting_ms"] >= 1000:
        failed += 1
        print(f"FAIL  nap {number}: longest wait {seen['longest_ms']} ms, still waiting {seen['waiting_ms']} ms. {new}", flush=True)
last = world.end()
transplant("forget", "ledger", "--yes")
good = not failed and not last["wrong"]
print(f"{'ok   ' if good else 'FAIL '} {a.times} naps under load, {failed} with a fault: {last['answered']} requests answered, {last['opened']} new connections, "
      f"{len(last['wrong'])} faults. The longest wait in each, in ms: {sorted(waits)}", flush=True)
print(json.dumps({"failed": failed}))
sys.exit(not good)
