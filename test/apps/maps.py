# Writes files through mappings that are gone soon after, each file twice. The second write changes no time stamp, so a file
# that was copied between the two looks unchanged, and only the mapping can tell. The two large files, one before and one after
# them in the order of names, make a pass take longer than a mapping lives. Answers as shared.py does: writes, files that are not as written last, a secret.
import mmap, os, random, secrets, socket, struct, threading, time

FILES, secret = 128, secrets.token_hex(4)
wrote = [0] * FILES
for large in ("/srv/a", "/srv/z"):
    with open(large, "wb") as f:
        for _ in range(150):
            f.write(os.urandom(1 << 20))


def scribble(i):
    with open(f"/srv/file{i}", "w+b") as f:
        f.truncate(4096)
        time.sleep(random.uniform(0, 30))
        while True:
            m = mmap.mmap(f.fileno(), 4096)
            for wait in (2.5, 0.05):
                m[:8] = struct.pack("<Q", wrote[i] + 1)
                wrote[i] += 1
                time.sleep(wait)
            m.close()
            time.sleep(random.uniform(15, 45))


def stale():
    return sum(struct.unpack("<Q", open(f"/srv/file{i}", "rb").read(8))[0] < before for i, before in enumerate(list(wrote)) if before)


for i in range(FILES):
    threading.Thread(target=scribble, args=(i,), daemon=True).start()
server, n = socket.create_server(("", 5400)), 0
while True:
    c, _ = server.accept()
    for asked in c.makefile("rb"):
        n += 1
        if asked == b"spoil\n":
            wrote[next(i for i in range(FILES) if wrote[i])] += 1
        c.sendall(f"{n} {stale()} {secret}\n".encode())
