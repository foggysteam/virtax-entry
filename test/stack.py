# A stack on a network of its own, as docker compose makes one: visitors -> web -> store, each found by name. Only web moves.
# Then web ends, its machine stops and starts, and its machine loses its power: each time it has to come back by itself.
# In a second stack, of docker compose, both have moved, and somebody who does not know of it takes the stack down and up.
#   stack.py [--transplant PATH] -- FLAGS FOR transplant move
import argparse, http.client, json, os, socket, subprocess, sys, time, urllib.request

from moves import drop, here, sh

p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("flags", nargs="*")
a = p.parse_args()
wrong = []

# In a container of the same stack: asks web by name, one visitor on a new connection each time and one on a connection that it
# keeps, and prints what they saw when told to. The longest wait counts a visit that still waits.
VISITOR = r'''
import http.client, json, sys, threading, time
seen, lock, since = {"answers": 0, "errors": [], "longest_ms": 0, "backwards": 0}, threading.Lock(), {}
def visit(keeps):
    c, last = None, 0
    while True:
        began = since[keeps] = time.monotonic()
        try:
            c = keeps and c or http.client.HTTPConnection("web", 80, timeout=5)
            c.request("GET", "/count")
            n = json.loads(c.getresponse().read())["count"]
            with lock:
                seen["answers"] += 1
                seen["backwards"] += n <= last
                last = n
        except Exception as e:
            c = None
            with lock:
                seen["errors"].append(f"{type(e).__name__}: {e}"[:80])
            time.sleep(0.05)
        with lock:
            seen["longest_ms"] = max(seen["longest_ms"], round((time.monotonic() - began) * 1000))
        since[keeps] = float("inf")  # it waits for nothing now
        time.sleep(0.002)
for keeps in (False, True):
    threading.Thread(target=visit, args=(keeps,), daemon=True).start()
for line in sys.stdin:
    with lock:
        waits = max(0, *(time.monotonic() - t for t in since.values()))
        print(json.dumps(seen | {"longest_ms": max(seen["longest_ms"], round(waits * 1000))}), flush=True)
        seen.update(answers=0, errors=[], longest_ms=0)
'''


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def visits(seconds=0):
    if seconds:
        look()
        time.sleep(seconds)
    return look()


def look():
    visitor.stdin.write("\n")
    visitor.stdin.flush()
    return json.loads(visitor.stdout.readline())


def get(path):
    """From this host, through the published port."""
    try:
        with urllib.request.urlopen(f"http://127.0.0.1:8080/{path}", timeout=5) as r:
            return json.loads(r.read())
    except (OSError, http.client.HTTPException):
        return {}


def back(old, what, limit=60):
    """Waits until web answers in a new life, with its files, its name and its store."""
    began = time.monotonic()
    while time.monotonic() - began < limit:
        now = get("kept")
        if now and now["life"] != old:
            took = time.monotonic() - began
            look()
            for _ in range(70):  # a visitor whose web lost its power in the middle of an answer waits up to 5 seconds, and then has to hear of it
                time.sleep(0.1)
                seen = look()
                if seen["answers"] and not seen["errors"] and seen["longest_ms"] < 500:  # neither of the two waits any more
                    break
            seen = visits(1.5)
            good = now["kept"] == notes and seen["answers"] > 20 and not seen["errors"] and now["kernel"] == there
            check(good, f"{what}: back after {took:.1f} s with its files, {seen['answers']} answers by name in 1.5 s {'' if good else (now, notes, seen)}")
            return now["life"]
        time.sleep(0.1)
    check(False, f"{what}: not back after {limit} s")
    raise SystemExit(1)


