# The web part of the shop: four connections to the database that are opened once and kept, as every web framework does it.
import json, queue, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import psycopg, redis

cache, pool, seen, lock = redis.Redis("cache", socket_timeout=5), queue.Queue(), {"connects": 0, "broken": []}, threading.Lock()


def connect(limit):
    """A connection to the database, by its name. While that is not to be had, it is tried again."""
    end = time.monotonic() + limit
    while True:
        try:
            c = psycopg.connect("host=db user=postgres password=shop connect_timeout=3", autocommit=True)
            with lock:
                seen["connects"] += 1
            return c
        except psycopg.Error:
            if time.monotonic() > end:
                raise
            time.sleep(0.2)


def ask(*question):
    """One question to the database. If its connection turns out to be broken, it takes a new one, as frameworks do."""
    c = pool.get()
    try:
        try:
            return c.execute(*question).fetchone()
        except psycopg.OperationalError as e:
            with lock:
                seen["broken"].append(str(e)[:80])
            c = connect(20)
            return c.execute(*question).fetchone()
    finally:
        pool.put(c)


class Web(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    disable_nagle_algorithm = True

    def do_GET(self):
        try:
            if self.path.startswith("/buy/"):
                order, program = ask("INSERT INTO orders (what) VALUES (%s) RETURNING id, pg_backend_pid()", [self.path[5:]])
                said = {"order": order, "program": program, "sold": cache.incr("sold")}
            else:
                orders, last = ask("SELECT count(*), coalesce(max(id), 0) FROM orders")
                said = {"orders": orders, "last": last, "sold": int(cache.get("sold") or 0), **seen}
        except Exception as e:
            said = {"error": f"{type(e).__name__}: {e}"[:200]}
        body = json.dumps(said).encode()
        self.send_response(500 if "error" in said else 200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


for _ in range(4):
    pool.put(connect(1e9))
c = pool.get()
c.execute("CREATE TABLE IF NOT EXISTS orders (id bigserial PRIMARY KEY, what text, at timestamptz DEFAULT now())")
pool.put(c)
ThreadingHTTPServer(("", 80), Web).serve_forever()
