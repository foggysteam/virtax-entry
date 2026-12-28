# Moves real programs while they are under load, and judges by their own protocols. Runs as root on the old host.
#   real.py [--transplant PATH] [--times N] [--only NAME] -- FLAGS FOR transplant move
import argparse, json, os, subprocess, sys, time

from moves import drop, outside, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--times", type=int, default=1)
p.add_argument("--only", default="")
p.add_argument("--rehearse", type=int, default=1, help="this many rehearsals under the same load, before the move")
p.add_argument("flags", nargs="*")
a = p.parse_args()
APPS = {
    "postgres": ("postgres:18-alpine", 5432, "-e POSTGRES_HOST_AUTH_METHOD=trust -v real-pg:/var/lib/postgresql", "", "pg_isready -h 127.0.0.1 -q"),
    "redis": ("redis:8-alpine", 6379, "-v real-redis:/data", "redis-server --appendonly yes", "redis-cli ping"),
    "chat": ("node:24-alpine", 8080, f"-v {here}/apps/chat.js:/chat.js:ro", "node /chat.js", "wget -qO- http://127.0.0.1:8080"),
    "echo": ("python:3.13-alpine", "5300/udp", f"-v {here}/apps/echo.py:/echo.py:ro", "python -u /echo.py", "grep -q :14B4 /proc/net/udp"),
    "shared": ("python:3.13-alpine", 5400, f"-v {here}/apps/shared.py:/shared.py:ro", "python -u /shared.py", "grep -q :1518 /proc/net/tcp"),
    "maps": ("python:3.13-alpine", 5400, f"-v {here}/apps/maps.py:/maps.py:ro", "python -u /maps.py", "grep -q :1518 /proc/net/tcp"),
    # Its files are in memory, on a volume whose place is called /run/quick in there: /var/run is a link.
    "quick": ("python:3.13-alpine", 5400, f"-v {here}/apps/maps.py:/maps.py:ro --mount type=volume,src=real-quick,dst=/var/run/quick,volume-driver=local,volume-opt=type=tmpfs,volume-opt=device=tmpfs", "python -u /maps.py /var/run/quick", "grep -q :1518 /proc/net/tcp"),
}

failed = 0
for name, (image, port, options, command, ready) in APPS.items():
    if a.only and name != a.only:
        continue
    for _ in range(a.times):
        outside()
        sh(f"docker rm -fv {name}; docker volume rm real-pg real-redis real-quick", check=False)
        sh(f"docker run -d --name {name} -p {str(port).partition('/')[0]}:{port} {options} {image} {command}")
        for _ in range(150):
            if subprocess.run(f"docker exec {name} {ready}", shell=True, capture_output=True).returncode == 0:
                break
            time.sleep(0.2)
        load = subprocess.Popen(["ip", "netns", "exec", "outside", "python3", "-u", f"{here}/apps/load.py", name, "192.0.2.1"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)

        def say(word):
            load.stdin.write(word + "\n")
            load.stdin.flush()
            return json.loads(load.stdout.readline())

        time.sleep(2)
        lines = []
        for rehearsal in [True] * a.rehearse + [False]:
            say("mark")
            r = subprocess.run([a.transplant, "move", name, "--json", *a.flags, *(["--rehearse"] if rehearsal else [])], capture_output=True, text=True)
            time.sleep(1.5)
            seen = say("look")
            if r.returncode:
                print(f"FAIL  {name}: {r.stderr}\n{seen}", flush=True)
                break
            m = json.loads(r.stdout)
            lines.append(f"{'rehearsal' if rehearsal else 'move     '}  held {m['held_ms']:.0f} ms, {m['processes']} processes, memory {', '.join(str(x['pages'] * 4 // 1024) for x in m['rounds'])} MiB, "
                         f"files {', '.join(f'{x / (1 << 20):.1f}' for x in m['files_bytes'])} MiB, longest waits {seen['longest_ms']}")
            lines.append("           " + ", ".join(f"{s['name']} {s['ms']:.0f}" for s in m["steps"]))
        last = say("end")
        load.kill()
        ok = not last["wrong"] and not r.returncode
        failed += not ok
        print(f"{'PASS' if ok else 'FAIL'}  {name}: {last['done']}", flush=True)
        for line in lines + last["wrong"]:
            print("     ", line, flush=True)
        if not r.returncode:
            sh(f"{a.transplant} forget {name} --yes")
            drop(m["machine"])
sys.exit(1 if failed else 0)
