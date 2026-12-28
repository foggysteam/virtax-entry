# One server with both Docker and virtax starts again, after a container on it has moved. If the container slept, it goes on with its
# memory. If it was awake, that was a power cut for it: virtax starts its machine again, and the agent the container, from its files.
# Three parts, because the server restarts between them. Runs as root on that server.
#   alone.py first | second | last   [--transplant PATH]
import argparse, json, os, subprocess, sys, time, urllib.request

from moves import drop, here, sh

p = argparse.ArgumentParser()
p.add_argument("part", choices=["first", "second", "last"])
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
a = p.parse_args()
KEPT, wrong = "/var/tmp/alone.json", []


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def transplant(words):
    r = subprocess.run([a.transplant, *words.split()], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit(f"transplant {words}: {r.stderr}")
    return json.loads(r.stdout) if r.stdout.startswith(("{", "[")) else r.stderr.strip()


def get(path, seconds=10):
    """What web says at the port that Docker published. While it says nothing, it is asked again."""
    began = time.monotonic()
    while True:
        try:
            with urllib.request.urlopen(f"http://127.0.0.1:8080/{path}", timeout=5) as r:
                return json.loads(r.read())
        except (OSError, ValueError) as e:
            if time.monotonic() - began > seconds:
                return {"error": str(e)}
        time.sleep(0.2)


def up():
    return round(float(open("/proc/uptime").read().split()[0]))


def restart():
    with open(KEPT, "w") as f:
        json.dump(kept, f)
    print(json.dumps({"failed": len(wrong)}), "This server restarts now", flush=True)
    sh("sync; systemctl reboot")
    sys.exit(1 if wrong else 0)


if a.part == "first":
    sh("docker network create shop")
    sh(f"docker run -d --name web --network shop --restart always -p 8080:80 -v {here}/apps/web.py:/web.py:ro python:3.13-alpine python -u /web.py")
    first = get("keep/before", 60)
    moved = transplant("move web --json")
    now = get("kept")
    check(now["life"] == first["life"] and now["kernel"] != first["kernel"], f"web moved, held still for {moved['held_ms']:.0f} ms: {now}")
    transplant("watch --install")
    transplant("sleep web")
    phase = json.loads(sh(f"vx machine get {moved['machine']} --json"))["phase"]
    check(phase == "hibernated", f"and sleeps: its machine is {phase}")
    kept = {"machine": moved["machine"], "life": now["life"], "kernel": now["kernel"]}
    restart()

kept = json.load(open(KEPT))
now = get("kept", 240)
if a.part == "second":
    check(now.get("life") == kept["life"] and now["kept"] == ["before"] and now["kernel"] == kept["kernel"], f"it slept while this server started again, and {up()} s after the start it answers with its memory: {now}")
    get("keep/awake")
    restart()
check(now.get("life") not in (None, kept["life"]) and now["kept"] == ["before", "awake"] and now["kernel"] == kept["kernel"], f"it was awake while this server started again, and {up()} s after the start it answers in its machine, a new process with all its files: {now}")
time.sleep(12)  # the watcher looks every 5 seconds
state = transplant("status")[0]
check(state["Owner"] == "moved" and not state.get("Warning") and sh("docker inspect -f '{{.State.Running}}' web") == "false", f"status: {state['Owner']} {state.get('Warning', '')}, and the original does not run")
transplant("sleep web")
again = get("kept")
check(again.get("life") == now["life"], f"it sleeps and wakes as before: {again}")
sh("systemctl disable --now transplant; rm /etc/systemd/system/transplant.service; systemctl daemon-reload")
transplant("forget web --yes")
sh("docker rm -f web; docker network rm shop", check=False)
drop(kept["machine"])
print(json.dumps({"failed": len(wrong)}))
sys.exit(1 if wrong else 0)
