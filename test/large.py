# How long a large Postgres stands still: its shared buffers are filled, and a shop pays into it 300 times a second. Every
# number is a real move. The books have to balance afterwards. Runs as root on the old host.
#   large.py [--sizes 1,2,4] [--writes] [--clients 20] [--away 0] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, glob, json, os, re, socket, subprocess, sys, threading, time

from moves import drop, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--sizes", default="1,2,4", help="GiB of shared_buffers")
p.add_argument("--writes", action="store_true", help="it writes what has changed in its tables to the disk all the time, and not once an hour")
p.add_argument("--clients", type=int, default=20)
p.add_argument("--away", type=float, default=0, help="milliseconds that the way to the machine and back takes longer than it does")
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("flags", nargs="*")
a = p.parse_args()
IMAGE, failed = "postgres:18-alpine", 0


def farther():
    """Holds back all that goes to the machine, as soon as there is one."""
    for _ in range(1200):
        for path in glob.glob("/var/lib/transplant/*/journal.json"):
            try:
                x = json.load(open(path))["Machine"]
                at, agent = x["Address"], x["Agent"].rsplit(":", 1)
                socket.create_connection(agent, 5).close()
            except (OSError, ValueError, KeyError):
                continue
            if at:
                farther.device = re.search(r" dev (\S+)", sh(f"ip -o route get {at}"))[1]
                said = sh(f"tc qdisc replace dev {farther.device} root netem delay {a.away}ms limit 100000 2>&1; tc qdisc show dev {farther.device}", check=False)
                began = time.monotonic()
                socket.create_connection(agent, 5).close()
                print(f"{said}: a connection to the machine takes {(time.monotonic() - began) * 1000:.1f} ms", flush=True)
                return
        time.sleep(0.1)


farther.device = ""
psql = lambda sql: sh(f"docker exec bank-client psql -h bank -qAtXc \"{sql}\"")

for size in map(int, a.sizes.split(",")):
    sh("docker rm -fv bank bank-client bank-shop; docker volume rm bank; docker network create bank", check=False)
    sh(f"docker run -d --name bank --network bank --shm-size {size + 1}g -v bank:/var/lib/postgresql -e POSTGRES_HOST_AUTH_METHOD=trust {IMAGE} -c shared_buffers={size}GB -c max_connections=300 -c max_wal_size=8GB -c checkpoint_timeout={'30s' if a.writes else '60min'}")
    sh(f"docker run -d --init --name bank-client --network bank -e PGUSER=postgres {IMAGE} sleep infinity")
    while sh("docker exec bank-client pg_isready -h bank -q && echo yes", check=False) != "yes":
        time.sleep(0.5)
    time.sleep(2)
    sh(f"docker exec bank-client pgbench -h bank -i -q -s {size * 70}")  # 15 MB for each, so the buffers are full
    psql("create extension pg_prewarm")
    psql("select sum(pg_prewarm(c.oid)) from pg_class c where relname like 'pgbench%'")
    used = psql("create extension pg_buffercache; select count(*) * 8 / 1024 from pg_buffercache where relfilenode is not null")
    sh(f"docker run -d --name bank-shop --network bank -e PGUSER=postgres {IMAGE} pgbench -h bank -n -c {a.clients} -j 4 -R 300 -T 3600 -l --log-prefix=/tmp/p")
    time.sleep(5)
    began = time.time()
    if a.away:
        threading.Thread(target=farther).start()
    r = subprocess.run([a.transplant, "move", "bank", "--json", *a.flags], capture_output=True, text=True)
    if farther.device:
        sh(f"tc qdisc del dev {farther.device} root", check=False)
    time.sleep(10)
    sh("docker kill -s ALRM bank-shop; docker wait bank-shop", check=False)
    said = sh("docker logs bank-shop 2>&1")
    paid, lost = int(re.search(r"actually processed: (\d+)", said)[1]), int(re.search(r"failed transactions: (\d+)", said)[1])
    payments = [(int(f[4]) + int(f[5]) / 1e6, int(f[2]) / 1e6) for f in map(str.split, sh("docker cp -q bank-shop:/tmp - | tar -xO").splitlines())]
    books = psql("select count(*) = %d and sum(delta) = (select sum(abalance) from pgbench_accounts) and sum(delta) = (select sum(bbalance) from pgbench_branches) from pgbench_history" % paid)
    if r.returncode or lost or books != "t":
        failed += 1
        print(f"FAIL {size} GiB: {r.stderr} {lost} payments failed, books balance: {books}", flush=True)
    if r.returncode == 0:
        m = json.loads(r.stdout)
        step, rounds = {s["name"]: round(s["ms"]) for s in m["steps"]}, m["rounds"]
        # The slowest payment that was under way before, while and after the container stood still.
        held = began + sum(s["ms"] for s in m["steps"][:[s["name"] for s in m["steps"]].index("hold")]) / 1000
        slowest = lambda which: max((wait for end, wait in payments if which(end - wait, end)), default=0)
        while_copied, while_held = slowest(lambda start, end: end < held), slowest(lambda start, end: end >= held and start <= held + m["held_ms"] / 1000)
        after = slowest(lambda start, end: start > held + m["held_ms"] / 1000)
        print(f"{size} GiB of shared buffers, {used} MiB of them in use, {a.clients} clients: stood still for {m['held_ms'] / 1000:.2f} s (copy {step['copy']} ms, restore {step['restore']} ms), after {len(rounds)} stops of {sum(x['frozen_ms'] for x in rounds):.0f} ms together, the longest {max(x['frozen_ms'] for x in rounds):.0f} ms. "
              f"The slowest of {paid} payments: {while_copied:.2f} s while it was copied, {while_held:.2f} s over the pause, {after:.2f} s after it. First round {rounds[0]['pages'] // 256} MiB, last {rounds[-1]['pages'] / 256:.0f} MiB, whole move {sum(s['ms'] for s in m['steps']) / 1000:.0f} s", flush=True)
        print(json.dumps(m["copy"]), json.dumps(m["restore"]), json.dumps(step), [(x["pages"] // 256, round(x["frozen_ms"])) for x in rounds], [n >> 20 for n in m["files_bytes"]], [n >> 20 for n in m["files_read"]], flush=True)
        sh(f"{a.transplant} forget bank --yes")
        drop(m["machine"])
    sh("docker rm -fv bank bank-client bank-shop; docker volume rm bank; docker network rm bank", check=False)
sys.exit(1 if failed else 0)
