# A stack on a network of its own, as docker compose makes one: visitors -> web -> store, each found by name. Only web moves.
# Then web ends, its machine stops and starts, and its machine loses its power: each time it has to come back by itself.
#   stack.py [--transplant PATH] -- FLAGS FOR transplant move
import argparse, http.client, json, os, subprocess, sys, time, urllib.request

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
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
