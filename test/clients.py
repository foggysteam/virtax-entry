# Load on test/ledger.py, and the judge of it. Connections are opened once and never again, so one that breaks is seen.
# Prints a line of JSON for each line it reads from its standard input. "mark" starts the measurement of the longest wait anew.
# "slept" says that the machine has just woken up. "end 4" ends it, and says that somebody else asked 4 times.
import json, socket, sys, threading, time

host, workers = sys.argv[1], int(sys.argv[2])
lock = threading.Lock()
wrong, kernels, secrets, clock = [], {}, set(), []
asked = answered = pushed = opened = 0
longest = slowest = 0.0
busy = {}
stop = False


def bad(text):
    with lock:
        if len(wrong) < 20:
            wrong.append(f"{time.time():.3f} {text}")


def saw(kernel, secret, monotonic, waited):
    global longest
    now = time.monotonic()
    with lock:
        secrets.add(secret)
        kernels[kernel] = kernels.get(kernel, 0) + 1
        saw.last = kernel
        longest, saw.ever = max(longest, waited), max(saw.ever, waited)
        offset = float(monotonic) - now
        if not clock:
            clock.append(offset)
        elif not -1.5 - saw.ever < offset - clock[0] < 1.5 + waited:  # it stands still while the program does
            wrong.append(f"the program's clock jumped by {offset - clock[0]:.2f} s") if len(wrong) < 20 else None


saw.ever = 0


def ask(number):
    global asked, answered
    name = f"connection {number}"
    try:
        s = socket.create_connection((host, 7000), 10)
        s.settimeout(None)
        f = s.makefile("r")
        s.sendall(b"ask\n")
        n = 0
        while not stop:
            n += 1
            began = time.monotonic()
            with lock:
                asked += 1
                busy[number] = began
            s.sendall(f"{n}\n".encode())
            line = f.readline().split()
            waited = time.monotonic() - began
            with lock:
                busy.pop(number)
            if not line:
                return bad(f"{name} was closed after {n - 1} requests")
            if line[0] != str(n):
                bad(f"{name}: asked {n}, answered {line[0]}")
            if line[1] != str(n):
                bad(f"{name}: request {n} was counted as number {line[1]}")
            with lock:
                answered += 1
            saw(line[4], line[3], line[5], waited)
            time.sleep(0.01)
    except OSError as e:
        bad(f"{name} broke: {e}")


def listen():
    global pushed
    try:
        s = socket.create_connection((host, 7000), 10)
        s.settimeout(None)
        s.sendall(b"push\n")
        n, before = 0, time.monotonic()
        for text in s.makefile("r"):
            line, now = text.split(), time.monotonic()
            n += 1
            if line[0] != str(n):
                bad(f"the pushed stream went from {n - 1} to {line[0]}")
                n = int(line[0])
            pushed += 1
            saw(line[2], line[1], line[3], now - before)
            before = now
        bad("the pushed stream was closed")
    except OSError as e:
        bad(f"the pushed stream broke: {e}")


def knock():
    # New connections, one after the other, all the time that a move goes on. None may be refused or reset.
    global opened, slowest, asked, answered
    while not stop:
        began = time.monotonic()
        try:
            s = socket.create_connection((host, 7000), 20)
            with lock:
                asked += 1
            s.sendall(b"ask\n1\n")
            line = s.makefile("r").readline().split()
            if not line or line[:2] != ["1", "1"]:
                bad(f"a new connection was answered {line}")
            with lock:
                opened += 1
                answered += 1
                slowest = max(slowest, time.monotonic() - began)
            s.close()
        except OSError as e:
            bad(f"a new connection broke after {time.monotonic() - began:.3f} s: {e}")
        time.sleep(0.005)


for i in range(workers):
    threading.Thread(target=ask, args=(i,), daemon=True).start()
threading.Thread(target=listen, daemon=True).start()
knockers = [threading.Thread(target=knock, daemon=True) for _ in range(3)]
for t in knockers:
    t.start()
for command in sys.stdin:
    if command.strip() == "mark":
        with lock:
            longest = slowest = 0.0
            kernels.clear()
    if command.strip() == "slept":
        # The program's clock stands still while its machine sleeps, as on any computer. It is compared from here on.
        with lock:
            clock.clear()
            wrong[:] = [w for w in wrong if "clock jumped by -" not in w]
    if command.startswith("end"):
        # With nothing under way, the program's total has to be exactly what was asked here.
        stop = True
        for t in knockers:
            t.join(25)
        for _ in range(200):
            with lock:
                if not busy:
                    break
            time.sleep(0.05)
        s = socket.create_connection((host, 7000), 10)
        s.sendall(b"ask\n1\n")
        total = int(s.makefile("r").readline().split()[2])
        total -= 1 + int((command.split() + ["0"])[1])
        if total != asked or answered != asked:
            bad(f"asked {asked}, answered {answered}, and the program counted {total}")
    now = time.monotonic()
    with lock:
        waiting = max([now - t for t in busy.values()], default=0)
        print(json.dumps({"asked": asked, "answered": answered, "pushed": pushed, "opened": opened, "longest_new_ms": round(1000 * slowest), "longest_ms": round(1000 * max(longest, waiting)),
                          "waiting_ms": round(1000 * waiting), "last": getattr(saw, "last", None), "kernels": kernels, "secrets": len(secrets), "wrong": wrong}), flush=True)
