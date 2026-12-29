# A program of many processes moves, and one client asks it all the time. How long it waits must not depend much on how far away the machine is.
# Runs as root on the old host. test/outage.py away makes the way longer.
#   away.py [--processes 300] [--interrupt] [--transplant PATH] -- FLAGS FOR transplant move
# --interrupt: somebody ends the move with Ctrl-C while a round holds them all. They have to go on at once, and not when the round is through.
import argparse, json, os, signal, subprocess, sys, threading, time

from moves import Asker, drop, here, sh

p = argparse.ArgumentParser()
p.add_argument("--processes", type=int, default=300)
p.add_argument("--interrupt", action="store_true")
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("flags", nargs="*")
a = p.parse_args()
sh("docker rm -f many", check=False)
sh(f"docker run -d --name many -v {here}/ledger.py:/ledger.py:ro python:3.13-alpine sh -c 'for i in $(seq {a.processes}); do sleep 99999 & done; exec python -u /ledger.py'")
time.sleep(5)
client = Asker(sh("docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' many"))
waits, right, over, last = [], [], threading.Event(), [time.monotonic()]


def ask():
    while not over.is_set():
        began = time.monotonic()
        answer = client.ask()
        waits.append(time.monotonic() - began)
        last[0] = time.monotonic()
        right.append(answer.get("here") == len(right) + 1)
        time.sleep(0.01)


asking = threading.Thread(target=ask, daemon=True)
asking.start()
time.sleep(1)
if a.interrupt:
    r = subprocess.run([a.transplant, "move", "many", "--rehearse", "--json", *a.flags], capture_output=True, text=True)
    r.returncode and print(r.stderr[-1500:], flush=True)
    whole = json.loads(r.stdout)["rounds"][0]["frozen_ms"] / 1000
    time.sleep(1)
    waits.clear()
    mover = subprocess.Popen([a.transplant, "move", "many", *a.flags], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
    while mover.poll() is None and time.monotonic() - last[0] < whole * 0.4:
        time.sleep(0.002)
    mover.send_signal(signal.SIGINT)
    began = time.monotonic()
    while last[0] < began and time.monotonic() - began < 30:
        time.sleep(0.002)
    after = time.monotonic() - began
    said = mover.communicate(timeout=120)[1].strip().splitlines()[-1]
    time.sleep(1)
    over.set()
    asking.join()
    sleeps = sh("docker exec many pgrep -c sleep || docker exec many sh -c 'pgrep sleep | wc -l'").split()[0]
    good = mover.returncode != 0 and max(waits) < whole * 0.8 and int(sleeps) == a.processes
    print(f"{'ok   ' if good else 'FAIL '} the first round holds {a.processes + 1} processes for {whole:.2f} s. Ended with Ctrl-C in the middle of it, they go on {after:.2f} s later. The client waited {max(waits):.2f} s at most, and {sleeps} of the others are there. {said}", flush=True)
    sh("docker rm -f many", check=False)
    print(json.dumps({"failed": int(not good)}))
    sys.exit(0 if good else 1)
r = subprocess.run([a.transplant, "move", "many", "--json", *a.flags], capture_output=True, text=True)
time.sleep(2)
over.set()
asking.join()
good = r.returncode == 0 and all(right)
if r.returncode == 0:
    m = json.loads(r.stdout)
    good = good and m["processes"] == a.processes + 1 and max(x["frozen_ms"] for x in m["rounds"]) < 2500 # and not some milliseconds for each process and each mile
    print(f"{'ok   ' if good else 'FAIL '} {m['processes']} processes moved, and stood still for {m['held_ms'] / 1000:.2f} s, after stops of {[round(x['frozen_ms']) for x in m['rounds']]} ms while the memory was copied. "
          f"The client had {len(right)} answers on one connection, {'none lost' if all(right) else 'and some are wrong'}, and waited {max(waits):.2f} s at most\n{m['copy']} {m['restore']} {m['steps']}", flush=True)
    sh(f"{a.transplant} forget many --yes")
    drop(m["machine"])
else:
    print(f"FAIL  {r.stderr.strip()}\nThe client had {len(right)} answers, all right: {all(right)}, and waited {max(waits):.2f} s at most", flush=True)
sh("docker rm -f many", check=False)
print(json.dumps({"failed": int(not good)}))
sys.exit(0 if good else 1)
