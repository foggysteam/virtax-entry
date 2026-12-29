#!/usr/bin/env bash
# A virtax cluster of two workers and a small server for the control and the ingress node, in three virtual machines on THIS host.
# The host stays outside of the cluster, as any Docker server would: it has vx, and it serves the disk that the workers share, over
# NVMe/TCP. After https://docs.virtax.dev/setup/install/servers
# With OLD=1 there is one worker, and the Docker server is a virtual machine too, "old", so that it can lose its power.
# With ALONE=1 there is only "old", with Docker and a one-server virtax on it.
# Only for a host you can throw away. Writes ./virtax.env for the tests.
set -euo pipefail
trap 'echo "cluster-up.sh: line $LINENO failed: $BASH_COMMAND" >&2' ERR
here=$(cd "$(dirname "$0")" && pwd); version=${VIRTAX_VERSION:-0.1.24}; base=https://storage.googleapis.com/virtax-releases; dir=${VIRTAX_DIR:-$HOME/virtax}
net=10.200.0; subsystem=nqn.2026-12.dev.transplant:pool; nguid=$(cat /proc/sys/kernel/random/uuid)
mkdir -p "$dir" ~/.ssh ~/.local/bin; cd "$dir"
image=https://cloud-images.ubuntu.com/releases/26.04/release; image_file=ubuntu-26.04-server-cloudimg-amd64.img
(curl -fsSL --retry 3 -o $image_file $image/$image_file; curl -fsSL $image/SHA256SUMS | grep " \*$image_file$" | sha256sum -c --quiet) & downloads=$!
for f in virtax-install-linux-x86_64 vx-linux-x86_64.tar.gz SHA256SUMS; do curl -fsSLO --retry 3 "$base/releases/$version/$f"; done
grep -E ' \*?(virtax-install-linux-x86_64|vx-linux-x86_64\.tar\.gz)$' SHA256SUMS | sha256sum -c --quiet
install -m 755 virtax-install-linux-x86_64 virtax-install; tar -xzf vx-linux-x86_64.tar.gz -C ~/.local/bin vx
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends qemu-system-x86 qemu-utils cloud-image-utils >/dev/null

# On a host that is a virtual machine of Hyper-V, as some of GitHub's are, such servers broke within a minute when the host's kernel split,
# joined or moved their memory. So there they get large pages that are set aside now, and that it leaves alone.
back() { :; }
if [ "$(systemd-detect-virt)" = microsoft ]; then
  third=4608; [ -z "${OLD:-}" ] || third=3072; pages=$(((1536 + 4608 + third) / 2)); [ -z "${ALONE:-}" ] || pages=$((8192 / 2))
  sudo sh -c "sync; echo 3 > /proc/sys/vm/drop_caches; echo 1 > /proc/sys/vm/compact_memory; echo $pages > /proc/sys/vm/nr_hugepages"
  if [ "$(cat /proc/sys/vm/nr_hugepages)" -ge $pages ]; then
    back() { echo "-object memory-backend-memfd,id=ram,size=$1,hugetlb=on,hugetlbsize=2M,prealloc=on -machine memory-backend=ram"; }
  else
    sudo sh -c "echo 0 > /proc/sys/vm/nr_hugepages"
  fi
  echo "$(cat /proc/sys/vm/nr_hugepages) of $pages large pages set aside for the servers"
fi

# The network that they and this host are on, with a way out.
sudo ip link add servers type bridge; sudo ip addr add $net.1/24 dev servers; sudo ip link set servers up
sudo sysctl -qw net.ipv4.ip_forward=1
sudo iptables -I FORWARD -i servers -j ACCEPT; sudo iptables -I FORWARD -o servers -j ACCEPT
sudo iptables -t nat -A POSTROUTING -s $net.0/24 ! -o servers -j MASQUERADE

if [ -z "${ALONE:-}" ]; then
# The shared disk: a file that takes only the room it needs.
truncate -s ${SHARED:-192}G pool.img
sudo modprobe nvmet-tcp 2>/dev/null || { sudo apt-get install -y -qq "linux-modules-extra-$(uname -r)" >/dev/null; sudo modprobe nvmet-tcp; }
sudo bash -euc '
  mountpoint -q /sys/kernel/config || mount -t configfs none /sys/kernel/config
  cd /sys/kernel/config/nvmet; s=subsystems/$1; mkdir -p $s/namespaces/1 ports/1
  echo 1 > $s/attr_allow_any_host; echo -n "$2" > $s/namespaces/1/device_path; echo "$3" > $s/namespaces/1/device_nguid; echo 1 > $s/namespaces/1/enable
  echo tcp > ports/1/addr_trtype; echo ipv4 > ports/1/addr_adrfam; echo "$4" > ports/1/addr_traddr; echo 4420 > ports/1/addr_trsvcid
  ln -s $PWD/$s ports/1/subsystems/' - $subsystem "$dir/pool.img" "$nguid" $net.1
fi

