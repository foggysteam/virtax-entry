# Load on real programs, each through its own protocol and without a client library, so that nothing reconnects behind the
# test's back. Every connection is opened once. Starts on its own, reads "mark" and "end" like test/clients.py, and judges.
#   load.py postgres|redis|chat|echo|shared|maps|quick HOST
import base64, json, os, random, socket, struct, sys, threading, time

kind, host = sys.argv[1], sys.argv[2]
lock, wrong, stop = threading.Lock(), [], False
done, longest, final = {}, {}, []


def bad(text):
    with lock:
        if len(wrong) < 20:
            wrong.append(f"{time.time():.3f} {text}")


def did(what, waited):
    with lock:
        done[what] = done.get(what, 0) + 1
        longest[what] = max(longest.get(what, 0), waited)


def thread(name, body, *args):
    def run():
        try:
            body(*args)
        except Exception as e:
            bad(f"{name}: {type(e).__name__} {e}")
    t = threading.Thread(target=run, daemon=True, name=name)
    t.start()
    return t


def connect(port):
    s = socket.create_connection((host, port), 15)
    s.settimeout(120)
    s.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
    return s, s.makefile("rb")


class Postgres:
    """One session, by the simple query protocol. The server trusts everybody: it is a test's own."""

    def __init__(self):
        self.s, self.f = connect(5432)
        body = struct.pack(">I", 196608) + b"user\0postgres\0database\0postgres\0\0"
        self.s.sendall(struct.pack(">I", len(body) + 4) + body)
        self.rows()

    def rows(self):
        rows, error = [], None
        while True:
            head = self.f.read(5)
            if len(head) < 5:
                raise ConnectionError("the server closed the session")
            t, size = head[:1], struct.unpack(">I", head[1:])[0] - 4
            body = self.f.read(size)
            if t == b"D":
                n, at, row = struct.unpack(">H", body[:2])[0], 2, []
                for _ in range(n):
                    width = struct.unpack(">i", body[at:at + 4])[0]
                    at += 4
                    row.append(None if width < 0 else body[at:at + width].decode())
                    at += max(width, 0)
                rows.append(row)
            elif t == b"E":
                error = body.replace(b"\0", b" ").decode()
            elif t == b"Z":
                if error:
                    raise RuntimeError(error)
                return rows

    def __call__(self, sql):
        q = sql.encode() + b"\0"
        self.s.sendall(b"Q" + struct.pack(">I", len(q) + 4) + q)
        return self.rows()


ACCOUNTS, transfers = 200, []


def pg_transfer(number):
    db, mine = Postgres(), 0
    backend = db("select pg_backend_pid()")
    while not stop:
        a, b = random.sample(range(1, ACCOUNTS + 1), 2)
        began = time.monotonic()
        # In id order, so that two sessions never wait for each other.
        db("begin")
        for who, by in sorted([(a, -7), (b, 7)]):
            db(f"update account set balance = balance + {by} where id = {who}")
        db(f"insert into history(session, n) values ({number}, {mine + 1})")
        db("commit")
        mine += 1
        did("transactions", time.monotonic() - began)
    if db("select pg_backend_pid()") != backend:
        bad("a session changed its server process")
    transfers.append(mine)


def pg_open():
    # One transaction from before the move to after it, with a temporary table, a cursor and a lock that others must still see.
    db = Postgres()
    db("begin; create temp table mine(n int); select pg_advisory_lock(42); declare c cursor for select generate_series(1, 1000000)")
    first, n = db("select pg_backend_pid(), txid_current(), pg_postmaster_start_time()"), 0
    while not stop:
        n += 1
        began = time.monotonic()
        db(f"insert into mine values ({n})")
        if (got := db("fetch 1 from c")) != [[str(n)]]:
            bad(f"the cursor gave {got}, not {n}")
        did("statements in one open transaction", time.monotonic() - began)
        time.sleep(0.02)
    if db("select pg_backend_pid(), txid_current(), pg_postmaster_start_time()") != first or db("select count(*) from mine") != [[str(n)]]:
        bad("the open transaction is not the one that was begun")
    if Postgres()("select pg_try_advisory_lock(42)") != [["f"]]:
        bad("the lock was lost")
    db("commit")


