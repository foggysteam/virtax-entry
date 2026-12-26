# Many open connections at once: each is used once before the move and once after it, and every one has to go on.
#   crowd.py [--connections 200,2000] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, json, os, subprocess, sys

from moves import World, drop, here, sh

p = argparse.ArgumentParser()
p.add_argument("--connections", default="200,2000")
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("flags", nargs="*")
a = p.parse_args()

CROWD = r'''
import resource, socket, sys, time
resource.setrlimit(resource.RLIMIT_NOFILE, (65536, 65536))
all = []
def ask(n):
    broken, slowest = [], 0
    for i, (s, f) in enumerate(all):
        began = time.monotonic()
        try:
            s.sendall(f"{n}\n".encode())
            answer = f.readline().split()
            if answer[:2] != [str(n), str(n)]:
                broken.append(f"{i}: {answer}")
        except OSError as e:
            broken.append(f"{i}: {e}")
        slowest = max(slowest, time.monotonic() - began)
    print(len(all), round(slowest * 1000), broken[:3], flush=True)
for _ in range(int(sys.argv[1])):
    s = socket.create_connection(("192.0.2.1", 7000), 10)
    s.sendall(b"ask\n")
    all.append((s, s.makefile("r")))
ask(1)
sys.stdin.readline()
ask(2)
'''
failed = 0
for count in map(int, a.connections.split(",")):
    world = World("--ulimit nofile=65536:65536")
    crowd = subprocess.Popen(["ip", "netns", "exec", "outside", "python3", "-c", CROWD, str(count)], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    first = crowd.stdout.readline().strip()
    r = subprocess.run([a.transplant, "move", "ledger", "--json", *a.flags], capture_output=True, text=True)
    crowd.stdin.write("\n")
    crowd.stdin.flush()
    then = crowd.stdout.readline().strip()
    last = world.end(others=2 * count)
    good = r.returncode == 0 and then.startswith(f"{count} ") and then.endswith("[]") and first.endswith("[]") and not last["wrong"]
    failed += not good
    if r.returncode:
        print("FAIL", r.stderr, first, then, last["wrong"], flush=True)
        drop(a, None)
        continue
    m = json.loads(r.stdout)
    print(f"{'ok  ' if good else 'FAIL'} {count} open connections: held {m['held_ms']:.0f} ms, "
          f"{', '.join('%s %d' % (s['name'], s['ms']) for s in m['steps'][-7:])}. Then all of them once more: {then} {last['wrong'] or ''}", flush=True)
    sh(f"{a.transplant} forget ledger")
    drop(a, m["machine"])
print(json.dumps({"failed": failed}))
sys.exit(1 if failed else 0)
