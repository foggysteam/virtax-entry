# Moves MySQL and MariaDB while they are busy. Both read and write past the page cache and do not wait for it (Linux native AIO with
# O_DIRECT), and their data here is four times as large as their memory for it, so the disk always has something to do. Six
# clients pay into it and two read large parts. After the move each payment that was confirmed has to be there, once, and each page
# of the tables has to be whole. Runs as root on the old host.
#   mysql.py [--times N] [--only NAME] [--rate IOPS] [--transplant PATH] -- FLAGS FOR transplant move
import argparse, json, os, random, subprocess, sys, threading, time

ROWS, WRITERS, LIBRARY = 200_000, 6, "/tmp/pymysql"


def connect():
    sys.path.insert(0, LIBRARY)
    import pymysql

    return pymysql.connect(host="192.0.2.1", port=3306, user="root", password="", database="mysql", autocommit=True, read_timeout=120, write_timeout=120)


def ask(c, sql, *args):
    with c.cursor() as cursor:
        cursor.execute(sql, args)
        return cursor.fetchall()


def load():
    for _ in range(300):
        try:
            c = connect()
            break
        except Exception as e:
            why = e
            time.sleep(0.5)
    else:
        raise SystemExit(f"no connection: {why}")
    ask(c, "create database shop")
    ask(c, "create table shop.big (id int primary key, n int not null, pad varchar(1000) not null, sum bigint not null) engine=innodb")
    ask(c, "create table shop.ledger (client int, seq int, primary key (client, seq)) engine=innodb")
    ask(c, "insert into shop.big values (1, 0, repeat(sha2(rand(), 256), 15), crc32(pad))")
    have = 1
    while have < ROWS:
        ask(c, "insert into shop.big select id + %s, 0, repeat(sha2(rand(), 256), 15), 0 from shop.big where id <= %s", have, ROWS - have)
        have = min(2 * have, ROWS)
    ask(c, "update shop.big set sum = crc32(pad)")
    stop, wrong, paid, read, longest = threading.Event(), [], [0] * WRITERS, [0, 0], [0.0]

    def works(what):
        def forever(*args):
            c = connect()
            while not stop.is_set():
                began = time.monotonic()
                try:
                    what(c, *args)
                except Exception as e:
                    wrong.append(f"{what.__name__} {args}: {e!r}")
                    return
                longest[0] = max(longest[0], time.monotonic() - began)

        return forever

    @works
    def pays(c, who):
        c.begin()
        for _ in range(4):  # each client has rows of its own, or they would wait for each other
            ask(c, "update shop.big set n = n + 1, pad = repeat(sha2(rand(), 256), 15), sum = crc32(pad) where id = %s", random.randrange(ROWS // WRITERS) * WRITERS + who + 1)
        ask(c, "insert into shop.ledger values (%s, %s)", who, paid[who] + 1)
        c.commit()
        paid[who] += 1

    @works
    def reads(c, who):
        first = random.randrange(ROWS - 8000) + 1
        count, bad = ask(c, "select count(*), sum(crc32(pad) <> sum) from shop.big where id between %s and %s", first, first + 7999)[0]
        read[who] += 1
        if (count, bad) != (8000, 0):
            wrong.append(f"of 8000 rows from {first} there are {count}, and {bad} are not what was written")

    threads = [threading.Thread(target=pays, args=[n]) for n in range(WRITERS)] + [threading.Thread(target=reads, args=[n]) for n in range(2)]
    for t in threads:
        t.start()
    for line in sys.stdin:
        if line == "end\n":
            stop.set()
            for t in threads:
                t.join()
            # On the connection that was there before the move.
            books = ask(c, "select client, count(*), max(seq) from shop.ledger group by client order by client")
            if [tuple(x) for x in books] != [(n, x, x) for n, x in enumerate(paid) if x]:
                wrong.append(f"confirmed were {paid}, and in the books are {books}")
            total, bad, count = ask(c, "select sum(n), sum(crc32(pad) <> sum), count(*) from shop.big")[0]
            if (total, bad, count) != (4 * sum(paid), 0, ROWS):
                wrong.append(f"{sum(paid)} payments of 4 rows, and the rows say {total}. {bad} of {count} rows are not what was written")
            for table in "big", "ledger":
                if (said := ask(c, f"check table shop.{table} extended"))[-1][-1] != "OK":
                    wrong.append(repr(said))
            up = int(ask(c, "show global status like 'Uptime'")[0][1])
            print(json.dumps({"paid": sum(paid), "read": sum(read), "longest": longest[0], "wrong": wrong[:6], "up": up, "is": ask(c, "select version()")[0][0]}), flush=True)
            return
        print(json.dumps({"paid": sum(paid), "read": sum(read), "longest": longest[0], "wrong": wrong[:6]}), flush=True)
        longest[0] = 0


def test():
    from moves import drop, outside, sh

    here = os.path.dirname(os.path.abspath(__file__))
    p = argparse.ArgumentParser()
    p.add_argument("--times", type=int, default=2)
    p.add_argument("--only", default="")
    p.add_argument("--rate", type=int, default=3000, help="reads and writes that its disk does in a second, or 0 for as many as it can")
    p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
    p.add_argument("flags", nargs="*")
    a = p.parse_args()
    sh(f"python3 -m pip install -q --root-user-action=ignore --target {LIBRARY} pymysql==1.1.1")
    disk = sh("lsblk -nso NAME,TYPE $(findmnt -no SOURCE -T /var/lib/docker) -r | awk '$2 == \"disk\" {print \"/dev/\" $1; exit}'")
    failed = 0
    for name, image, empty in ("mysql", "mysql:9", "MYSQL_ALLOW_EMPTY_PASSWORD"), ("mariadb", "mariadb:12", "MARIADB_ALLOW_EMPTY_ROOT_PASSWORD"):
        for n in range(a.times if a.only in ("", name) else 0):
            outside()
            sh(f"docker rm -fv {name}; docker volume rm {name}", check=False)
            sh(f"docker run -d --name {name} -p 3306:3306 -v {name}:/var/lib/mysql -e {empty}=1 {f'--device-read-iops {disk}:{a.rate} --device-write-iops {disk}:{a.rate}' if a.rate else ''} {image} --innodb-buffer-pool-size=64M --innodb-flush-method=O_DIRECT")
            client = subprocess.Popen(["ip", "netns", "exec", "outside", "python3", "-u", os.path.abspath(__file__), "load"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)

            def say(word):
                client.stdin.write(word + "\n")
                client.stdin.flush()
                return json.loads(client.stdout.readline())

            say("begin")
            time.sleep(5)
            before = say("mark")
            pid = sh(f"docker inspect -f '{{{{.State.Pid}}}}' {name}")
            rings, direct = int(sh(f"grep -c ' /.aio.' /proc/{pid}/maps", check=False)), sh(f"grep -l -E '^flags:.*[4567]....$' /proc/{pid}/fdinfo/* | wc -l")
            r = subprocess.run([a.transplant, "move", name, "--json", *a.flags], capture_output=True, text=True)
            during = say("mark")
            time.sleep(10)
            last = say("end")
            client.wait(60)
            m = json.loads(r.stdout) if r.returncode == 0 else {}
            good = r.returncode == 0 and not last["wrong"] and last["paid"] > during["paid"] and last["read"] > during["read"]
            failed += not good
            print(f"{'ok   ' if good else 'FAIL '} {name} {last['is']}, move {n + 1}: {rings} rings for requests that it does not wait for, {direct} files open past the page cache; {before['paid']} payments before the move, {during['paid'] - before['paid']} during it, "
                  f"{last['paid'] - during['paid']} after it; stood still for {m.get('held_ms', 0):.0f} ms, stops before of {[round(x['frozen_ms']) for x in m.get('rounds', [])]} ms; the slowest payment or read took {during['longest']:.2f} s, before the move {before['longest']:.2f} s; "
                  f"it runs for {last['up']} s; {last['wrong'] or 'every payment is there, and every page is whole'} {r.stderr[-1500:] if not good else ''}", flush=True)
            if m:
                print("      ", json.dumps({s["name"]: round(s["ms"]) for s in m["steps"]}), json.dumps(m["copy"]), "memory in rounds", [x["pages"] * 4 // 1024 for x in m["rounds"]], "MiB; files sent", [n >> 20 for n in m["files_bytes"]], "and read", [n >> 20 for n in m["files_read"]], "MiB", flush=True)
            if m.get("machine") and "--rehearse" not in a.flags:
                sh(f"{a.transplant} forget {name} --yes")
                drop(m["machine"])
        sh(f"docker rm -fv {name}; docker volume rm {name}", check=False)
    print(json.dumps({"failed": failed}))
    sys.exit(1 if failed else 0)


load() if sys.argv[1:] == ["load"] else test()
