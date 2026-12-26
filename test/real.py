# Moves real programs while they are under load, and judges by their own protocols. Runs as root on the old host.
#   real.py [--transplant PATH] [--times N] [--only NAME] -- FLAGS FOR transplant move
import argparse, json, os, struct, socket, subprocess, sys, time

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
}


def sh(command, check=True):
    r = subprocess.run(command, shell=True, capture_output=True, text=True)
    if check and r.returncode:
        raise SystemExit(f"{command}: {r.stdout}{r.stderr}")
    return r.stdout.strip()


def outside():
    sh("ip netns del outside; ip link del out0", check=False)
    sh("ip netns add outside; ip link add out0 type veth peer name eth0 netns outside; ip addr add 192.0.2.1/24 dev out0; ip link set out0 up;"
       "ip -n outside addr add 192.0.2.2/24 dev eth0; ip -n outside link set eth0 up; ip -n outside link set lo up; ip -n outside route add default via 192.0.2.1")


def drop(machine):
    if "--to" in a.flags:
        flag = lambda name: a.flags[a.flags.index(name) + 1]
        body = json.dumps({"Token": open(flag("--token-file")).read().strip(), "Op": "drop", "Args": {}}).encode()
        with socket.create_connection((flag("--to"), 4787), 10) as s:
            s.sendall(struct.pack(">I", len(body)) + body)
            s.recv(1 << 16)
    else:
        sh(f"vx machine stop --force --wait {machine}; vx machine remove --disks all {machine}", check=False)


failed = 0
for name, (image, port, options, command, ready) in APPS.items():
    if a.only and name != a.only:
        continue
    for _ in range(a.times):
        outside()
        sh(f"docker rm -fv {name}; docker volume rm real-pg real-redis", check=False)
        sh(f"docker run -d --name {name} -p {port}:{port} {options} {image} {command}")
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
            sh(f"{a.transplant} forget {name}")
            drop(m["machine"])
        elif "--to" in a.flags:
            drop("")
sys.exit(1 if failed else 0)
