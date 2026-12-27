# What a move costs a database that shares its disk, besides the pause: the payments of the demo's shop in each second, with the
# files copied at full speed and with the copy holding back, and with another build of transplant if one is named, in turns.
#   neighbour.py [--times 2] [--rehearse] [--other PATH] [--transplant PATH] -- FLAGS FOR transplant move
# With --rehearse each move comes right after a rehearsal, as in the demo, when the disk may still be busy with that.
import argparse, json, os, subprocess, sys, time

from moves import drop, here, sh

p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--other", default="")
p.add_argument("--times", type=int, default=2)
p.add_argument("--rehearse", action="store_true")
p.add_argument("flags", nargs="*")
a = p.parse_args()
os.environ["PGPASSWORD"] = os.urandom(8).hex()
compose, db, shop = f"docker compose --progress quiet -f {here}/../demo/compose.yaml", "transplant-demo-db-1", "transplant-demo-shop-1"
failed = 0


def move(program, *flags):
    began = time.time()
    r = subprocess.run([program, "move", db, "--json", *flags, *a.flags], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit(r.stderr)
    return json.loads(r.stdout), began, time.time()


sh(f"{compose} down -v --timeout 1", check=False)
ways = [("full speed", a.transplant, ["--full-speed"]), ("holding back", a.transplant, [])] + ([("other build", a.other, [])] if a.other else [])
# The first rehearsal of each build also makes the disk for machines.
for name, program, flags in [("the disk, and a rehearsal", w[1], None) for w in ways[1:]] + ways * a.times:
    sh(f"{compose} up -d --wait")
    time.sleep(8)
    parts = []
    if flags is None:
        parts.append((name, *move(program, "--rehearse")))
    else:
        if a.rehearse:
            parts.append((name + ", rehearsal", *move(program, "--rehearse", *flags)))
        parts.append((name, *move(program, *flags)))
    time.sleep(4)
    sh(f"docker kill -s ALRM {shop}; docker wait {shop}; rm -rf /tmp/shop; mkdir /tmp/shop; docker cp -q {shop}:/tmp - | tar -xC /tmp/shop")
    ok = "number of failed transactions: 0 " in sh(f"docker logs {shop} 2>&1")
    failed += not ok
    payments = []  # when each was confirmed, how long after it was due, and how long the database took for it
    for line in sh("cat /tmp/shop/tmp/payments*").splitlines():
        f = line.split()
        payments.append((int(f[4]) + int(f[5]) / 1e6, int(f[2]) / 1e6, (int(f[2]) - int(f[6])) / 1e6))
    for what, m, began, ended in parts:
        during = [x for x in payments if began <= x[0] <= ended + 3]
        paid = {}
        for at, _, _ in payments:
            paid[int((at - began) // 1)] = paid.get(int((at - began) // 1), 0) + 1
        steps = {s["name"]: round(s["ms"]) for s in m["steps"]}
        print(f"{'ok   ' if ok else 'FAIL '} {what:12}  took {ended - began:.1f} s, held still {m['held_ms']:.0f} ms, slowest payment {max(x[2] for x in during):.2f} s, "
              f"latest {max(x[1] for x in during):.2f} s after it was due (just before: {max([x[1] for x in payments if began - 2 <= x[0] < began], default=0):.2f} s)", flush=True)
        print("      payments in each second:", " ".join(str(paid.get(s, 0)) for s in range(-3, int(ended - began) + 4)), flush=True)
        print("      steps in ms:", steps, flush=True)
    if flags is not None:
        drop(m["machine"])
        sh(f"{a.transplant} forget {db} --yes")
    sh(f"{compose} down -v --timeout 1")
print(json.dumps({"failed": failed}))
sys.exit(1 if failed else 0)
