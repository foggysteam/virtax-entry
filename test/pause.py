# How long a container stands still against how much memory it has, with and without copying ahead. Every number is a real
# move with clients connected, and "clients" is the longest that one of them waited for an answer, during the move and then in
# the five seconds after it. Runs as root on the old host.
#   pause.py [--sizes 64,256,1024] [--rates 0,40] [--times 3] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, json, os, statistics, subprocess, sys, time

from moves import World, drop, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--sizes", default="0,128,256,512,1024")
p.add_argument("--rates", default="0,40", help="MiB written each second while it runs")
p.add_argument("--times", type=int, default=3)
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--seconds", type=int, default=0)
p.add_argument("flags", nargs="*")
a = p.parse_args()
began = time.time()

rows, failed = [], 0
for rate in map(int, a.rates.split(",")):
    for size in map(int, a.sizes.split(",")):
        for ahead in (True, False):
            if not size and rate or not ahead and rate:
                continue
            held, waits, later, copies, restores, sent = [], [], [], [], [], []
            for _ in range(a.times):
                if a.seconds and time.time() - began > a.seconds:
                    break
                world = World(f"-e MIB_IDLE={size} -e MIB_PER_SECOND={rate}")
                time.sleep(0.5)
                world.say("mark")
                r = subprocess.run([a.transplant, "move", "ledger", "--json", *a.flags, *([] if ahead else ["--no-precopy"])], capture_output=True, text=True)
                time.sleep(0.2)
                during = world.say("look")
                world.say("mark")
                time.sleep(5)
                last = world.end()
                if r.returncode or last["wrong"]:
                    failed += 1
                    print("FAIL", r.stderr, last["wrong"], flush=True)
                    if r.returncode == 0:
                        sh(f"{a.transplant} forget ledger")
                        drop(a, json.loads(r.stdout)["machine"])
                    else:
                        drop(a, None)
                    continue
                m = json.loads(r.stdout)
                step = {s["name"]: s["ms"] for s in m["steps"]}
                held.append(m["held_ms"]), waits.append(during["longest_ms"]), later.append(last["longest_ms"]), copies.append(step["copy"]), restores.append(step["restore"])
                sent.append(m["rounds"][-1]["pages"] / 256)
                sh(f"{a.transplant} forget ledger")
                drop(a, m["machine"])
            if held:
                mid = statistics.median
                rows.append({"memory_mib": size, "writes_mib_s": rate, "ahead": ahead, "held_ms": round(mid(held)), "held_most_ms": round(max(held)), "clients_ms": round(mid(waits)), "clients_after_ms": round(mid(later)),
                             "last_copy_mib": round(mid(sent), 1), "copy_ms": round(mid(copies)), "restore_ms": round(mid(restores)), "moves": len(held)})
                x = rows[-1]
                print(f"{size:5} MiB, writes {rate:3} MiB/s, {'copied ahead' if ahead else 'all at once '}: held {x['held_ms']:5} ms (most {x['held_most_ms']}), clients {x['clients_ms']:5} ms and then {x['clients_after_ms']:4} ms, "
                      f"last copy {x['last_copy_mib']:6} MiB in {x['copy_ms']:4} ms, restore {x['restore_ms']:4} ms, {len(held)} moves", flush=True)
print(json.dumps({"kernel": os.uname().release, "failed": failed, "rows": rows}))
sys.exit(1 if failed else 0)
