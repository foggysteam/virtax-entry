# A program that reads and writes past the page cache and does not wait for it, as MySQL, MariaDB and nginx can (Linux native AIO with
# O_DIRECT). When such a container is stopped, its requests go on: the disk writes into its files and into its memory. The program here
# knows what has to be in each block and in each page, and says what is not. Its disk is held back, so that dozens of requests are
# under way at any moment, and the machine has to hold back its own disk as much. Runs as root on the old host.
#   direct.py [--times N] [--rate IOPS] [--layer] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, ctypes, errno, json, mmap, os, random, socket, struct, subprocess, sys, threading, time

PAGE, FRAMES, STAGE, DEPTH = 4096, 4096, 128, 64
FILES = {"/data/large": 64 << 20, "/data/small": 8 << 20}  # transplant follows what is written to the first, and compares the second


def serve():
    libc = ctypes.CDLL(None, use_errno=True)

    def call(number, *args):
        r = libc.syscall(ctypes.c_long(number), *args)
        if r < 0 and ctypes.get_errno() != errno.EINTR:  # which every stop of a process does to one that waits
            raise OSError(ctypes.get_errno(), f"system call {number}")
        return max(r, 0)

    content = lambda block, version: struct.pack("<II", block, version) * (PAGE // 8)
    fds, blocks = [], []
    os.makedirs("/data", exist_ok=True)
    for path, size in FILES.items():
        with open(path, "wb") as f:
            for i in range(size // PAGE):
                f.write(content(len(blocks) + i, 1))
            os.fsync(f.fileno())
        fds.append(os.open(path, os.O_RDWR | os.O_DIRECT))
        blocks += [(fds[-1], i * PAGE) for i in range(size // PAGE)]
    version, busy = [1] * len(blocks), set()
    arena = mmap.mmap(-1, (FRAMES + STAGE) * PAGE)
    arena.write(bytes(len(arena)))
    start = ctypes.addressof(ctypes.c_char.from_buffer(arena))
    page = lambda i: arena[i * PAGE:(i + 1) * PAGE]
    holds, free, wrong, under_way, count, done = {}, list(range(FRAMES, FRAMES + STAGE)), [], {}, 0, 0
    ring = ctypes.c_ulong(0)
    call(206, DEPTH * 2, ctypes.byref(ring))
    events, pause, checked = ctypes.create_string_buffer(32 * DEPTH), struct.pack("<qq", 0, 50_000_000), {}
    stop, still = threading.Event(), threading.Event()

    def ask_for(op, fd, buffer=0, size=0, offset=0, flags=0):
        nonlocal count
        count += 1
        iocb = ctypes.create_string_buffer(struct.pack("<QIIHhIQQqQII", count, 0, flags, op, 0, fd, buffer, size, offset, 0, 0, 0))
        call(209, ring, ctypes.c_long(1), ctypes.byref(ctypes.pointer(iocb)))

    def submit():
        if random.random() < 0.05:  # all that was written is to be on the disk (IOCB_CMD_FSYNC, IOCB_CMD_FDSYNC)
            ask_for(random.choice((2, 3)), random.choice(fds))
            under_way[count] = (None, None, None, time.monotonic())
            return
        block = random.randrange(len(blocks))
        if block in busy:
            return
        write = random.random() < 0.5
        if write:
            at = free.pop()
            arena[at * PAGE:(at + 1) * PAGE] = content(block, version[block] + 1)
        else:  # into a page that the processor does not touch before the disk has filled it
            at = random.randrange(FRAMES)
            if holds.get(at, 0) is None:
                return
            holds[at] = None
        fd, offset = blocks[block]
        closed = random.random() < 0.1  # the file is closed again at once, and the request goes on
        if closed:
            fd = os.open(f"/proc/self/fd/{fd}", os.O_RDWR | os.O_DIRECT)
        ask_for(1 if write else 0, fd, start + at * PAGE, PAGE, offset, 2 if write and random.random() < 0.1 else 0)  # RWF_DSYNC
        if closed:
            os.close(fd)
        busy.add(block)
        under_way[count] = (write, block, at, time.monotonic())

    def finish():
        nonlocal done
        for i in range(call(208, ring, ctypes.c_long(1), ctypes.c_long(DEPTH), events, pause)):
            which, _, result, _ = struct.unpack_from("<QQqq", events, i * 32)
            write, block, at, _ = under_way.pop(which)
            done += 1
            if block is None:
                if result != 0:
                    wrong.append(f"request {which}, to have all on the disk, ended with {result}")
                continue
            busy.remove(block)
            if result != PAGE:
                wrong.append(f"request {which} for block {block} ended with {result}")
            if write:
                version[block] += 1
                free.append(at)
            else:
                holds[at] = (block, version[block])
                look(at, "just read")

    def look(at, when):
        if holds.get(at) and page(at) != content(*holds[at]):
            wrong.append(f"page {at} in memory, {when}, holds {struct.unpack('<II', page(at)[:8])} and not {holds[at]}")
            holds.pop(at)

    def limits():
        of = {}
        for name in ("io.max", "cpu.max", "memory.max", "cpuset.cpus.effective"):
            with open("/sys/fs/cgroup/" + name) as f:
                of[name] = f.read().strip()
        return of

    def answer():
        listening = socket.create_server(("", 7100))
        while True:
            c, _ = listening.accept()
            for line in c.makefile():
                if line == "check\n":  # let all of it end, and look at each page and each block
                    checked.clear()
                    stop.set()
                    still.wait(60)
                old = max((time.monotonic() - x[3] for x in list(under_way.values())), default=0)
                c.sendall(json.dumps({"done": done, "under way": len(under_way), "the oldest since": round(old, 1), "wrong": len(wrong), "such as": wrong[:4], "kernel": os.uname().release, "limits": limits(), **checked}).encode() + b"\n")
                if line == "check\n":
                    still.clear()
                    stop.clear()

    threading.Thread(target=answer, daemon=True).start()
    while True:
        if stop.is_set() and not still.is_set():
            end = time.monotonic() + 30
            while under_way and time.monotonic() < end:
                finish()
            for at in range(FRAMES):
                look(at, "read some time ago")
            for first in range(0, 0 if busy else len(blocks), STAGE):  # many at once, because its disk is slow
                fd, offset = blocks[first]
                os.preadv(fd, [memoryview(arena)[FRAMES * PAGE:]], offset)
                for i in range(STAGE):
                    if page(FRAMES + i) != content(first + i, version[first + i]):
                        wrong.append(f"block {first + i} on the disk holds {struct.unpack('<II', page(FRAMES + i)[:8])} and not {(first + i, version[first + i])}")
            checked.update({"pages": sum(1 for x in holds.values() if x), "blocks": 0 if busy else len(blocks)})
            still.set()
        if stop.is_set():
            time.sleep(0.01)
            continue
        while len(under_way) < DEPTH:
            submit()
        finish()
        for at in random.sample(range(FRAMES), 8):
            look(at, "read some time ago")


def ask(what="state"):
    with socket.create_connection(("127.0.0.1", 7100), 100) as c:
        c.sendall(what.encode() + b"\n")
        return json.loads(c.makefile().readline())


def test():
    from moves import drop, sh

    here = os.path.dirname(os.path.abspath(__file__))
    p = argparse.ArgumentParser()
    p.add_argument("--times", type=int, default=3)
    p.add_argument("--rate", type=int, default=400, help="reads and writes that its disk does in a second")
    p.add_argument("--layer", action="store_true", help="its files are in the container's own layer, and not in a volume")
    p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
    p.add_argument("flags", nargs="*")
    a = p.parse_args()
    left = lambda: sh("grep transplant /sys/kernel/tracing/kprobe_events; ls -d /sys/kernel/tracing/instances/transplant_*", check=False)
    disk = sh("lsblk -nso NAME,TYPE $(findmnt -no SOURCE -T /var/lib/docker) -r | awk '$2 == \"disk\" {print \"/dev/\" $1; exit}'")
    failed = 0
    for n in range(a.times):
        sh("docker rm -fv direct; docker volume rm direct", check=False)
        sh(f"docker run -d --name direct -p 7100:7100 {'' if a.layer else '-v direct:/data'} -v {here}/direct.py:/direct.py:ro --device-read-iops {disk}:{a.rate} --device-write-iops {disk}:{a.rate} --cpus 1.5 --cpuset-cpus 1-{os.cpu_count() - 1} --memory 400m python:3.13-alpine python3 -u /direct.py serve")
        for _ in range(240 + 2 * sum(FILES.values()) // PAGE // a.rate):  # some disks write its files block by block
            time.sleep(0.5)
            try:
                if (before := ask())["done"] > 5 * a.rate:
                    break
            except (OSError, ValueError):
                pass
        else:
            raise SystemExit(f"it does not run: {sh('docker logs direct 2>&1', check=False)}")
        r = subprocess.run([a.transplant, "move", "direct", "--json", *a.flags], capture_output=True, text=True)
        try:
            time.sleep(1)
            first, since = ask()["done"], time.monotonic()
            time.sleep(4)
            fast = (ask()["done"] - first) / (time.monotonic() - since)
            now = ask("check")
        except (OSError, ValueError) as e:
            now = {"error": repr(e), "said": sh("docker logs direct 2>&1", check=False)[-600:]}
        rehearsed = "--rehearse" in a.flags
        good = r.returncode == 0 and now.get("wrong") == 0 and now.get("under way") == 0 and now.get("blocks") and now["done"] > before["done"] and (now["kernel"] == before["kernel"]) == rehearsed
        if good:
            was, limits = before.pop("limits"), now.pop("limits")
            same = [was[x].split(" ", 1)[-1] == limits[x].split(" ", 1)[-1] for x in ("io.max", "cpu.max", "memory.max")]
            good = all(same) and 0 < fast < 2.6 * a.rate  # as many reads and as many writes, and the clock is not exact
            now["limits"] = f"{was} before, {limits} now, and {fast:.0f} requests a second"
        if left():
            good, now["left in the kernel"] = False, left()
        failed += not good
        m = json.loads(r.stdout) if r.returncode == 0 else {}
        print(f"{'ok   ' if good else 'FAIL '} move {n + 1}: {before['under way']} requests under way before it, the oldest for {before['the oldest since']} s; stood still for {m.get('held_ms', 0):.0f} ms, stops before of "
              f"{[round(x['frozen_ms']) for x in m.get('rounds', [])]} ms; {now}{r.stderr[-1500:] if r.returncode or not good else ''}", flush=True)
        if m.get("machine") and not rehearsed:
            sh(f"{a.transplant} forget direct --yes")
            drop(m["machine"])
    sh("docker rm -fv direct; docker volume rm direct", check=False)
    print(json.dumps({"failed": failed}))
    sys.exit(1 if failed else 0)


serve() if sys.argv[1:] == ["serve"] else test()
