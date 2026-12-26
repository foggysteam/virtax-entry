# What the tests share: a client's network outside this host, the program under test with its load, and removing a copy.
import json, os, socket, struct, subprocess, time

here = os.path.dirname(os.path.abspath(__file__))


def sh(command, check=True):
    r = subprocess.run(command, shell=True, capture_output=True, text=True)
    if check and r.returncode:
        raise SystemExit(f"{command}: {r.stdout}{r.stderr}")
    return r.stdout.strip()


def outside():
    """A network namespace that reaches this host as any other computer does, so that it uses the published port."""
    sh("ip netns del outside; ip link del out0", check=False)
    sh("ip netns add outside; ip link add out0 type veth peer name eth0 netns outside; ip addr add 192.0.2.1/24 dev out0; ip link set out0 up;"
       "ip -n outside addr add 192.0.2.2/24 dev eth0; ip -n outside link set eth0 up; ip -n outside link set lo up; ip -n outside route add default via 192.0.2.1")


def drop(options, machine):
    """Removes a copy: with its machine, or out of a machine that --to names and that stays."""
    if "--to" in options.flags:
        flag = lambda name: options.flags[options.flags.index(name) + 1]
        def order(op, args):
            body = json.dumps({"Token": open(flag("--token-file")).read().strip(), "Op": op, "Args": args}).encode()
            with socket.create_connection((flag("--to"), 4787), 10) as s:
                s.sendall(struct.pack(">I", len(body)) + body)
                return json.loads(s.makefile("rb").read()[4:])
        order("drop", {"Move": order("status", {})["Result"]["Move"]})
    elif machine:
        sh(f"for p in $(vx port list --machine {machine} --json | jq -r '.ports[].id'); do vx port release $p; done; vx machine stop {machine} --force --wait; vx machine remove {machine} --disks all")
        time.sleep(2)  # virtax gives the memory back a moment later, and a small host has no room for the next machine before


def patient(kernel=None, seconds=15):
    """Asks as a new client until somebody answers, on another kernel than this one if one is named. Returns the answer, or why not."""
    for _ in range(seconds * 5):
        answer = sh(f"ip netns exec outside python3 {here}/ask.py 192.0.2.1", check=False)
        if len(answer.split()) == 6 and answer.split()[4] != kernel:
            return answer
        time.sleep(0.2)
    return f"nobody: {answer}"


class Asker:
    """One connection to test/ledger.py. Says how often that was asked on it, how often in all, and which program it is. With
    probes, it makes sure every second that the other side is there, as Docker's proxy does every 15 seconds."""

    def __init__(self, address="192.0.2.1", outside=False, probes=False):
        # From outside this host it is a process of its own, because the network namespace is another one.
        code = ("import socket, sys\nhost, _, port = sys.argv[1].partition(':'); s = socket.create_connection((host, int(port or 7000)), 10); s.settimeout(30); f = s.makefile('r'); s.sendall(b'ask\\n'); print('open', flush=True)\n"
                f"for option in {[(1, 9, 1), (6, 4, 1), (6, 5, 1), (6, 6, 100)] if probes else []}: s.setsockopt(*option)\n"
                "for line in sys.stdin:\n  try:\n    if line == 'hear\\n': s.settimeout(3)\n    else: s.sendall(line.encode())\n    print(f.readline().strip() or 'closed', flush=True)\n  except OSError as e:\n    print('broken', e, flush=True)\n")
        self.p = subprocess.Popen([*(["ip", "netns", "exec", "outside"] if outside else []), "python3", "-u", "-c", code, address],
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
        self.open = self.p.stdout.readline().strip() == "open"

    def ask(self, n=1):
        try:
            self.p.stdin.write(f"{n}\n")
            self.p.stdin.flush()
        except OSError:
            return {"error": "not open"}
        f = self.p.stdout.readline().split()
        return {"here": int(f[1]), "total": int(f[2]), "secret": f[3], "kernel": f[4]} if len(f) == 6 else {"error": " ".join(f)}

    def hear(self):
        """What it hears within 3 seconds without having asked."""
        return self.ask("hear")


class World:
    """One container, and clients outside this host that reach it through its published port."""

    def __init__(self, options="", workers=6):
        sh(f"docker rm -f ledger", check=False)
        outside()
        sh(f"docker run -d --name ledger --restart unless-stopped -p 7000:7000 {options} -v {here}/ledger.py:/ledger.py:ro python:3.13-alpine python -u /ledger.py")
        for _ in range(100):
            if "7000" in sh(f"nsenter -t $(docker inspect -f '{{{{.State.Pid}}}}' ledger) -n ss -ltn"):
                break
            time.sleep(0.1)
        self.clients = subprocess.Popen(["ip", "netns", "exec", "outside", "python3", "-u", f"{here}/clients.py", "192.0.2.1", str(workers)],
                                        stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        time.sleep(0.5)
        self.say("mark")

    def say(self, word):
        self.clients.stdin.write(word + "\n")
        self.clients.stdin.flush()
        return json.loads(self.clients.stdout.readline())

    def end(self, others=0):
        last = self.say(f"end {others}")
        self.clients.kill()
        return last
