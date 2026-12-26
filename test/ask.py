# One new connection, one question: prints the answer of whoever has the address.
import socket, sys

try:
    s = socket.create_connection((sys.argv[1], 7000), 5)
    s.settimeout(5)
    s.sendall(b"ask\n1\n")
    print(s.makefile().readline().strip())
except OSError as e:
    print("nobody:", e)
