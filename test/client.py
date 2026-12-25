# Connects once, never reconnects. Logs each line with its arrival time. Reports gaps and lost or repeated numbers.
import socket, sys, time
c = socket.create_connection((sys.argv[1], 7000)); f = c.makefile(); last = 0; t = time.time()
for line in f:
    now = time.time(); n = int(line.split()[0])
    note = "" if n == last + 1 else f"  <-- NUMBER JUMP from {last}"
    if now - t > 0.5: note += f"  <-- gap {now - t:.2f}s"
    print(f"{now:.3f} {line.strip()}{note}", flush=True); last, t = n, now
print("CONNECTION CLOSED", flush=True)
