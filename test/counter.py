# One process, one secret made in memory at start, one TCP connection. If the process restarts, the secret changes.
import os, secrets, socket, time
secret = secrets.token_hex(4)
s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(("0.0.0.0", 7000)); s.listen(8)
c, peer = s.accept(); n = 0
while True:
    n += 1
    c.sendall(f"{n} {secret} pid={os.getpid()} kernel={open('/proc/sys/kernel/osrelease').read().strip()}\n".encode())
    time.sleep(0.1)
