#!/usr/bin/env bash
# Moves a running Docker container on this host into an ordinary virtax machine. Run as root, after test/virtax-up.sh, with the virtax.env it wrote.
# Passes only if the client's one TCP connection carries on, with no number lost or repeated, from another kernel.
set -euo pipefail
. "${1:?usage: first-move.sh VIRTAX.ENV}"
here=$(cd "$(dirname "$0")/.." && pwd); out=${OUT:-/tmp/move}; mkdir -p "$out"; log=$out/client.log
ms() { date +%s%3N; }; say() { printf '\n== %s\n' "$*"; }
# virtax gives every command mounts of its own. These enter the machine's, so that what one step mounts the next one sees.
put() { timeout 60 vx machine exec "$M" --no-terminal --input -- nsenter -t 1 -m sh -c "$1"; }   # standard input goes in
run() { timeout 90 vx machine exec "$M" --no-terminal -- nsenter -t 1 -m sh -c "$1"; }
trap 'c=$?; [ $c = 0 ] || { say "FAILED with $c"; tail -3 "$log" 2>/dev/null; dmesg | tail -5; }' EXIT

say "a landing machine: ordinary virtax, its own kernel"
NET=$(vx network create --name landing --json | jq -r .id)
BOOT=$(vx disk from-image docker.io/library/ubuntu:26.04 --name landing-boot --json | jq -r .id); vx disk wait "$BOOT"
M=$(timeout 60 vx machine create "$BOOT" --name landing --cpus 2 --memory 2G --net "eth0=$NET" --wait --json -- sleep infinity | jq -r .id)
vx machine get "$M"; ip=$(vx machine get "$M" --json | jq -r '[.. | .address? // empty | strings | select(test("^10\\."))][0]'); self=$(ip -j route get "$ip" | jq -r '.[0].prefsrc'); echo "machine $ip, this host as it sees it $self"
run 'export DEBIAN_FRONTEND=noninteractive; apt-get update -qq >/dev/null && apt-get install -y -qq --no-install-recommends criu runc iproute2 iptables nftables jq procps iputils-ping >/dev/null 2>&1; command -v criu runc jq'
vx machine fs write "$M" /usr/sbin/criu --input "$here/criu/out/criu" --mode 755; vx machine fs write "$M" /root/restore.sh --input "$here/move/restore.sh" --mode 755
run 'criu --version | head -1; uname -r'

say "a container somebody already runs, and a client outside this host"
docker rm -f counter >/dev/null 2>&1 || true; ip netns del outside 2>/dev/null || true
ip netns add outside; ip link add out0 type veth peer name eth0 netns outside; ip addr add 192.0.2.1/24 dev out0; ip link set out0 up
ip -n outside addr add 192.0.2.2/24 dev eth0; ip -n outside link set eth0 up; ip -n outside route add default via 192.0.2.1
docker run -d --name counter -p 7000:7000 -v "$here/test/counter.py:/counter.py:ro" python:3.13-alpine python -u /counter.py >/dev/null
pid=$(docker inspect -f '{{.State.Pid}}' counter); until nsenter -t "$pid" -n ss -ltn | grep -q :7000; do sleep 0.1; done
ip netns exec outside python3 -u "$here/test/client.py" 192.0.2.1 > "$log" 2>&1 & sleep 3; tail -1 "$log"

say "copy the files while it runs"
b=$(find /run -name config.json -path "*$(docker inspect -f '{{.Id}}' counter)*" -print -quit 2>/dev/null) || true; [ -n "$b" ]; root=$(jq -r .root.path "$b"); case $root in /*) ;; *) root=$(dirname "$b")/$root;; esac
run 'rm -rf /root/move; mkdir -p /root/move/rootfs /root/move/binds'
tar -C "$root" --numeric-owner --xattrs -cf - . | put 'tar -C /root/move/rootfs --numeric-owner --xattrs -xf -'
nsenter -t "$pid" -m tar -C / -cf - etc/hosts etc/hostname etc/resolv.conf counter.py | put 'tar -C /root/move/binds -xf -'
missing=$(jq -r '.linux.maskedPaths[]' "$b" | put 'while read -r p; do [ -e "$p" ] || echo "$p"; done')
lsm=$(run 'grep -q apparmor /sys/kernel/security/lsm 2>/dev/null && echo apparmor || echo none')

say "freeze, copy the state, restore"
t0=$(ms); bash "$here/move/dump.sh" counter; cat /sys/class/net/docker0/address > /root/move/gwmac; python3 "$here/move/adapt.py" /root/move/img "$lsm" $missing; t1=$(ms)
tar -C /root/move -cf - . | put 'tar -C /root/move -xf -'; t2=$(ms)
read -r cidr gw mac < /root/move/net; cip=${cidr%/*}; ip link del vx0 2>/dev/null || true
ip link add vx0 type vxlan id 42 local "$self" remote "$ip" dstport 4789 srcport 4789 4790 dev "$(ip -j route get "$ip" | jq -r '.[0].dev')" nolearning
ip link set vx0 address "$(cat /root/move/gwmac)" mtu 1400 up; ip neigh replace "$cip" lladdr "$mac" dev vx0 nud permanent; ip route replace "$cip/32" dev vx0 src "$gw"
iptables -I DOCKER-USER -i vx0 -j ACCEPT; iptables -I DOCKER-USER -o vx0 -j ACCEPT
run "bash /root/restore.sh $self"; t3=$(ms)
ping -c 2 -W 1 "$cip" || echo "the tunnel does not answer a ping"
echo "freeze+dump $((t1-t0)) ms, copy $((t2-t1)) ms, reroute+restore $((t3-t2)) ms, total frozen $((t3-t0)) ms"

say "is it true?"
sleep 5; cp "$log" "$out/after.log"; k0=$(uname -r); k1=$(run 'uname -r' | tr -d '\r\n'); fail=0
check() { if eval "$2"; then echo "PASS  $1"; else echo "FAIL  $1"; fail=1; fi; }
grep -nE 'gap|JUMP|CLOSED' "$log" || true; tail -1 "$log"
check "the client was answered from this host's kernel $k0 before" "grep -q 'kernel=$k0' '$log'"
check "and from the machine's kernel $k1 after, on the same connection" "[ '$k0' != '$k1' ] && tail -1 '$log' | grep -q 'kernel=$k1'"
check "no number lost or repeated" "! grep -qE 'JUMP|CLOSED' '$log'"
check "one secret from start to end, so one process" "[ \$(awk '{print \$3}' '$log' | sort -u | wc -l) = 1 ]"
c1=$(awk '{print $14+$15}' "/proc/$pid/stat"); sleep 2; c2=$(awk '{print $14+$15}' "/proc/$pid/stat")
check "the original on this host is stopped and used no processor time" "[ '$c1' = '$c2' ] && grep -q '^State:.T' /proc/$pid/status"
check "vx machine exec reaches the moved process" "run 'runc exec moved cat /proc/1/cmdline' | tr '\\0' ' ' | grep -q counter.py"
exit $fail
