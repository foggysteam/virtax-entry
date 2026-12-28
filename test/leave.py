# After a move, the container gets an address of its own, its clients change over, and it leaves the old host for good. The
# program under test keeps everything in memory, so an answer shows whether it is still the same one, and whether a request
# was lost or done twice. Runs as root on the old host, be it a virtax worker or not.
#   leave.py [--kills N] [--seed S] [--transplant PATH]      with --kills, only that: transplant leave is killed at every
#                                                            step, and N times at a random moment
import argparse, json, os, random, socket, subprocess, sys, time

from moves import Asker, World, drop, sh

here = os.path.dirname(os.path.abspath(__file__))
p = argparse.ArgumentParser()
p.add_argument("--transplant", default=os.path.join(here, "..", "out", "transplant"))
p.add_argument("--kills", type=int)
p.add_argument("--seed", type=int, default=int(time.time()))
a = p.parse_args()
wrong, rng = [], random.Random(a.seed)


def check(good, text):
    print(f"{'ok   ' if good else 'FAIL '} {text}", flush=True)
    if not good:
        wrong.append(text)


def transplant(words, die=""):
    began = time.monotonic()
    r = subprocess.run([a.transplant, *words.split()], capture_output=True, text=True, env=os.environ | {"TRANSPLANT_DIE": die})
    transplant.took, transplant.said = time.monotonic() - began, r.stderr.strip()
    return r.returncode


def status():
    return json.loads(sh(f"{a.transplant} status"))


def straight():
    """Where this host reaches the container without its own help: a virtax worker at the machine's address, others at the public one."""
    s, near = status()[0], "virtax" in sh(f"ip route get {status()[0]['Address']}", check=False)
    return (s["Address"] + ":7000" if near else s["Open"]["7000"]), s["Open"]["7000"]


def left_behind():
    """What this host still has of a container that left it."""
    found = {"containers": sh("docker ps -aq --filter name=ledger --filter name=transplant-"), "tables": [t for t in sh("nft list tables").splitlines() if "transplant_" in t],
             "tunnels": sh("ip -o link | grep -o ' tp[0-9a-f]\\{9,\\}'", check=False), "rules": sh("ip rule | grep fwmark", check=False),
             "journals": sh("ls -d /var/lib/transplant/[0-9a-f][0-9a-f][0-9a-f]*", check=False), "status": status()}
    return {k: v for k, v in found.items() if v}


def release():
    for port in json.loads(sh("vx port list --json"))["ports"]:
        if "transplant-open" in port["labels"]:
            sh(f"vx port release {port['id']}")


HOW = {"": "", "restart": ", and this host started again", "removal": ", with the old container about to go"}