def postgres():
    db = Postgres()
    db(f"create table account(id int primary key, balance int); insert into account select g, 1000 from generate_series(1, {ACCOUNTS}) g;"
       "create table history(session int, n int, primary key (session, n))")
    everyone = [thread(f"session {i}", pg_transfer, i) for i in range(6)] + [thread("open transaction", pg_open)]

    def check():
        for t in everyone:
            t.join(60)
        total, count = db("select (select sum(balance) from account), (select count(*) from history)")[0]
        if int(total) != ACCOUNTS * 1000:
            bad(f"the accounts hold {total}, not {ACCOUNTS * 1000}")
        if int(count) != sum(transfers):
            bad(f"{sum(transfers)} transactions were committed, and {count} are there")
        db("create extension if not exists amcheck")
        db("select bt_index_check(indexrelid, true) from pg_index i join pg_class c on c.oid = indexrelid where relname in ('account_pkey', 'history_pkey')")
        db("checkpoint")
    final.append(check)


def redis_reply(f):
    line = f.readline()
    if not line:
        raise ConnectionError("the server closed the connection")
    t, rest = line[:1], line[1:].strip()
    if t == b"$":
        return None if rest == b"-1" else f.read(int(rest) + 2)[:-2]
    if t == b"*":
        return [redis_reply(f) for _ in range(int(rest))]
    if t == b"-":
        raise RuntimeError(rest.decode())
    return int(rest) if t == b":" else rest


def command(*words):
    return b"*%d\r\n" % len(words) + b"".join(b"$%d\r\n%s\r\n" % (len(w), w) for w in (str(w).encode() for w in words))


def redis():
    counts = {}

    def count(number):
        s, f = connect(6379)
        n = 0
        while not stop:
            began = time.monotonic()
            s.sendall(b"".join(command("incr", f"count:{number}") for _ in range(20)))
            for _ in range(20):
                n += 1
                if (got := redis_reply(f)) != n:
                    bad(f"counter {number}: {got}, not {n}")
                    n = got
            did("pipelines of 20", time.monotonic() - began)
            time.sleep(0.005)
        counts[number] = n

    def block(number):
        # Two clients that hand a token back and forth through blocking pops. Lost or doubled, it stops or multiplies.
        s, f = connect(6379)
        if number == 0:
            s.sendall(command("rpush", "to:1", 0))
            redis_reply(f)
        while not stop:
            began = time.monotonic()
            s.sendall(command("blpop", f"to:{number}", 0))
            token = int(redis_reply(f)[1])
            if token % 2 == number:
                bad(f"the token {token} came to {number}")
            s.sendall(command("rpush", f"to:{1 - number}", token + 1))
            if redis_reply(f) != 1:
                bad("there are two tokens")
            did("blocking pops", time.monotonic() - began)

    def listen():
        s, f = connect(6379)
        s.sendall(command("subscribe", "news"))
        redis_reply(f)
        n, before = 0, time.monotonic()
        while not stop:
            n += 1
            if (got := int(redis_reply(f)[2])) != n:
                bad(f"message {got} came, not {n}")
                n = got
            did("messages to a subscriber", time.monotonic() - before)
            before = time.monotonic()

    def publish():
        s, f = connect(6379)
        for n in range(1, 1 << 30):
            if stop:
                return
            s.sendall(command("publish", "news", n))
            if redis_reply(f) != 1:
                bad("the subscriber is gone")
            time.sleep(0.01)

    s, f = connect(6379)
    s.sendall(command("set", "short", "x", "px", 4000))
    redis_reply(f)
    soon = time.monotonic() + 4
    s.sendall(command("info", "server"))
    run_id = redis_reply(f).split(b"run_id:")[1][:40]
    counters = [thread(f"counter {i}", count, i) for i in range(4)]
    for i in (0, 1):
        thread(f"token {i}", block, i)
    thread("subscriber", listen)
    time.sleep(0.2)
    thread("publisher", publish)

    def check():
        for t in counters:
            t.join(60)
        for number, n in counts.items():
            s.sendall(command("get", f"count:{number}"))
            if int(redis_reply(f)) != n:
                bad(f"counter {number} is not {n}")
        s.sendall(command("info", "server"))
        if redis_reply(f).split(b"run_id:")[1][:40] != run_id:
            bad("this is another Redis")
        s.sendall(command("get", "short"))
        if (redis_reply(f) is None) != (time.monotonic() > soon):
            bad("a key lived too long or not long enough")
    final.append(check)