# The servers.
wait $downloads
[ -f ~/.ssh/id_ed25519 ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519
server() { # NAME MEMORY ADDRESS...
  local name=$1 memory=$2 mac=52:54:00:00:00:0${3##*.} at; shift 2; at=$(printf '%s/24,' "$@")
  qemu-img create -q -f qcow2 -b "$dir/$image_file" -F qcow2 "$name.qcow2" 60G
  printf '#cloud-config\nhostname: %s\nssh_authorized_keys: ["%s"]\n' "$name" "$(cat ~/.ssh/id_ed25519.pub)" > "$name.user"
  printf 'version: 2\nethernets: {eth0: {match: {macaddress: "%s"}, set-name: eth0, addresses: [%s], routes: [{to: default, via: %s.1}], nameservers: {addresses: [1.1.1.1, 8.8.8.8]}}}\n' $mac "${at%,}" $net > "$name.net"
  cloud-localds -N "$name.net" "$name.seed" "$name.user"
  sudo ip tuntap add dev "$name" mode tap; sudo ip link set dev "$name" master servers up
  sudo qemu-system-x86_64 -enable-kvm -cpu host -smp 2 -m "$memory" $(back "$memory") -daemonize -display none -serial "file:$dir/$name.console" -pidfile "$dir/$name.pid" \
    -drive "file=$name.qcow2,if=virtio,cache=unsafe,discard=unmap" -drive "file=$name.seed,if=virtio,format=raw,readonly=on" \
    -netdev tap,id=n,ifname="$name",script=no,downscript=no,vhost=on -device virtio-net-pci,netdev=n,mac=$mac
  for _ in $(seq 120); do ssh -o ConnectTimeout=2 -o StrictHostKeyChecking=accept-new "ubuntu@$1" true 2>/dev/null && break; sleep 1; done
  ssh "ubuntu@$1" 'cloud-init status --wait >/dev/null; sudo systemctl mask -q --now apt-daily.timer apt-daily-upgrade.timer # updates restart services
    sudo sh -c "apt-get update -qq; DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends dkms linux-headers-$(uname -r) nftables '"$([ "$name" != old ] || echo docker.io jq)"' >/dev/null 2>&1"; echo "$(hostname): kernel $(uname -r), $(nproc) processors, $(free -m | sed -n 2p | tr -s " " | cut -d" " -f2) MiB"'
}
worker() { # NAME ADDRESS
  printf '[[worker]]\nname = "%s"\nssh = "ubuntu@%s"\nat = "%s"\n[worker.storage.target]\nhost_nqn = "nqn.2014-08.dev.transplant:%s"\nhost_id = "%s"\n' $1 $2 $2 $1 "$(cat /proc/sys/kernel/random/uuid)"
}
if [ -n "${ALONE:-}" ]; then
  server old 8192M $net.6; scp -q "$here/virtax-up.sh" "ubuntu@$net.6:"
  ssh "ubuntu@$net.6" 'bash virtax-up.sh && sudo install -m 755 ~/.local/bin/vx /usr/local/bin/vx && sudo install -m 600 ~/virtax/virtax.env /root/virtax.env'
  key=$(ssh "ubuntu@$net.6" 'cat ~/virtax/.virtax-state/api-key'); [ -z "${GITHUB_ACTIONS:-}" ] || echo "::add-mask::$key"
  echo "export OLD=$net.6 OLD_KEY=$HOME/.ssh/id_ed25519 OLD_PID=$dir/old.pid PATH=$HOME/.local/bin:\$PATH" > virtax.env
  exit
fi
server front 1536M $net.4 $net.5 $net.10 & a=$!; server one 4608M $net.2 & b=$!
if [ -n "${OLD:-}" ]; then server old 3072M $net.6 & else server two 4608M $net.3 & fi; c=$!; wait $a; wait $b; wait $c

cat > cluster.toml <<END
[release]
url = "$base"
version = "$version"
[cluster]
name_servers = ["1.1.1.1", "8.8.8.8"]
[[cluster.ranges]]
name = "ports"
use = "ports"
blocks = ["$net.10/32"] # not the address that the servers know the ingress node by: no machine may open anything to that
[cluster.worker]
outside = "eth0"
[cluster.worker.storage.target]
paths = ["$net.1:4420"]
subsystem = "$subsystem"
[cluster.worker.storage.pools.shared]
nguid = "$nguid"
[[control]]
name = "control"
ssh = "ubuntu@$net.4"
at = "$net.4"
[[ingress]]
name = "ingress"
ssh = "ubuntu@$net.4"
at = "$net.5"
addresses = ["$net.10"]
edge = ["eth0"] # without it, nobody serves the public ports
$(worker one $net.2; [ -n "${OLD:-}" ] || worker two $net.3)
END
./virtax-install up cluster.toml > install.log 2>&1 || { tail -40 install.log; exit 1; }
key=$(cat .virtax-state/api-key); [ -z "${GITHUB_ACTIONS:-}" ] || echo "::add-mask::$key"
(umask 077; printf 'export VIRTAX_API=%s VIRTAX_API_KEY=%s PATH=%s:$PATH\n' $net.4 "$key" "$HOME/.local/bin" > "$dir/virtax.env")
. "$dir/virtax.env"; for _ in $(seq 60); do [ "$(vx node list | grep -c alive)" -ge $([ -n "${OLD:-}" ] && echo 2 || echo 3) ] && break; sleep 1; done; vx node list
[ -z "${OLD:-}" ] || { # what test/outage.py needs
  echo "export OLD=$net.6 OLD_KEY=$HOME/.ssh/id_ed25519 OLD_PID=$dir/old.pid" >> "$dir/virtax.env"
  scp -q ~/.local/bin/vx "ubuntu@$net.6:"; docker save python:3.13-alpine | ssh "ubuntu@$net.6" 'sudo docker load -q'
  printf 'export VIRTAX_API=%s VIRTAX_API_KEY=%s\n' $net.4 "$key" | ssh "ubuntu@$net.6" 'sudo install -m 755 vx /usr/local/bin/vx; sudo sh -c "umask 077; cat > /root/virtax.env"'
}
