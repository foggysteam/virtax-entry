# A program of many processes moves, and one client asks it all the time. How long it waits must not depend much on how far away the machine is.
# Runs as root on the old host. test/outage.py away makes the way longer.
#   away.py [--processes 300] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, json, os, subprocess, sys, threading, time

from moves import Asker, drop, here, sh

p = argparse.ArgumentParser()
p.add_argument("--processes", type=int, default=300)
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("flags", nargs="*")
a = p.parse_args()
sh("docker rm -f many", check=False)
sh(f"docker run -d --name many -v {here}/ledger.py:/ledger.py:ro python:3.13-alpine sh -c 'for i in $(seq {a.processes}); do sleep 99999 & done; exec python -u /ledger.py'")
time.sleep(5)
client = Asker(sh("docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' many"))
waits, right, over = [], [], threading.Event()


def ask():
    while not over.is_set():
        began = time.monotonic()
        answer = client.ask()
        waits.append(time.monotonic() - began)
        right.append(answer.get("here") == len(right) + 1)
        time.sleep(0.01)


asking = threading.Thread(target=ask)
asking.start()
time.sleep(1)
r = subprocess.run([a.transplant, "move", "many", "--json", *a.flags], capture_output=True, text=True)
time.sleep(2)
over.set()
asking.join()
good = r.returncode == 0 and all(right)
if r.returncode == 0:
    m = json.loads(r.stdout)
    good = good and m["processes"] == a.processes + 1
    print(f"{'ok   ' if good else 'FAIL '} {m['processes']} processes moved, and stood still for {m['held_ms'] / 1000:.2f} s, after stops of {[round(x['frozen_ms']) for x in m['rounds']]} ms while the memory was copied. "
          f"The client had {len(right)} answers on one connection, {'none lost' if all(right) else 'and some are wrong'}, and waited {max(waits):.2f} s at most\n{m['copy']} {m['restore']} {m['steps']}", flush=True)
    sh(f"{a.transplant} forget many --yes")
    drop(m["machine"])
else:
    print(f"FAIL  {r.stderr.strip()}\nThe client had {len(right)} answers, all right: {all(right)}, and waited {max(waits):.2f} s at most", flush=True)
sh("docker rm -f many", check=False)
print(json.dumps({"failed": int(not good)}))
sys.exit(0 if good else 1)
