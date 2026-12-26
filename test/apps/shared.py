# A service whose data is in memory that processes share, of the four kinds there are. A process of its own does each write
# and ends, so that none of those left has a trace of it. Now and then it gives some of the memory back. When asked, the service looks at every page, and answers how many
# writes there were, how many pages are not as they were written last, and a secret that only this process knows.
import ctypes, fcntl, mmap, os, random, secrets, select, socket, struct

PAGE, PAGES, HOT = 4096, 8192, 256
libc = ctypes.CDLL(None)
libc.shmat.restype, libc.shmat.argtypes = ctypes.c_void_p, [ctypes.c_int, ctypes.c_void_p, ctypes.c_int]
libc.madvise.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]
memfd, sealed = os.memfd_create("shared"), os.memfd_create("sealed", os.MFD_ALLOW_SEALING)
os.ftruncate(memfd, PAGE * PAGES)
os.ftruncate(sealed, PAGE * PAGES)
SEALS = fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_GROW
fcntl.fcntl(sealed, fcntl.F_ADD_SEALS, SEALS)
shmget = libc.shmat(libc.shmget(0, ctypes.c_size_t(PAGE * PAGES), 0o1600), None, 0)
kinds = [memoryview(mmap.mmap(-1, PAGE * PAGES)), memoryview(mmap.mmap(memfd, PAGE * PAGES)),
         memoryview((ctypes.c_char * (PAGE * PAGES)).from_address(shmget)).cast("B"), memoryview(mmap.mmap(sealed, PAGE * PAGES))]
written, n, secret = [[0] * PAGES for _ in kinds], 0, secrets.token_hex(4)


def content(kind, page):
    return struct.pack("<QQ", kind << 32 | page, written[kind][page]) * (PAGE // 16) if written[kind][page] else bytes(PAGE)


def write(places):
    global n
    n += 1
    for kind, page in places:
        written[kind][page] = n
    if not (child := os.fork()):
        for kind, page in places:
            kinds[kind][page * PAGE:(page + 1) * PAGE] = content(kind, page)
        os._exit(0)
    os.waitpid(child, 0)


def give_back(kind, page):
    global n
    n += 1
    if libc.madvise(ctypes.addressof(ctypes.c_char.from_buffer(kinds[kind], page * PAGE)), 8 * PAGE, mmap.MADV_REMOVE):
        raise OSError("madvise")
    written[kind][page:page + 8] = [0] * 8


write([(kind, page) for kind in range(len(kinds)) for page in range(PAGES * 3 // 4)])  # the rest stays empty for now
server = socket.create_server(("", 5400))
clients = {server: None}
while True:
    if random.random() < 0.3:
        give_back(random.randrange(len(kinds)), random.randrange(PAGES // 8) * 8)
    write([(random.randrange(len(kinds)), random.randrange(HOT if random.random() < 0.9 else PAGES)) for _ in range(20)])
    for s in select.select(list(clients), [], [], 0.005)[0]:
        if s is server:
            c = s.accept()[0]
            clients[c] = c.makefile("rb")
            continue
        asked = clients[s].readline()
        if not asked:
            del clients[s]
            continue
        if asked == b"spoil\n":
            kinds[random.randrange(len(kinds))][random.randrange(PAGE * PAGES)] ^= 1
        bad = sum(bytes(kinds[k][p * PAGE:(p + 1) * PAGE]) != content(k, p) for k in range(len(kinds)) for p in range(PAGES)) + (fcntl.fcntl(sealed, fcntl.F_GET_SEALS) != SEALS)
        s.sendall(f"{n} {bad} {secret}\n".encode())
