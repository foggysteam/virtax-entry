# Moves programs as they come from Docker Hub, in many languages, while a client goes on asking on one connection. Runs as root on the old host.
#   images.py [--transplant PATH] [NAME...]
import http.client, json, os, re, subprocess, sys, time

from moves import drop, outside, sh

here = os.path.dirname(os.path.abspath(__file__))
# name: image, port, what to ask (a path, or bytes and what the answer has to begin with), options, command
IMAGES = {
    "caddy": ("caddy:2-alpine", 80, "/"),
    "traefik": ("traefik:v3", 8080, "/ping", "", "--ping --api.insecure"),
    "prometheus": ("prom/prometheus:latest", 9090, "/-/ready"),
    "grafana": ("grafana/grafana:latest", 3000, "/api/health"),
    "registry": ("registry:3", 5000, "/v2/"),
    "gitea": ("gitea/gitea:latest", 3000, "/"),
    "nats": ("nats:2-alpine", 4222, (b"PING\r\n", b"PONG")),
    "vault": ("hashicorp/vault:latest", 8200, "/v1/sys/health", "--cap-add IPC_LOCK"),
    "influxdb": ("influxdb:2", 8086, "/health"),
    "nginx": ("nginx:alpine", 80, "/"),
    "httpd": ("httpd:2.4", 80, "/"),
    "memcached": ("memcached:1.6-alpine", 11211, (b"version\r\n", b"VERSION")),
    "valkey": ("valkey/valkey:9", 6379, (b"PING\r\n", b"+PONG")),
    "mosquitto": ("eclipse-mosquitto:2", 1883, (b"\xc0\x00", b"\xd0\x00"), "", "mosquitto -c /mosquitto-no-auth.conf", b"\x10\x0d\x00\x04MQTT\x04\x02\x00\x3c\x00\x01x"),
    "mysql": ("mysql:9", 3306, None, "-e MYSQL_ALLOW_EMPTY_PASSWORD=1"),
    "mariadb": ("mariadb:12", 3306, None, "-e MARIADB_ALLOW_EMPTY_ROOT_PASSWORD=1"),
    "mongo": ("mongo:8", 27017, (bytes.fromhex("34000000 01000000 00000000 dd070000 00000000 00 1f000000 10") + b"hello\0" + bytes.fromhex("01000000 02") + b"$db\0" + bytes.fromhex("06000000") + b"admin\0\0", b"\xdd\x07\0\0")),
    "clickhouse": ("clickhouse/clickhouse-server:latest", 8123, "/ping", "-e CLICKHOUSE_SKIP_USER_SETUP=1"),
    "rabbitmq": ("rabbitmq:4-management-alpine", 15672, "/"),
    "tomcat": ("tomcat:11", 8080, "/nothing"),
    "kafka": ("apache/kafka:4.1.1", 9092, (b"\x00\x00\x00\x0b\x00\x12\x00\x00\x00\x00\x00\x01\x00\x01x", b"\x00\x00")),
    "elasticsearch": ("elasticsearch:9.2.3", 9200, "/", "-e discovery.type=single-node -e xpack.security.enabled=false -e ES_JAVA_OPTS=-Xmx512m"),
    "dotnet": ("mcr.microsoft.com/dotnet/samples:aspnetapp", 8080, "/"),
    "ghost": ("ghost:6-alpine", 2368, "/", "-e NODE_ENV=development"),
    "wordpress": ("wordpress:latest", 80, "/readme.html"),
    "redmine": ("redmine:6-alpine", 3000, "/"),
    "meilisearch": ("getmeili/meilisearch:v1.30", 7700, "/health"),
    "qdrant": ("qdrant/qdrant:latest", 6333, "/healthz"),
    "vaultwarden": ("vaultwarden/server:latest", 80, "/alive", "-e I_REALLY_WANT_VOLATILE_STORAGE=true"),
    "consul": ("hashicorp/consul:latest", 8500, "/v1/status/leader", "", "agent -dev -client 0.0.0.0"),
    "etcd": ("quay.io/coreos/etcd:v3.6.7", 2379, "/health", "", "etcd --listen-client-urls http://0.0.0.0:2379 --advertise-client-urls http://127.0.0.1:2379"),
    "cockroach": ("cockroachdb/cockroach:latest", 8080, "/health", "", "start-single-node --insecure"),
    "envoy": ("envoyproxy/envoy:v1.36-latest", 10000, "/nothing"),
    "couchdb": ("couchdb:3", 5984, "/_up", "-e COUCHDB_USER=admin -e COUCHDB_PASSWORD=admin"),
    "neo4j": ("neo4j:community", 7474, "/"),
    "n8n": ("n8nio/n8n:latest", 5678, "/healthz"),
    "jenkins": ("jenkins/jenkins:lts-slim", 8080, "/login"),
    "nextcloud": ("nextcloud:apache", 80, "/status.php"),
    "jupyter": ("quay.io/jupyter/minimal-notebook:latest", 8888, "/api"),
    "cassandra": ("cassandra:5", 9042, (b"\x04\0\0\0\x05\0\0\0\0", b"\x84\0"), "-e MAX_HEAP_SIZE=512M -e HEAP_NEWSIZE=128M"),
}
# These wait for their connections in a way that cannot be carried over (IOCB_CMD_POLL). transplant has to say so, and they have to go on.
STAYS = {
    "redpanda": ("redpandadata/redpanda:latest", 9644, "/v1/status/ready", "", "redpanda start --mode dev-container --smp 1 --memory 750M"),
    "scylla": ("scylladb/scylla:latest", 9042, (b"\x04\0\0\0\x05\0\0\0\0", b"\x84\0"), "", "--smp 1 --memory 750M --overprovisioned 1 --developer-mode 1"),
}
ASKER = """
import http.client, json, socket, sys, time
host, port, path, send, starts, hello = json.loads(sys.argv[1])
send, starts, hello = (bytes.fromhex(x) for x in (send, starts, hello))
asked = again = 0; longest = 0; wrong = []; c = None
def read(s, n):
    got = b''
    while len(got) < n:
        more = s.recv(65536)
        if not more: raise OSError('closed')
        got += more
    return got
def ask():
    global c, again
    if path:
        if c is None or c.sock is None: # the server said that it closes it, as some do after a number of requests
            c = http.client.HTTPConnection(host, port, timeout=60); again += 1
        c.request('GET', path); r = c.getresponse(); r.read()
        if r.status >= 500: raise OSError(f'status {r.status}')
    elif send:
        if c is None:
            c = socket.create_connection((host, port), 60); again += 1
            if hello: c.sendall(hello); time.sleep(.3); c.recv(65536)
        c.sendall(send); got = read(c, len(starts))
        while starts not in got: got += read(c, 1)
    else: # it speaks first, and hangs up on whoever does not log in
        with socket.create_connection((host, port), 60) as s: read(s, 20)
        again += 1
import threading
end = threading.Event()
threading.Thread(target=lambda: (sys.stdin.readline(), end.set()), daemon=True).start()
while not end.is_set():
    began = time.monotonic()
    try: ask(); asked += 1
    except Exception as e: wrong.append(f'{time.time():.1f} {type(e).__name__} {e}'); c = None; time.sleep(.5)
    longest = max(longest, time.monotonic() - began); time.sleep(.05)
print(json.dumps({'asked': asked, 'connections': again, 'longest_ms': round(longest * 1000), 'wrong': wrong[:4]}))
"""
args = sys.argv[1:]
transplant = os.path.join(here, "..", "out", "transplant")
if args[:1] == ["--transplant"]:
    transplant, args = args[1], args[2:]


