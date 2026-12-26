# What a move costs a database that shares its disk, besides the pause: the payments of the demo's shop in each second, with the
# files copied at full speed and with the copy holding back, and with another build of transplant if one is named, in turns.
#   neighbour.py [--times 2] [--other PATH] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, json, os, subprocess, sys, time

from moves import drop, here, sh

p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--other", default="")
p.add_argument("--times", type=int, default=2)
p.add_argument("flags", nargs="*")
a = p.parse_args()
os.environ["PGPASSWORD"] = os.urandom(8).hex()
compose, db, shop = f"docker compose --progress quiet -f {here}/../demo/compose.yaml", "transplant-demo-db-1", "transplant-demo-shop-1"
failed = 0
sh(f"{compose} down -v --timeout 1", check=False)
ways = [("full speed", a.transplant, ["--full-speed"]), ("holding back", a.transplant, [])] + ([("other build", a.other, [])] if a.other else [])
# The first move of all also makes the disk for machines, and is not counted.
for name, program, flags in [("", w[1], ["--rehearse"]) for w in ways[1:]] + ways * a.times:
    sh(f"{compose} up -d --wait")
    time.sleep(8)
    began = time.time()
    r = subprocess.run([program, "move", db, "--json", *flags, *a.flags], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit(r.stderr)
    m, took = json.loads(r.stdout), time.time() - began
    if flags != ["--rehearse"]:
        time.sleep(4)
        sh(f"docker kill -s ALRM {shop}; docker wait {shop}; rm -rf /tmp/shop; mkdir /tmp/shop; docker cp -q {shop}:/tmp - | tar -xC /tmp/shop")
        said = sh(f"docker logs {shop} 2>&1")
        paid, slowest, usual = {}, 0, 0
        for line in sh("cat /tmp/shop/tmp/payments*").splitlines():
            f = line.split()
            ended, waited = int(f[4]) + int(f[5]) / 1e6 - began, int(f[2]) / 1e6
            paid[int(ended // 1)] = paid.get(int(ended // 1), 0) + 1
            if ended >= 0:
                slowest = max(slowest, waited)
            else:
                usual = max(usual, waited)
        ok = "number of failed transactions: 0 " in said
        failed += not ok
        steps = {s["name"]: round(s["ms"]) for s in m["steps"]}
        print(f"{'ok   ' if ok else 'FAIL '} {name:12}  the move took {took:.1f} s, held still {m['held_ms']:.0f} ms, slowest payment {slowest:.2f} s (before the move {usual:.2f} s)", flush=True)
        print("      payments in each second:", " ".join(str(paid.get(s, 0)) for s in range(-5, int(took) + 4)), flush=True)
        print("      steps in ms:", steps, "memory rounds in MiB and ms:", [(x["pages"] // 256, round(x["frozen_ms"])) for x in m["rounds"]], flush=True)
        drop(a, m["machine"])
        sh(f"{a.transplant} forget {db}")
    sh(f"{compose} down -v --timeout 1")
print(json.dumps({"failed": failed}))
sys.exit(1 if failed else 0)
