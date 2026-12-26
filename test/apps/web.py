# The middle of a small stack: counts in the store, which it finds by name, for clients that find it by name.
import json, os, secrets, socket
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

life, kept = secrets.token_hex(4), "/kept"  # one life: from the start of this process to its end


def count():
    with socket.create_connection(("store", 6379), 3) as s:
        s.sendall(b"INCR visits\r\n")
        return int(s.makefile().readline()[1:])


def find(name):
    try:
        return socket.gethostbyname(name)
    except OSError as e:
        return f"error {e.errno}"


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
        if what == "kept":
            answer["kept"] = open(kept).read().split() if os.path.exists(kept) else []
        raw = json.dumps(answer).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def log_message(self, *_):
        pass


ThreadingHTTPServer(("", 80), Web).serve_forever()