def answers(port, what, hello=b""):  # somebody new. That the kernel takes the connection says nothing about the program
    if isinstance(what, str):
        c = http.client.HTTPConnection("192.0.2.1", port, timeout=5)
        try:
            c.request("GET", what)
            return c.getresponse().status < 500
        except (OSError, http.client.HTTPException):
            return False
    code = f"import socket, time; s = socket.create_connection(('192.0.2.1', {port}), 3); s.settimeout(3); " + (f"s.sendall({hello or what[0]!r}); assert s.recv(65536)" if what else "assert len(s.recv(100)) > 20")
    return subprocess.run(["python3", "-c", code], capture_output=True).returncode == 0


failed = []
outside()
for name in args or IMAGES:
    about = (IMAGES | STAYS)[name]
    image, port, what, options, command, hello = about + ("", "", b"")[len(about) - 3:]
    sh(f"docker rm -fv {name}", check=False)
    for wait in 20, 60, 0:
        if not (pulled := subprocess.run(f"docker pull -q {image}", shell=True, capture_output=True, text=True)).returncode:
            break
        time.sleep(wait)
    if pulled.returncode:
        print(f"FAIL  {name}: not tried, because there is no image: {pulled.stderr.strip()[-200:]}", flush=True)
        failed.append(name)
        continue
    sh(f"docker run -d --name {name} --restart unless-stopped -p {port}:{port} {options} {image} {command}")
    began, good = time.monotonic(), 0
    while good < 3 and time.monotonic() - began < 120:
        good = good + 1 if answers(port, what, hello) else 0
        time.sleep(1)
    if good < 3:
        print(f"----  {name}: does not answer in Docker: {sh(f'docker logs --tail 3 {name} 2>&1', check=False)[-300:]}", flush=True)
        failed.append(name)
        sh(f"docker rm -fv {name}")
        continue
    send, starts = what if isinstance(what, tuple) else (b"", b"")
    ask = subprocess.Popen(["ip", "netns", "exec", "outside", "python3", "-u", "-c", ASKER, json.dumps(["192.0.2.1", port, what if isinstance(what, str) else "", send.hex(), starts.hex(), hello.hex()])],
                           stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    time.sleep(2)
    r = subprocess.run([transplant, "move", name, "--json"], capture_output=True, text=True)
    time.sleep(5)
    seen = json.loads(ask.communicate("\n")[0])
    if r.returncode and name in STAYS and "cannot move" in r.stderr and not seen["wrong"] and answers(port, what, hello):
        print(f"PASS  {name}: it stays, and goes on. {seen}\n      {r.stderr.strip().splitlines()[-1]}", flush=True)
    elif r.returncode or name in STAYS:
        print(f"FAIL  {name}: it did not move, or should not have. {seen}\n      " + "\n      ".join(x[:400] for x in r.stderr.strip().splitlines()[-9:]), flush=True)
        failed.append(name)
    else:
        m = json.loads(r.stdout)
        log = sh(f"vx machine logs {m['machine']} --tail 50 2>&1", check=False)
        crashed = [x for x in log.splitlines() if "ended with code" in x or "the kernel says" in x]
        good = not seen["wrong"] and not crashed and answers(port, what, hello)
        # Files in /proc and /sys that it had open and that its new kernel does not have, see criu/0014 and criu/0018.
        fds = sh(f"vx machine exec {m['machine']} --no-terminal -- sh -c 'ls -l /proc/[0-9]*/fd 2>/dev/null'", check=False)
        empty, own = fds.count("/memfd:nothing"), len(re.findall(r"-> /proc/\d+/task/\d+/", fds))
        failed += [] if good else [name]
        print(f"{'PASS' if good else 'FAIL'}  {name}: held still for {m['held_ms']:.0f} ms, {m['processes']} processes, {m['rounds'][0]['pages'] * 4 // 1024} MiB of memory. "
              f"{seen['asked']} answers on {seen['connections']} connections, longest wait {seen['longest_ms']} ms {seen['wrong'] or ''} {crashed or ''}"
              f"{f'{empty} open files of the old kernel are empty now, and {own} are about its own threads' if empty or own else ''}", flush=True)
        sh(f"{transplant} forget {name} --yes", check=False)
        drop(m["machine"])
    sh(f"docker rm -fv {name}; docker rmi -f {image}", check=False)
print(json.dumps({"tried": len(args or IMAGES), "failed": failed}))
sys.exit(bool(failed))
