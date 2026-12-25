#!/bin/bash
# On the landing machine: same network identity in its own netns, then the processes. $1 = the old host's address.
set -e; m=/root/move; host=$1; read -r cidr gw mac < $m/net; gwmac=$(cat $m/gwmac)
runc delete -f moved >/dev/null 2>&1 || true; ip netns del ctr 2>/dev/null || true; ip link del vx0 2>/dev/null || true
nic=$(ip -o route get "$host" | sed -n 's/.* dev \([^ ]*\).*/\1/p')
ip netns add ctr; ip link add vx0 type vxlan id 42 remote "$host" dstport 4789 srcport 4789 4790 dev "$nic" nolearning; ip link set vx0 netns ctr name eth0
ip -n ctr link set lo up; ip -n ctr link set eth0 address "$mac" mtu 1400 up; ip -n ctr addr add "$cidr" dev eth0
ip -n ctr neigh replace "$gw" lladdr "$gwmac" dev eth0 nud permanent; ip -n ctr route add default via "$gw"
jq --arg r $m/rootfs --arg m $m '.root.path=$r | .hooks=null | del(.process.apparmorProfile)
  | (.linux.namespaces[]|select(.type=="network")).path="/run/netns/ctr"
  | .mounts |= map(if .type=="bind" then .source=$m+"/binds"+.destination else . end)' $m/config.json > $m/bundle.json
mountpoint -q /sys/fs/cgroup || { mkdir -p /sys/fs/cgroup; mount -t cgroup2 cgroup2 /sys/fs/cgroup; }
# The container keeps its cgroup path. Each folder above it passes on the controllers this kernel has.
cg=$(jq -r .linux.cgroupsPath $m/bundle.json); p=/sys/fs/cgroup
for d in "" $(dirname "$cg" | tr / " "); do p=$p${d:+/$d}; mkdir -p $p; for c in $(cat $p/cgroup.controllers); do echo "+$c" > $p/cgroup.subtree_control 2>/dev/null || true; done; done
# Docker mounts volumes as slaves, and a slave needs a shared mount to belong to.
mountpoint -q $m/binds || { mount --bind $m/binds $m/binds; mount --make-shared $m/binds; }
mkdir -p $m/bundle; cp $m/bundle.json $m/bundle/config.json
cd $m/bundle; runc --log $m/runc.log restore -d --tcp-established --ext-unix-sk --file-locks --manage-cgroups-mode soft --image-path $m/img --work-path $m/work moved </dev/null >$m/out.log 2>&1 \
  || { cat $m/runc.log $m/out.log | tail -5; grep -aE 'Error' $m/work/restore.log | tail -15; grep -aE 'external|ext mount|77:' $m/work/restore.log | head -20; exit 1; }
runc list
