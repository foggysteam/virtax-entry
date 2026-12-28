# A stack of three, as docker compose makes it: web, db and cache, all with "restart: always". Only db moves. Then it goes
# through what happens to a stack: it sleeps and is woken by web, it goes back to a point, docker compose is told "up" again,
# and the host restarts twice. Three parts, because the host restarts between them. Runs as root on the old host.
#   shop.py first | second | last   [--transplant PATH]
import argparse, json, os, subprocess, sys, time

from moves import here, outside, sh

p = argparse.ArgumentParser()
p.add_argument("part", choices=["first", "second", "last"])
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
a = p.parse_args()
KEPT, COMPOSE, wrong = "/var/tmp/shop.json", f"docker compose --progress quiet -f {here}/apps/shop/compose.yaml", []

# Customers on another computer: four that keep their connection to web. The longest wait counts one that still waits.
CUSTOMERS = r'''
import http.client, json, sys, threading, time
seen, lock, since, buys = {"orders": 0, "last": 0, "errors": [], "longest_ms": 0}, threading.Lock(), {}, threading.Event()
def customer(n):
    c = None
    while True:
        since.pop(n, None)
        buys.wait()
        began = since[n] = time.monotonic()
        try:
            c = c or http.client.HTTPConnection("192.0.2.1", 8081, timeout=60)
            c.request("GET", f"/buy/{n}")
            got = json.loads(c.getresponse().read())
            with lock:
                if "order" in got:
                    seen["orders"] += 1
                    seen["last"] = max(seen["last"], got["order"])
                else:
                    seen["errors"].append(got["error"])
        except Exception as e:
            c = None
            with lock:
                seen["errors"].append(f"{type(e).__name__}: {e}"[:80])
            time.sleep(0.05)
        with lock:
            seen["longest_ms"] = max(seen["longest_ms"], round((time.monotonic() - began) * 1000))
        time.sleep(0.01)
for n in range(4):
    threading.Thread(target=customer, args=(n,), daemon=True).start()
for line in sys.stdin:
    if line == "stop\n":
        buys.clear()
        while since:
            time.sleep(0.01)
    with lock:
        waits = max([0, *(time.monotonic() - t for t in list(since.values()))])
        print(json.dumps(seen | {"longest_ms": max(seen["longest_ms"], round(waits * 1000))}), flush=True)
        seen.update(orders=0, errors=[], longest_ms=0)
    if line == "buy\n":
        buys.set()
'''


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def transplant(words):
    r = subprocess.run([a.transplant, *words.split()], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit(f"transplant {words}: {r.stderr}")
    return json.loads(r.stdout) if r.stdout.startswith(("{", "[")) else r.stderr.strip()


def customers(word=""):
    outsiders.stdin.write(word + "\n")
    outsiders.stdin.flush()
    return json.loads(outsiders.stdout.readline())


def web(path="state", seconds=60):
    """What web says to somebody outside. While it says nothing, it is asked again."""
    began = time.monotonic()
    while True:
        said = sh(f"ip netns exec outside curl -s -m 30 http://192.0.2.1:8081/{path}", check=False)
        if said.startswith("{") and "error" not in said or time.monotonic() - began > seconds:
            return json.loads(said or '{"error": "web says nothing"}') | {"after": round(time.monotonic() - began, 1)}
        time.sleep(0.2)


def buys(seconds, what, broken=0):
    """The customers buy for some time, and all is well: every order that was confirmed is there, and there is no other one."""
    before = web()
    customers("buy")
    time.sleep(seconds)
    got, now = customers("stop"), web()
    good = not got["errors"] and got["orders"] > 20 and now.get("orders") == before["orders"] + got["orders"] and now["sold"] == before["sold"] + got["orders"] and len(now["broken"]) - len(before["broken"]) <= broken
    check(good, f"{what}: {got['orders']} orders in {seconds} s, all in the database and counted, longest wait {got['longest_ms']} ms {'' if good else (got, before, now)}")
    return now


def addresses():
    """Who has which address, and that no two have the same."""
    all = json.loads(sh("docker network inspect shop_default"))[0]["Containers"].values()
    found = {c["Name"]: c["IPv4Address"].split("/")[0] for c in all}
    check(len(set(found.values())) == len(found), f"each has an address of its own: {found}")
    return found


def shut_out():
    """The database with the old files does not run, or is on no network, and a stand-in has its place."""
    for _ in range(100):
        old = json.loads(sh("docker inspect shop-db-1"))[0]
        if not (old["State"]["Running"] and old["NetworkSettings"]["Networks"]) and sh("docker ps -q --filter name=transplant-") and db_port() == "N":
            return True
        time.sleep(0.2)
    return False


def db_port():
    """The database's own published port, from outside: it answers the first question of its protocol."""
    return sh("ip netns exec outside python3 -c 'import socket; s = socket.create_connection((\"192.0.2.1\", 54321), 5); s.sendall(b\"\\0\\0\\0\\x08\\x04\\xd2\\x16\\x2f\"); print(s.recv(1).decode())'", check=False)


def restart():
    json.dump(kept, open(KEPT, "w"))
    print(json.dumps({"failed": len(wrong)}), "This host restarts now", flush=True)
    sh("sync; systemctl reboot")
    sys.exit(1 if wrong else 0)


outside()
outsiders = subprocess.Popen(["ip", "netns", "exec", "outside", "python3", "-u", "-c", CUSTOMERS], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
if a.part == "first":
    sh(f"{COMPOSE} down -v", check=False)
    sh(f"{COMPOSE} up -d --build --wait")
    before = web()
    address = addresses()["shop-db-1"]
    customers("buy")
    moved = transplant("move shop-db-1 --json")
    time.sleep(1)
    got, now = customers("stop"), web()
    check(not got["errors"] and now["orders"] == got["orders"] and got["longest_ms"] < moved["held_ms"] + 700 and now["connects"] == before["connects"] == 4 and not now["broken"],
          f"db moved, held still for {moved['held_ms']:.0f} ms: {got['orders']} orders meanwhile, longest wait {got['longest_ms']} ms, web's 4 connections to it are the same {got['errors'][:3]} {now}")
    print("     ", transplant("watch --install"))

    transplant("sleep shop-db-1")
    phase = json.loads(sh(f"vx machine get {moved['machine']} --json"))["phase"]
    time.sleep(20)  # Docker's proxy asks every 15 seconds if the other side is there
    slept = json.loads(sh(f"vx machine get {moved['machine']} --json"))["phase"]
    said = web("buy/one")
    now = web()
    woke = sh("journalctl -u transplant -o cat -n 50 | grep ' awake after ' | tail -1", check=False)
    # Half a second on a server of its own. In a virtual machine of a virtual machine, reading the memory back took 5 s.
    check(phase == slept == "hibernated" and said["after"] < 15 and "order" in said and now["connects"] == 4 and not now["broken"], f"db sleeps, and web's question wakes it: answered {said['after']} s later on a connection from before: {said}. The watcher says: {woke}")

    then = web()
    transplant("point shop-db-1 good")
    customers("buy")
    time.sleep(2)
    lost = customers("stop")["orders"]
    print("     ", transplant("back shop-db-1 good").splitlines()[-1])
    now = web()
    check(now["orders"] == then["orders"] and now["sold"] == then["sold"] + lost and lost > 20, f"back at the point: {lost} orders are gone from db, and only from there: {now}")
    buys(3, "after that", broken=4)

    r = subprocess.run(f"{COMPOSE} up -d", shell=True, capture_output=True, text=True)
    print(f"      docker compose up -d says: {(r.stdout + r.stderr).strip()[-200:]!r}")
    buys(3, "after docker compose up -d")
    # Somebody who does not know of the move lets docker compose make a new db: right in the old one's place, and then with
    # its network gone meanwhile too.
    r = subprocess.run(f"{COMPOSE} up -d --force-recreate --no-deps db", shell=True, capture_output=True, text=True)
    check(shut_out(), f"docker compose makes a new db on the old files, and nobody reaches it: {(r.stdout + r.stderr).strip()[-150:]!r}")
    buys(3, "and after that", broken=4)
    sh("systemctl stop transplant; docker rm -f $(docker ps -aq --filter name=transplant-)")
    was = sh("docker network inspect -f '{{.Id}}' shop_default")
    asked = time.time()
    r = subprocess.run(f"{COMPOSE} down; systemctl start transplant; {COMPOSE} up -d --wait", shell=True, capture_output=True, text=True)
    check(not r.returncode and shut_out() and sh("docker network inspect -f '{{.Id}}' shop_default") != was, f"docker compose down and up --wait: another network, and a new db that nobody reaches {r.stderr[-150:] if r.returncode else ''}")
    began, ended = 0, 0
    for e in map(json.loads, sh(f"docker events --since {asked:.3f} --until {time.time():.3f} --format '{{{{json .}}}}'").splitlines()):
        who = e["Actor"]
        if e["Type"] == "container" and e["Action"] == "start" and who["Attributes"]["name"] == "shop-db-1":
            began, new = e["timeNano"], who["ID"]
        elif began and not ended and e["Type"] == "network" and e["Action"] == "disconnect" and who["Attributes"]["container"] == new:
            ended = e["timeNano"]
    check(0 < ended - began < 2e9, f"nobody could reach that new db any more {(ended - began) / 1e6:.0f} ms after its start")
    web()
    customers("buy")  # web itself is another one now, so the customers have to connect to it again first
    time.sleep(0.5)
    customers("stop")
    buys(3, "db goes on in its machine, on the new network", broken=8)

    kept = {"address": address, "orders": web()["orders"], "last": web()["last"]}
    restart()

kept = json.load(open(KEPT))
if a.part == "last":
    machine, state = "", {}
    for _ in range(120):
        try:
            state = transplant("status")[0]
            machine = json.loads(sh(f"vx machine get {state['MachineID']} --json"))["phase"]
            if state["Owner"] == "moved":
                break
        except (Exception, SystemExit) as e:
            machine = str(e)
        time.sleep(1)
    time.sleep(12)  # the watcher looks every 5 seconds, and each time it finds no network
    machine, state = json.loads(sh(f"vx machine get {state['MachineID']} --json"))["phase"], transplant("status")[0]
    said = sh("journalctl -u transplant -b -o cat | tail -1")
    check(state["Owner"] == "moved" and machine in ("running", "hibernated"), f"docker compose down, and then this host has started: db is {machine} in its machine, and the watcher says: {said}")
    r = subprocess.run(f"{COMPOSE} up -d", shell=True, capture_output=True, text=True)
    check(not r.returncode, f"docker compose up -d starts the stack: {(r.stdout + r.stderr).strip()[-200:]!r}")
now = web(seconds=120)
up = float(open("/proc/uptime").read().split()[0])
check(now.get("orders") == kept["orders"] and now["last"] == kept["last"], f"{up:.0f} s after this host has started web answers again, with all {kept['orders']} orders: {now}")
for _ in range(100):  # the watcher looks every 5 seconds
    if sh("docker ps -q --filter name=transplant-", check=False) and db_port():
        break
    time.sleep(0.2)
names = addresses()
stand_in = [n for n in names if n.startswith("transplant-")]
check(len(stand_in) == 1 and names[stand_in[0]] == kept["address"] and len(names) == 3, f"Docker keeps db's address {kept['address']} for it, and its neighbours have others")
found = sh("docker exec shop-web-1 python -c 'import socket; print(sorted({a[4][0] for a in socket.getaddrinfo(\"db\", 5432, socket.AF_INET)}))'")
check(found == f"['{kept['address']}']", f"its neighbours find it by its name: {found}")
check(db_port() == "N", f"its published port leads to it: {db_port()!r}")
buys(3, "after the restart", broken=4)
state = transplant("status")[0]
check(state["Owner"] == "moved" and not state.get("Asleep") and not state.get("Warning"), f"status: {state['Owner']} {state.get('Warning', '')}")

if a.part == "second":
    # Somebody starts the old copy, as docker compose up does too. Its files are from before the move.
    for how in "docker start shop-db-1", f"{COMPOSE} up -d":
        subprocess.run(how, shell=True, capture_output=True)
        check(shut_out(), "nobody reaches the old copy after: " + how.split(" -f ")[0])
        buys(3, "and after that", broken=4)
        for _ in range(140):  # docker compose may wait for it, so it gets two minutes
            if sh("docker inspect -f '{{.State.Running}}' shop-db-1") == "false":
                break
            time.sleep(1)
        check(sh("docker inspect -f '{{.State.Running}}' shop-db-1") == "false", "and it is stopped later")
    # Who knows of the move says so in the compose file.
    r = subprocess.run(f"{COMPOSE} -f {here}/apps/shop/moved.yaml down && {COMPOSE} -f {here}/apps/shop/moved.yaml up -d", shell=True, capture_output=True, text=True)
    check(not r.returncode, f"with db marked as moved, docker compose takes the others down and up: {(r.stdout + r.stderr).strip()[-150:]!r}")
    web()
    customers("buy")  # to a new web
    time.sleep(0.5)
    customers("stop")
    buys(3, "and web finds db as before", broken=8)
    now = web()
    kept |= {"orders": now["orders"], "last": now["last"]}
    transplant("sleep shop-db-1")
    # When this host starts again, nothing is there that the way to db could be made on. That must not look like a move that never was.
    sh(f"systemctl stop transplant; docker rm -f $(docker ps -aq --filter name=transplant-); {COMPOSE} down")
    restart()

r = subprocess.run(f"{COMPOSE} up -d --force-recreate --no-deps db", shell=True, capture_output=True, text=True)
said = (r.stdout + r.stderr).strip()
check(r.returncode and "port is already allocated" in said, f"docker compose cannot make a new db in its place: {said[-150:]!r}")
buys(3, "and after that", broken=4)
sh("systemctl disable --now transplant; rm /etc/systemd/system/transplant.service; systemctl daemon-reload")
machine = transplant("status")[0]["MachineID"]
transplant("forget shop-db-1 --yes")
left = sh("nft list tables | grep transplant_; ip -o link | grep ' tp[0-9a-f]'; ip rule | grep fwmark; docker ps -aq --filter name=transplant-; ls /run/transplant", check=False)
check(not left, f"forget leaves nothing behind {left}")
sh(f"vx machine stop {machine} --force --wait; vx machine remove {machine} --disks all; for p in $(vx point list --json | jq -r '.points[].id'); do vx point remove $p; done; {COMPOSE} down -v; docker network rm shop_default", check=False)
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
