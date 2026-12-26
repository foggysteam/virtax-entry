# A service that speaks UDP. It answers each datagram with how many it has had, and a secret that only this process knows.
import secrets, socket

secret, n = secrets.token_hex(4), 0
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(("", 5300))
while True:
    asked, who = s.recvfrom(1000)
    n += 1
    s.sendto(f"{asked.decode()} {n} {secret}".encode(), who)
