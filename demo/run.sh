#!/usr/bin/env bash
# Moves a Postgres that is in use from Docker into a virtax machine. Then forks it, puts it to sleep, and undoes a mistake.
# Run it on a server that has Docker and vx, be it a virtax worker or not:  demo/run.sh
# It removes what it made at the end, but not with KEEP=1. Every check prints ok or FAIL, and one FAIL makes it exit with 1.
set -euo pipefail
cd "$(dirname "$0")/.."

if [ "$(id -u)" != 0 ]; then
  # Root needs to know how you reach virtax. It goes through a pipe, because every user can read a command line.
  { for v in VIRTAX_API VIRTAX_API_KEY KEEP; do [ -z "${!v:-}" ] || printf 'export %s=%q\n' "$v" "${!v}"; done
    printf 'export PATH=%q XDG_CONFIG_HOME=%q\n' "$PATH" "${XDG_CONFIG_HOME:-$HOME/.config}"
  } | sudo bash -c '. /dev/stdin; exec bash "$0" </dev/null' "$PWD/demo/run.sh"
  exit
fi
for p in docker vx jq nft ip; do command -v $p >/dev/null || { echo "needs $p"; exit 2; }; done
docker compose version >/dev/null || { echo "needs docker compose"; exit 2; }
vx node list >/dev/null || { echo "vx cannot reach virtax: set VIRTAX_API and VIRTAX_API_KEY, or sign in with vx login"; exit 2; }

export PGPASSWORD; PGPASSWORD=$(head -c 12 /dev/urandom | base64 | tr -d '/+=')
compose=(docker compose -f demo/compose.yaml) db=transplant-demo-db-1 here="127.0.0.1 54320"
work=$(mktemp -d) failed=0 machine='' fork='' points=() tail=''
PATH=$PWD/out:$PATH

title() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
run() { printf '\033[36m$ %s\033[0m\n' "$*" >&2; "$@"; }
check() { # TEXT TEST...
  local text=$1; shift
  if "$@"; then printf '\033[32mok\033[0m    %s\n' "$text"; else printf '\033[31mFAIL\033[0m  %s\n' "$text"; failed=1; fi
}
now() { echo $((${EPOCHREALTIME/[.,]/} / 1000)); } # in ms. Not every date knows %3N
since() { awk -v ms=$(($(now) - $1)) 'BEGIN { printf "%.1f s", ms / 1000 }'; }
ask() { docker exec transplant-demo-you-1 psql -qAtX "host=$1 port=$2" -c "$3"; } # one question, on a connection of its own
session() { echo "$1" >&"${psql[1]}"; read -r -t 30 REPLY <&"${psql[0]}" || REPLY="no answer"; } # on the one that stays open
shop() { docker logs -f --since 0s transplant-demo-shop-1 2>&1 | sed -u 's/^/      shop | /' & tail=$!; }
quiet() { [ -z "$tail" ] || { pkill -P $$ -f 'docker logs -f' || true; wait $tail 2>/dev/null || true; tail=''; }; }
capture() { # NAME: a point, which is the machine's memory and disk at one instant
  point=$(run vx machine capture "$machine" --name "$1" --json | jq -r .id); points+=("$point"); vx point wait "$point" >/dev/null
}
start() { # NAME [:ADDRESS]: a machine that goes on from the point
  local boot disk network
  network=$(vx network list --json | jq -r '.networks[] | select(.name == "transplant") | .id')
  boot=$(vx point get "$point" --json | jq -r '.disks[] | select(.name == "boot") | .disk')
  disk=$(run vx disk copy "$boot" --name "$1" --json | jq -r .id); vx disk wait "$disk" >/dev/null
  run vx machine create "$disk" --point "$point" --name "$1" --net "eth0=$network${2:-}" --wait --json | jq -r .id
}
ways() { vx port list --machine "$1" --json | jq -r '.ports[] | "\(.id) \(.to.port)"'; } # the public ports that lead to it
at() { # MACHINE PORT: where this host reaches it. Only a virtax worker has a route to machines. Others take a public port
  local address; address=$(vx machine get "$1" --json | jq -r '[.. | .address? | strings][0] | sub("/.*"; "")')
  if ip route get "$address" | grep -q ' dev virtax'; then echo "$address $2"; return; fi
  read -r range from < <(vx port list --machine "$machine" --json | jq -r '.ports[0] | "\(.range) \(.from[0])"') # as the move took it
  run vx port allocate "$range" tcp --to "$1:eth0:$2" --from "$from" --json | jq -r '"\(.address) \(.port)"'
}
gone() { [ -z "$1" ] || { vx machine stop "$1" --force --wait; vx machine remove "$1" --disks all; } >/dev/null 2>&1; }
clean() {
  local code=$?; trap - EXIT; set +e; quiet; [ -z "${psql_PID:-}" ] || kill "$psql_PID" 2>/dev/null
  if [ -n "${KEEP:-}" ]; then
    printf '%s\n' "It goes on running. To end it:" "  vx machine stop $machine --force --wait; vx machine remove $machine --disks all; vx point remove ${points[*]}" \
      "  out/transplant forget $db; PGPASSWORD=x docker compose -f demo/compose.yaml down -v"
    exit $code
  fi
  [ -z "$fork" ] || ways "$fork" | while read -r id _; do vx port release "$id" >/dev/null; done
  gone "$fork"; gone "$machine"; for p in "${points[@]}"; do vx point remove "$p" >/dev/null 2>&1; done
  transplant forget $db >/dev/null 2>&1; "${compose[@]}" down -v --timeout 1 >/dev/null 2>&1; rm -rf "$work"
  exit $code
}

