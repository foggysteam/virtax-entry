#!/usr/bin/env bash
# Installs a one-server virtax on THIS host, following https://docs.virtax.dev/setup/install/one-server
# Only for a server you can throw away: virtax has no uninstall. Writes ./virtax.env for the tests.
set -euo pipefail
trap 'echo "virtax-up.sh: line $LINENO failed: $BASH_COMMAND" >&2' ERR
version=${VIRTAX_VERSION:-0.1.24}; base=https://storage.googleapis.com/virtax-releases; dir=${VIRTAX_DIR:-$HOME/virtax}
pool=${POOL:-12}   # GiB
# virtax keeps 20 GiB of the disk free for itself. Below that a machine hangs at its first write, without a reason.
room() { [ "$(df -BG --output=avail / | tail -1 | tr -dc 0-9)" -ge $((pool + 22)) ]; }
for _ in $(seq "${WAIT:-0}"); do room && break; sleep 1; done
room || { echo "needs $((pool + 22)) GiB free on /"; df -h /; exit 1; }
mkdir -p "$dir" ~/.ssh ~/.local/bin; cd "$dir"
for f in virtax-install-linux-x86_64 vx-linux-x86_64.tar.gz SHA256SUMS; do curl -fsSLO --retry 3 "$base/releases/$version/$f" & done; wait
grep -E ' \*?(virtax-install-linux-x86_64|vx-linux-x86_64\.tar\.gz)$' SHA256SUMS | sha256sum -c --quiet
install -m 755 virtax-install-linux-x86_64 virtax-install; tar -xzf vx-linux-x86_64.tar.gz -C ~/.local/bin vx
read -r card addr < <(ip -j -4 route get 1.1.1.1 | jq -r '.[0] | "\(.dev) \(.prefsrc)"')
# The installer reaches every node over SSH, this host included.
[ -f ~/.ssh/id_ed25519 ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519
cat ~/.ssh/id_ed25519.pub >> ~/.ssh/authorized_keys; chmod 700 ~/.ssh; chmod 600 ~/.ssh/authorized_keys; chmod go-w ~
sudo systemctl start ssh   # which may take a moment to answer
for try in $(seq 20); do ssh-keyscan -H "$addr" >> ~/.ssh/known_hosts 2>/dev/null && break; [ "$try" -lt 20 ]; sleep 1; done
# Docker's FORWARD policy is DROP, and strict reverse path filtering loses the machines' packets.
echo net.ipv4.conf.all.rp_filter=2 | sudo tee /etc/sysctl.d/90-virtax.conf >/dev/null; sudo sysctl -qp /etc/sysctl.d/90-virtax.conf   # also after a restart
sudo iptables -I FORWARD -s 10.64.0.0/10 -j ACCEPT; sudo iptables -I FORWARD -d 10.64.0.0/10 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
[ -f cluster.toml ] || ./virtax-install init --example single-node >/dev/null
sed -i "s/^version = \"latest\"/version = \"$version\"/; s/ubuntu@192\.0\.2\.10/$USER@$addr/; s/192\.0\.2\.10/$addr/g; s/^outside = .*/outside = \"$card\"/; s/^size = \"64GiB\"/size = \"${pool}GiB\"/" cluster.toml
./virtax-install up cluster.toml > install.log 2>&1 || { tail -30 install.log; exit 1; }
key=$(cat .virtax-state/api-key); [ -z "${GITHUB_ACTIONS:-}" ] || echo "::add-mask::$key"
(umask 077; printf 'export VIRTAX_API=%s VIRTAX_API_KEY=%s PATH=%s:$PATH\n' "$addr" "$key" "$HOME/.local/bin" > "$dir/virtax.env")
. "$dir/virtax.env"; for _ in $(seq 60); do [ "$(vx node list | grep -c alive)" -ge 2 ] && break; sleep 1; done; vx node list
