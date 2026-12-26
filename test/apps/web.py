# The middle of a small stack: counts in the store, which it finds by name, for clients that find it by name.
import json, os, secrets, socket, struct, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

life, kept = secrets.token_hex(4), "/kept"  # one life: from the start of this process to its end


def count():
    with socket.create_connection(("store", 6379), 3) as s:
        # Closed at once, or each would keep its port for a minute, and after 28,000 of them there is none left.
        s.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
        s.sendall(b"INCR visits\r\n")
        return int(s.makefile().readline()[1:])


def find(name):
    try:
        return socket.gethostbyname(name)
    except OSError as e:
        return f"error {e.errno}"


lookups, lock = {"lookups": 0, "failed": 0, "longest_ms": 0}, threading.Lock()


def look():
    """Asks for the store's address without end. So whenever this process is stopped, some answers are on their way to it."""
    while True:
        began = time.monotonic()
        found = find("store")
        with lock:
            lookups["lookups"] += 1
            lookups["failed"] += found.startswith("error")
            lookups["longest_ms"] = max(lookups["longest_ms"], round((time.monotonic() - began) * 1000))
        time.sleep(0.002)


class Web(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"  # so that a connection can be kept
    disable_nagle_algorithm = True

    def do_GET(self):
        what, _, arg = self.path[1:].partition("/")
        if what == "end":
            os._exit(int(arg))
        if what == "keep":
            with open(kept, "a") as f:
                f.write(arg + "\n")
                f.flush()
                os.fsync(f.fileno())
        answer = {"life": life, "kernel": os.uname().release}
        if what == "count":
            answer["count"] = count()
        if what == "find":
            answer["found"] = find(arg)
        if what == "lookups":
            with lock:
                answer |= lookups
                lookups.update(lookups=0, failed=0, longest_ms=0)
        if what == "kept":
            answer["kept"] = open(kept).read().split() if os.path.exists(kept) else []
        raw = json.dumps(answer).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def log_message(self, *_):
        pass


for _ in range(6):
    threading.Thread(target=look, daemon=True).start()
ThreadingHTTPServer(("", 80), Web).serve_forever()