def chat():
    secrets, kernels = set(), {}

    def talk(number):
        s, f = connect(8080)
        s.sendall(b"GET / HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + base64.b64encode(os.urandom(16)) + b"\r\n\r\n")
        while f.readline() not in (b"\r\n", b""):
            pass
        n = ticks = 0
        asked = last = time.monotonic()
        while not stop:
            if asked is not None and n == 0 or asked is None:
                n += 1
                text, mask = f"{number}:{n}".encode(), os.urandom(4)
                s.sendall(bytes([0x81, 0x80 | len(text)]) + mask + bytes(b ^ mask[i & 3] for i, b in enumerate(text)))
                asked = time.monotonic()
            head = f.read(2)
            if len(head) < 2:
                raise ConnectionError("the server closed the WebSocket")
            size = head[1] if head[1] < 126 else struct.unpack(">H", f.read(2))[0]
            m = json.loads(f.read(size))
            now = time.monotonic()
            secrets.add(m["secret"])
            kernels[m["kernel"]] = kernels.get(m["kernel"], 0) + 1
            if "tick" in m:
                ticks += 1
                if m["tick"] != ticks:
                    bad(f"tick {m['tick']} came, not {ticks}")
                    ticks = m["tick"]
                did("ticks of a server's timer", now - last)
                last = now
            else:
                if m["echo"] != f"{number}:{n}" or m["said"] != n:
                    bad(f"said {n}, heard {m}")
                did("messages there and back", now - asked)
                asked = None

    for i in range(12):
        thread(f"socket {i}", talk, i)

    def check():
        if len(secrets) != 1:
            bad(f"{len(secrets)} programs answered")
    final.append(check)


def echo():
    # UDP may lose datagrams, and nothing here sends one again. So a single one that is lost or doubled is seen.
    asked, answers, secrets = {}, {}, set()

    def talk(number):
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.connect((host, 5300))
        thread(f"listener {number}", listen, s)
        n = 0
        while not stop:
            n += 1
            asked[f"{number}:{n}"] = time.monotonic()
            s.send(f"{number}:{n}".encode())
            time.sleep(0.02)

    def listen(s):
        while True:
            what, n, secret = s.recv(1000).decode().split()
            secrets.add(secret)
            answers.setdefault(what, []).append(int(n))
            did("datagrams there and back", time.monotonic() - asked[what])

    for i in range(4):
        thread(f"asker {i}", talk, i)

    def check():
        time.sleep(1)
        if lost := [what for what in asked if what not in answers]:
            bad(f"{len(lost)} of {len(asked)} datagrams were not answered, such as {lost[:5]}")
        if twice := [what for what, all in answers.items() if len(all) > 1]:
            bad(f"{len(twice)} datagrams were answered twice, such as {twice[:5]}")
        if len(secrets) != 1:
            bad(f"{len(secrets)} programs answered")
    final.append(check)


def shared(places="32768 shared pages", asked="writes by processes that ended"):
    s, f = connect(5400)
    before, secrets = [0], set()

    def ask(word):
        began = time.monotonic()
        s.sendall(word + b"\n")
        writes, pages, secret = f.readline().split()
        secrets.add(secret)
        if int(writes) <= before[0]:
            bad(f"{writes} writes, after {before[0]}")
        before[0] = int(writes)
        did("looks at " + places, time.monotonic() - began)
        return int(pages)

    def look():
        while not stop:
            if pages := ask(b"look"):
                bad(f"{pages} of {places} are not as they were written")
            time.sleep(1)
    looking = thread("looking", look)

    def check():
        looking.join(60)
        done[asked] = before[0]
        if len(secrets) != 1:
            bad(f"{len(secrets)} programs answered")
        if (pages := ask(b"spoil")) != 1:
            bad(f"one was spoiled on purpose, and {pages} were found")
    final.append(check)


{"postgres": postgres, "redis": redis, "chat": chat, "echo": echo, "shared": shared,
 "maps": lambda: shared("128 files", "answers"), "quick": lambda: shared("128 files", "answers")}[kind]()
for word in sys.stdin:
    if word.strip() == "mark":
        with lock:
            longest.clear()
    if word.strip() == "end":
        stop = True
        time.sleep(0.3)
        for check in final:
            try:
                check()
            except Exception as e:
                bad(f"the last check: {type(e).__name__} {e}")
    with lock:
        print(json.dumps({"done": done, "longest_ms": {k: round(1000 * v) for k, v in longest.items()}, "wrong": wrong}), flush=True)
