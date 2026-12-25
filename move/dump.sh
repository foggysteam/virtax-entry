#!/bin/bash
# On the old host. Freezes the container and writes its state. The original is left stopped, not killed.
set -e; c=$1; id=$(docker inspect -f '{{.Id}}' $c); pid=$(docker inspect -f '{{.State.Pid}}' $c)
b=$(find /run -name config.json -path "*$id*" -print -quit); d=/root/move; rm -rf $d; mkdir -p $d/img; cp $b $d/config.json
root=$(jq -r .root.path $b); case $root in /*) ;; *) root=$(dirname $b)/$root;; esac
ext=(); while read -r dst; do ext+=(--external "mnt[$dst]:$dst"); done < <(jq -r '.mounts[]|select(.type=="bind")|.destination' $b)
while read -r p; do [ -e "/proc/$pid/root$p" ] && [ ! -d "/proc/$pid/root$p" ] && ext+=(--external "mnt[$p]:/dev/null"); done < <(jq -r '.linux.maskedPaths[]' $b) || true
criu dump -t $pid -D $d/img -o dump.log -v4 --leave-stopped --tcp-established --ext-unix-sk --file-locks --shell-job --manage-cgroups=soft \
  --root "$root" --external "net[$(stat -Lc %i /proc/$pid/ns/net)]:extRootNetNS" "${ext[@]}" || { grep -aE 'Error|Warn' $d/img/dump.log | tail -15; exit 1; }
for i in 0 1 2; do readlink /proc/$pid/fd/$i; done | jq -R . | jq -s . > $d/img/descriptors.json
jq -n --arg ip "$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}/{{.IPPrefixLen}} {{.Gateway}} {{.MacAddress}}{{end}}' $c)" '$ip' -r > $d/net
du -sh $d/img | cut -f1; cat $d/net
