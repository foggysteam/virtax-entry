# One new connection, one question: prints the answer of whoever has the address. A second word asks for something else.
import socket, sys

try:
    s = socket.create_connection((sys.argv[1], 7000), 5)
    s.settimeout(5)
    s.sendall((sys.argv[2] if len(sys.argv) > 2 else "ask").encode() + b"\n1\n")
    print(s.makefile().readline().strip())
except OSError as e:
    print("nobody:", e)