if [ ! -x out/transplant ] || [ ! -x out/criu ]; then title "Building transplant and its CRIU"; run docker build -q -o out .; fi
trap clean EXIT
trap 'exit 130' INT TERM

title "1. An ordinary docker compose stack: a Postgres, and a shop that pays into it 300 times a second"
transplant forget $db >/dev/null 2>&1 || true; "${compose[@]}" down -v --timeout 1 >/dev/null 2>&1 || true # of an earlier KEEP=1
run "${compose[@]}" --progress quiet up -d --wait
"${compose[@]}" ps --format 'table {{.Service}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}'
until grep -q 'progress: [2-9]' < <(docker logs transplant-demo-shop-1 2>&1); do sleep 0.3; done
life="SELECT format('running since %s, on kernel %s', pg_postmaster_start_time()::timestamp(0), trim(e'\n' FROM pg_read_file('/proc/sys/kernel/osrelease')))"
before=$(ask $here "$life"); echo "db    $before"
coproc psql { docker exec -i transplant-demo-you-1 psql -qAtX "host=127.0.0.1 port=54320" 2>&1; }
session "BEGIN; CREATE TABLE note (words text); INSERT INTO note VALUES ('written before the move'); SELECT format('server process %s, transaction %s', pg_backend_pid(), pg_current_xact_id());"
mine=$REPLY; echo "psql  has a transaction open: $mine"

title "2. A rehearsal: all of a move but the last step, and then the original goes on"
rehearsal=$(date +%s)
run transplant move $db --rehearse

title "3. The move into a virtax machine, while the shop goes on paying"
began=$(date +%s); shop
run transplant move $db --json >"$work/move.json"
sleep 2; quiet; ended=$(date +%s)
machine=$(jq -r .machine "$work/move.json") address=$(jq -r .address "$work/move.json")
after=$(ask $here "$life"); echo "db    $after"
check "the same Postgres, never restarted, now on the kernel of machine $machine" [ "${before%, on*}" = "${after%, on*}" -a "${before#*kernel }" != "${after#*kernel }" ]
session "SELECT format('server process %s, transaction %s', pg_backend_pid(), pg_current_xact_id());"
check "psql is still in its open transaction: $REPLY" [ "$REPLY" = "$mine" ]
session "COMMIT; SELECT words FROM note;"
check "and commits it: \"$REPLY\"" [ "$REPLY" = "written before the move" ]

title "4. A fork: a second database with the same memory, while the first goes on"
forked=$(date +%s)
capture demo-live
t=$(now); fork=$(start demo-fork)
where=$(at "$fork" 5432)
until said=$(ask $where "$life" 2>/dev/null); do sleep 0.1; [ $(($(now) - t)) -lt 30000 ] || break; done
check "the fork answers at ${where% *} after $(since "$t"): $said" [ "$said" = "$after" ]
# The fork has the shop's sessions in its memory too, some in the middle of a payment, but nobody is at their other end.
ask $where "SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()" >/dev/null
sum="SELECT (SELECT sum(abalance) FROM pgbench_accounts) = (SELECT sum(delta) FROM pgbench_history)"
check "its books balance: every payment is there with both its sides" [ "$(ask $where "$sum")" = t ]
run ask $where "DROP TABLE pgbench_accounts, pgbench_history" 2>/dev/null
check "all accounts are dropped in the fork, and the live database has its 500000" [ "$(ask $where "SELECT count(*) FROM pg_tables WHERE tablename = 'pgbench_accounts'") $(ask $here "SELECT count(*) FROM pgbench_accounts")" = "0 500000" ]
ways "$fork" | while read -r id _; do vx port release "$id" >/dev/null; done; gone "$fork"; fork=''