sh("docker rm -f web store other visitor; docker network rm shop", check=False)
sh("docker network create shop")
sh("docker run -d --name store --network shop redis:8-alpine --save '' --appendonly no")
sh(f"docker run -d --name web --network shop --restart always -p 8080:80 -v {here}/apps/web.py:/web.py:ro python:3.13-alpine python -u /web.py")
visitor = subprocess.Popen(["docker", "run", "-i", "--rm", "--name", "visitor", "--network", "shop", "python:3.13-alpine", "python", "-u", "-c", VISITOR],
                           stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
for _ in range(100):
    if get("count"):
        break
    time.sleep(0.1)
notes, first = ["before"], get("keep/before")
time.sleep(1)
look()
get("lookups")

r = subprocess.run([a.transplant, "move", "web", "--json", *a.flags], capture_output=True, text=True)
if r.returncode:
    raise SystemExit(r.stderr)
result = json.loads(r.stdout)
time.sleep(1.5)
seen, now, lookups = visits(), get("keep/after"), get("lookups")
notes.append("after")
there = now["kernel"]
steps = ", ".join("%s %d" % (s["name"], s["ms"]) for s in result["steps"])
check(now["life"] == first["life"] and there != os.uname().release, f"web moved and is still the same process: held {result['held_ms']:.0f} ms: {steps}")
check(not seen["errors"] and not seen["backwards"] and seen["longest_ms"] < result["held_ms"] + 500,
      f"its visitors were answered {seen['answers']} times during the move and just after, longest wait {seen['longest_ms']} ms, {seen['errors'][:3]}")
time.sleep(4.5)  # a resolver whose answer was lost asks again after 2.5 to 5 seconds, and only then says so
later = get("lookups")
longest = max(lookups["longest_ms"], later["longest_ms"])
check(not lookups["failed"] and not later["failed"] and longest < result["held_ms"] + 500,
      f"it looked up {lookups['lookups'] + later['lookups']} names meanwhile, longest wait {longest} ms, {lookups['failed'] + later['failed']} failed")
seen = visits(1.5)
check(seen["answers"] > 20 and not seen["errors"], f"after it: {seen['answers']} answers in 1.5 s, web finds the store and the visitor finds web {seen['errors'][:3]}")
found = {n: get(f"find/{n}").get("found") for n in ("store", "STORE", "web", "nobody.invalid", "example.com")}
check(found["store"] and found["store"] == found["STORE"] == sh("docker inspect -f '{{.NetworkSettings.Networks.shop.IPAddress}}' store") and
      str(found["nobody.invalid"]).startswith("error") and found["example.com"][0].isdigit(), f"names within the machine: {found}")

# A fork of web has the same open doors, and must not write to the original's store through any of them.
forked = subprocess.run([a.transplant, "fork", "web", "--json"], capture_output=True, text=True)
at = json.loads(forked.stdout)[0]["ports"]["80"] if forked.returncode == 0 else "nowhere"
said, tried = sh(f"curl -s -m 20 http://{at}/find/store", check=False), sh(f"curl -s -m 20 http://{at}/count", check=False)
check('"kernel"' in said and "count" not in tried, f"a fork of web answers by itself, and does not reach the original's store: {said} {tried or 'no count'} {forked.stderr if forked.returncode else ''}")
subprocess.run([a.transplant, "drop", "web", *[f["name"] for f in json.loads(forked.stdout or "[]")]], capture_output=True)

# The store is made anew, and somebody else has its address by then. The new one counts from 1, and the visitor counts there too.
counted = get("count").get("count", 0)
sh("docker rm -f store; docker run -d --name other --network shop redis:8-alpine; docker run -d --name store --network shop redis:8-alpine --save '' --appendonly no; until docker exec store redis-cli ping; do sleep 0.05; done")
r = subprocess.run([a.transplant, "recover"], capture_output=True, text=True)
moved_to, got, count = sh("docker inspect -f '{{.NetworkSettings.Networks.shop.IPAddress}}' store"), get("find/store").get("found"), get("count")
check(got == moved_to != found["store"] and 0 < count.get("count", 0) < min(counted, 1000), f"its store was made anew at {moved_to} and not {found['store']}, and it finds the new one: {got} {count} {r.stderr.strip()}")
visits()

life = now["life"]
get("end/3")
life = back(life, "web ended by itself")
m = result["machine"]
get("keep/stop")
notes.append("stop")
sh(f"vx machine stop {m} --wait && vx machine start {m} --wait")
life = back(life, "its machine stopped and started")
get("keep/power")
notes.append("power")
sh(f"vx machine stop {m} --force --wait && vx machine start {m} --wait")
life = back(life, "its machine lost its power and started")

visitor.kill()
sh("docker rm -f visitor", check=False)
r = subprocess.run([a.transplant, "forget", "web", "--yes"], capture_output=True, text=True)
check(r.returncode == 0, f"forget {r.stderr}")
drop(result["machine"])
sh("docker rm -f web store other; docker network rm shop", check=False)

# Two that have nothing but what is in their memory.
PAIR = """
name: pair
services:
  a: {image: "redis:8-alpine", command: --save '', ports: ["7101:6379"], healthcheck: &ready {test: redis-cli ping, interval: 1s}}
  b: {image: "redis:8-alpine", command: --save '', ports: ["7102:6379"], healthcheck: *ready, depends_on: {a: {condition: service_healthy}}}
"""


def compose(words):
    return subprocess.run(["docker", "compose", "--progress", "quiet", "-f", "-", *words.split()], input=PAIR, capture_output=True, text=True)


def say(words, at):
    try:
        with socket.create_connection(at, 5) as s:
            s.sendall(words.encode() + b"\r\n")
            return s.recv(100).decode().split("\r\n")[-2]
    except (OSError, IndexError) as e:
        return repr(e)


def told():
    """What both have in their memory, through their published ports, and for a neighbour that asks for them by name."""
    return [say("GET word", ("127.0.0.1", port)) for port in (7101, 7102)] + [
        sh(f"docker run --rm --network pair_default redis:8-alpine timeout 5 redis-cli -h {n} get word", check=False) for n in "ab"]


compose("down")
sh("docker network rm pair_default", check=False)
r = compose("up -d --wait")
check(r.returncode == 0, f"a second stack {r.stderr[-200:]}")
machines = {}
for n, port in ("a", 7101), ("b", 7102):
    say(f"SET word {n}-from-before", ("127.0.0.1", port))
    r = subprocess.run([a.transplant, "move", f"pair-{n}-1", "--json", *a.flags], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit(r.stderr)
    machines[n] = json.loads(r.stdout)
right = ["a-from-before", "b-from-before"] * 2
check((got := told()) == right, f"both have moved: {got}")
for time_ in range(1, 4):
    sh("docker rm -f $(docker ps -aq --filter name=transplant-)", check=False)  # what keeps their places, or docker compose would be refused their ports
    compose("down")
    watch = subprocess.Popen([a.transplant, "watch", "--stay"], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
    r = compose("up -d --wait")
    began, got, new = time.monotonic(), [], {}
    while time.monotonic() - began < 30 and (got != right or any(new.values())):
        time.sleep(0.5)
        new = {n: (json.loads(sh(f"docker inspect pair-{n}-1", check=False) or "[]") or [{}])[0].get("NetworkSettings", {}).get("Networks") for n in "ab"}
        got = told()
    runs = [sh(f"docker inspect -f '{{{{.State.Running}}}}' pair-{n}-1", check=False) for n in "ab"]
    took = time.monotonic() - began
    good = r.returncode == 0 and got == right and not any(new.values()) and runs == ["true"] * 2 and took < 10
    watch.terminate()
    said = watch.communicate()[1]
    check(good, f"docker compose down and up, time {time_}: both new ones run and nobody reaches them, and those that moved are found {took:.1f} s later: {got} {'' if good else (new, runs, r.stderr[-300:], said)}")

# The network is gone, and one of the two leaves for good.
r = subprocess.run([a.transplant, "open", "pair-a-1", "--from", "everybody"], capture_output=True, text=True)
sh("docker rm -f $(docker ps -aq --filter name=transplant-)", check=False)
compose("down")
gone = not sh("docker network ls -q --filter name=pair_default")
r = subprocess.run([a.transplant, "leave", "pair-a-1", "--yes"], capture_output=True, text=True)
state = json.loads(sh(f"{a.transplant} status"))
got = say("GET word", (machines["a"]["address"], 6379))
check(gone and r.returncode == 0 and [s["Container"] for s in state] == ["pair-b-1"] and got == "a-from-before", f"after docker compose down the first one leaves this host all the same, and goes on: {got} {r.stderr.strip()}")
r = subprocess.run([a.transplant, "forget", "pair-b-1", "--yes"], capture_output=True, text=True)
check(r.returncode == 0 and "transplant_" not in sh("nft list tables"), f"and this host forgets the other one {r.stderr}")
for m in machines.values():
    drop(m["machine"])
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