def kills():
    """However it is cut off, transplant recover makes it stay as it was, or leave. Whoever comes straight to it never notices."""
    trials = [(s, how) for how in ("", "restart") for s in ("leave:before", "leave:after", "decided:after", "gone:after")] + [("gone:after", "removal")] * 3 + [("", "")] * a.kills
    world = direct = machine = None
    hits, takes = 0, 1.2  # how many of the kills at random hit, and how long it may take at most
    for number, (step, how) in enumerate(trials):
        if not world:
            world = World(workers=1)
            world.end()
            if transplant("move ledger") or transplant("open ledger --from everybody"):
                raise SystemExit(transplant.said)
            machine, (at, _) = status()[0]["MachineID"], straight()
            direct, n, total = Asker(at), 0, Asker(outside=True).ask()["total"]
        old = Asker(outside=True)
        first, after, late = old.ask(), rng.uniform(0, takes), False
        if step:
            transplant("leave ledger --yes", step)
        else:
            p = subprocess.Popen([a.transplant, "leave", "ledger", "--yes"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            time.sleep(after)
            p.kill()
            late = p.wait() == 0
            hits += not late
            takes = min(takes, after) if late else takes
        if how == "restart" and os.path.exists("/var/lib/transplant") and status():  # as if this host had started again: its kernel knows nothing any more
            sh("for f in /var/lib/transplant/*/journal.json; do sed -i 's/\"Boot\": \"[^\"]*\"/\"Boot\": \"another\"/' $f; done; docker kill ledger;"
               "nft list tables | grep transplant_ | while read t f n; do nft delete table $f $n; done; ip -o link | grep -o ' tp[0-9a-f]\\{9,\\}' | while read l; do ip link del $l; done", check=False)
        if how == "removal":  # as if it had been killed while Docker removes the old container: Docker goes on with that by itself
            engine = socket.socket(socket.AF_UNIX)
            engine.connect("/var/run/docker.sock")
            engine.sendall(b"DELETE /containers/ledger?force=true HTTP/1.1\r\nHost: docker\r\n\r\n")
            time.sleep(0.01)
        code, said = transplant("recover"), transplant.said
        there, seen = status(), []
        if code:
            seen.append(f"recover: {said}")
        n += 1
        got = direct.ask()
        total += 2
        if got.get("total") != total or got.get("here") != n or got.get("secret") != first["secret"]:
            seen.append(f"who came straight there had {got} instead of the {total}th answer")
        if there:
            again = Asker(outside=True).ask()
            total += 1
            if again.get("total") != total:
                seen.append(f"it stayed, and by way of this host it says {again}")
            if there[0]["Owner"] != "moved" or there[0].get("CopyError") or there[0]["Open"] != {"7000": straight()[1]}:
                seen.append(f"status {there}")
            if step in ("decided:after", "gone:after"):
                seen.append("it stayed, although it had been decided")
        else:
            if step.startswith("leave"):
                seen.append("it left, although nothing had been decided")
            if behind := left_behind():
                seen.append(f"left behind: {behind}")
            if "reset" not in (heard := old.hear()).get("error", "") and how != "restart":
                seen.append(f"who came by way of this host is not told that it is over: {heard}")
            release()
            drop(machine)
            world = None
        if seen:
            wrong.append(seen)
        print(f"{'FAIL ' if seen else 'ok   '} {number + 1:2} killed {step or f'after {after:.2f} s'}{', but it had ended' if late else ''}{HOW[how]}: {'it stayed' if there else 'it left'}. {'; '.join(seen)}", flush=True)
    if world:
        release()
        transplant("forget ledger --yes")
        drop(machine)
    print(json.dumps({"seed": a.seed, "trials": len(trials), "killed at a step": len(trials) - a.kills, "killed at random": hits, "failed": len(wrong)}))


def whole():
    world = World(workers=6)
    if transplant("move ledger"):
        raise SystemExit(transplant.said)
    check(transplant("leave ledger") and "no address of its own" in transplant.said, f"it does not leave while nobody could reach it: {transplant.said[:90]}")
    check(transplant("open ledger") and "who may come" in transplant.said, "it is not opened unless somebody says for whom")
    check(transplant("open ledger --from everybody --json") == 0, f"opened after {transplant.took:.1f} s: {transplant.said}")
    at, public = straight()
    new = Asker(at)
    now, others = new.ask(), 1
    s = status()[0]
    check("total" in now and s["Clients"]["New"] == 1 and s["Clients"]["Old"].get("192.0.2.2", 0) >= 7, f"both ways lead to the same program, and status tells them apart: {s['Clients']}")

    # A client on another machine, at the public address.
    net = sh(f"vx machine get {s['MachineID']} --json | jq -r '.shape.devices[] | select(.kind == \"net\") | .network'")
    disk = json.loads(sh("vx disk from-image docker.io/library/python:3.13-alpine --name elsewhere --json"))["id"]
    sh(f"vx disk wait {disk}")
    client = json.loads(sh(f"vx machine create {disk} --name elsewhere --cpus 1 --memory 512M --net eth0={net} --wait --json -- sleep infinity"))["id"]

    def elsewhere(to=public):
        code = f"import socket; s = socket.create_connection(({to.split(':')[0]!r}, {to.split(':')[1]}), 5); s.settimeout(5); s.sendall(b'ask\\n1\\n'); print(s.makefile().readline().strip())"
        out = sh(f'vx machine exec {client} --no-terminal -- python3 -c "{code}" 2>&1', check=False).split()
        return {"total": int(out[2]), "secret": out[3]} if len(out) == 6 else {"error": " ".join(out)[-200:]}

    got = elsewhere()
    others += "total" in got
    check(got.get("secret") == now["secret"], f"from another machine it answers at {public}: {got}")
    check(transplant("open ledger --from 192.0.2.77 --json") == 0 and "error" in elsewhere(), "and not any more once only somebody else may come")
    check(transplant("open ledger --from everybody") == 0 and "total" in elsewhere(), "and again when everybody may")
    others += 1

    check(transplant("sleep ledger") and "could not wake it" in transplant.said, "it does not sleep while somebody may come who cannot wake it")
    check(transplant("fork ledger beside") == 0, f"a fork while somebody is connected straight to it, after {transplant.took:.1f} s")
    time.sleep(1)
    now, others = new.ask(), others + 1
    check(now.get("here") == 2, f"whose connection goes on with the original: {now}")
    transplant("drop ledger beside")
    check(transplant("leave ledger") and "192.0.2.2" in transplant.said, f"it does not leave while somebody comes by way of this host: {transplant.said[:150]}")
    last = world.end(others)
    check(not last["wrong"], f"until here {last['answered']} requests by way of this host, none lost or done twice, longest wait {last['longest_ms']} ms. {last['wrong'] or ''}")

    # Back to a point: those who come straight there pass by the gate of this host, and have to be told as well.
    transplant("point ledger there")
    check(transplant("open ledger 7001 --from everybody") == 0 and (second := status()[0]["Open"].get("7001")) and elsewhere(second).get("secret") == now["secret"], f"a port that was not published gets an address too: {second}")
    transplant("back ledger there", "still:after")
    check(transplant("drop ledger there") and "on its way back" in transplant.said, f"a way back that was cut off keeps the points that it needs: {transplant.said[:120]}")
    check(status()[0].get("Warning", "").startswith("it is on its way back") and transplant("recover") == 0 and not status()[0].get("Warning"), f"which status says, and recover ends it: {transplant.said}")
    new = Asker(at)
    point = new.ask()["total"] - 1 - 1  # after the point came the one through the other port, and this one
    since = Asker(at)
    since.ask(2)
    check(transplant("back ledger there") == 0, f"back at a point after {transplant.took:.1f} s")
    heard = [x.hear()["error"] for x in (new, since)]
    check(all("reset" in h for h in heard), f"those who came straight there are told that it is over: {heard}")
    new = Asker(at)
    check(new.ask().get("total") == point + 1, f"and find it at the point when they come again. From the other machine: {elsewhere()}")
    check(elsewhere(second).get("secret") == now["secret"], f"also at the address that it got only after the point: {second}")
    close = Asker(at.rpartition(":")[0] + ":7001") if at.endswith(":7000") else None
    check(transplant("open ledger 7001 --close") == 0 and list(status()[0]["Open"]) == ["7000"] and "error" in elsewhere(second) and "total" in elsewhere(), f"one address is taken away, and the other one stays: {transplant.said}")
    if close:
        check("reset" in close.hear().get("error", "") and not Asker(at.rpartition(":")[0] + ":7001").open, "and within virtax's network nobody comes to that port any more either")
        check(transplant("back ledger before-back-2") == 0 and not Asker(at.rpartition(":")[0] + ":7001").open, "nor when it goes back to a point of when that port was open")
        new = Asker(at)
        check(new.ask().get("secret") == now["secret"], "where the other one answers again")
    transplant(f"drop ledger there before-back-1 before-back-2{' before-back-3' if close else ''}")

    for _ in range(50):
        if not status()[0]["Clients"]["Old"]:
            break
        time.sleep(0.1)
    visitor = Asker(outside=True)
    visitor.ask()
    visitor.p.kill()
    time.sleep(0.5)
    before = new.ask()
    check(transplant("leave ledger") and "came lately" in transplant.said and "192.0.2.2" in transplant.said, f"with nobody left on the old way it does not leave at once, because somebody may only be between two calls: {transplant.said[:220]}")
    time.sleep(2)
    check(transplant("leave ledger --quiet-for 2s") == 0, f"with nobody there for some time on the old way, it leaves after {transplant.took:.1f} s: {transplant.said}")
    began = time.monotonic()
    now = new.ask()
    check(now.get("total") == before["total"] + 1 and now["here"] == before["here"] + 1, f"the connection goes on, and has its next answer after {1000 * (time.monotonic() - began):.0f} ms: {now}")
    check(not left_behind(), f"this host keeps nothing of it: {left_behind()}")
    check(not Asker(outside=True).open, "and does not answer for it any more")
    inside = 'for p in /proc/[0-9]*; do grep -qs "ledger[.]py" $p/cmdline && exec nsenter --net=$p/ns/net timeout 5 bash -c "exec 3<>/dev/tcp/1.1.1.1/443 && echo reached"; done; echo no such program here'
    machine = s = json.loads(sh("vx port list --json"))["ports"]
    machine = next(x["to"]["machine"] for x in machine if "transplant-open" in x["labels"])
    out = sh(f"vx machine exec {machine} --no-terminal -- bash -c '{inside}' 2>&1", check=False)
    check("reached" in out, f"it opens a connection to the internet by itself: {out[-100:]}")

    # Nothing of Docker is needed any more.
    sh("systemctl stop docker.socket docker")
    check(new.ask().get("here") == now["here"] + 1 and Asker(at).ask().get("secret") == now["secret"] and elsewhere().get("secret") == now["secret"], "with Docker stopped on the old host, it goes on")
    sh("systemctl start docker")

    # The machine loses its power: it starts the container again from its files, at its own address, and not by the old host.
    sh(f"vx machine stop {machine} --force --wait; vx machine start {machine} --wait")
    began, got = time.monotonic(), {}
    while time.monotonic() - began < 40 and "total" not in got:
        time.sleep(0.5)
        got = elsewhere()
    check(got.get("total") == 1 and got["secret"] != now["secret"], f"its machine stopped and started again: a new program at the same address after {time.monotonic() - began:.0f} s: {got}")
    release()
    drop(machine)
    drop(client)
    print(json.dumps({"failed": len(wrong)}))


whole() if a.kills is None else kills()
sys.exit(1 if wrong else 0)