asleep=$(date +%s)
title "5. Sleep: the live database uses no processor and no memory for 3 seconds, with its connections open"
shop
t=$(now); run vx machine hibernate "$machine" --wait >/dev/null; down=$(since "$t"); sleep 3
t=$(now); run vx machine wake "$machine" --wait >/dev/null; up=$(since "$t"); sleep 2; quiet
session "SELECT format('server process %s', pg_backend_pid());"
check "asleep after $down, awake after $up, and the psql from before the move still talks to $REPLY" [ "$REPLY" = "${mine%, *}" ]

title "6. The shop closes: does its own count agree with the database's?"
docker kill -s ALRM transplant-demo-shop-1 >/dev/null || true # what pgbench waits for to end
code=$(timeout 30 docker wait transplant-demo-shop-1 || true); docker logs transplant-demo-shop-1 >"$work/shop" 2>&1
paid=$(sed -n 's/^number of transactions actually processed: \([0-9]*\).*/\1/p' "$work/shop")
grep -E '^number of (clients|transactions actually|failed)' "$work/shop" | sed 's/^/      shop | /' || true
check "no connection broke, and no payment failed" eval '[ "$code" = 0 ] && grep -q "^number of failed transactions: 0 " "$work/shop"'
check "the shop had $paid payments confirmed, and the database has exactly as many: none lost, none made twice" [ "$(ask $here "SELECT count(*) FROM pgbench_history")" = "$paid" ]
check "the books balance" [ "$(ask $here "$sum")" = t ]
docker cp -q transplant-demo-shop-1:/tmp - | tar -xC "$work"
slowest() { cat "$work"/tmp/payments* | awk -v from="$1" -v to="$2" '$5 >= from && $5 < to && $3 > most { most = $3 } END { printf "%.2f s", most / 1e6 }'; }
echo "      the slowest payment, from when it was due:"
echo "        $(slowest "$rehearsal" "$began") during the rehearsal"
echo "        $(slowest "$began" "$ended") while the database moved"
echo "        $(slowest "$forked" "$asleep") while the fork ran beside it, on the same processors"
echo "      the database stood still for $(jq '.held_ms / 1000 * 100 | round / 100' "$work/move.json") s"
echo "      of that, in ms: $(jq -r '[.steps[] | select(.name | IN("pause", "close", "copy", "restore", "commit", "release")) | "\(.name) \(.ms | round)"] | join(", ")' "$work/move.json")"

title "7. A mistake, and back: UPDATE without WHERE"
total="SELECT sum(abs(abalance)) FROM pgbench_accounts"; money=$(ask $here "$total")
capture demo-before-the-mistake
run ask $here "UPDATE pgbench_accounts SET abalance = 0"
echo "db    all accounts together: $(ask $here "$total"), before it was $money"
lead=$(ways "$machine")
t=$(now); gone "$machine"; machine=$(start demo-back ":$address")
while read -r id port; do [ -z "$id" ] || run vx port route "$id" --to "$machine:eth0:$port" >/dev/null; done <<<"$lead"
until said=$(ask $here "$total" 2>/dev/null); do sleep 0.1; [ $(($(now) - t)) -lt 30000 ] || break; done
check "rolled back in $(since "$t"): all accounts together: $said, at the same address and port" [ "$said" = "$money" ]
t=$(now); session "SELECT format('server process %s', pg_backend_pid());"
check "and the psql from before the move still talks to $REPLY, after $(since "$t")" [ "$REPLY" = "${mine%, *}" ]
check "the shop can open again, and finds db by its name" eval '"${compose[@]}" run --rm --no-deps -T shop pgbench -n -c 8 -t 25 2>/dev/null | grep "processed: 200/200" >/dev/null'

title "$([ $failed = 0 ] && echo "All as it should be" || echo "Something above is not as it should be")"
echo "transplant kept one disk that it made, for later moves (vx disk list), and the network named transplant."
exit $failed
