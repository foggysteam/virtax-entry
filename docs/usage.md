# Usage

[Try it](#try-it) · [Commands](#commands) · [After a move](#after-a-move) · [Docker Compose](#docker-compose) · [Without the old server](#without-the-old-server) · [The demo](#the-demo)

## Try it

**On GitHub, without a server.** Fork this repository, open *Actions* and allow workflows there, choose *demo*, and press *Run workflow*. It installs a one-server virtax on the runner, builds everything and runs the demo, in 5 to 7 minutes.

**On a virtax node that has Docker** (x86-64), with `VIRTAX_API` and `VIRTAX_API_KEY` set or after `vx login`: `demo/run.sh`. It builds both programs with Docker into `out/`, and removes at the end what it made. `KEEP=1` leaves it running. Machines need the internet for the first move, which Docker's firewall denies them unless you allow it: see the two `iptables` lines in [`test/virtax-up.sh`](../test/virtax-up.sh).

**On a server with Docker, into a virtax elsewhere.** The same command. That server needs `vx` and access to the cluster's API, `nft`, `ip`, `bridge` and `nsenter`, and nothing else of virtax: no KVM and no kernel module. Each move takes two of the cluster's public ports, which let in this one server, and which `transplant forget` gives back. So the cluster needs a range of them (`vx range list`).

**On an empty Ubuntu 26.04 server** with Docker, `jq` and `nftables`, that you can throw away, because virtax has no uninstall: `bash test/virtax-up.sh && . ~/virtax/virtax.env && demo/run.sh`

## Commands

All of it runs as root on the host where the container is. Root needs its own `vx login`, or `VIRTAX_API` and `VIRTAX_API_KEY` in its environment (`sudo -E`).

Build it first: `docker build -o out .` makes `out/transplant` and `out/criu`, two static files. Each command below begins with `transplant`.

| Command | What it does |
| - | - |
| `move NAME --rehearse` | Everything but the last step. Then the original goes on |
| `move NAME` | Moves it into a new machine |
| `fork NAME [FORK] --copies 3` | Makes forks, out of Docker or out of its machine, while it goes on where it is. `--point POINT`: as it was then. `--no-internet`: they answer, and call nobody |
| `point NAME [POINT]` | Keeps it as it is at this moment. `points NAME` lists them |
| `back NAME POINT` | Goes back to that moment. The one before is kept as a point too |
| `sleep NAME` | Sleeps until somebody needs it. `--after 10m`: whenever it has had nothing to do for so long |
| `wake NAME` | Wakes it, and it stays awake |
| `open NAME --from ADDRESS` | Gives it an address of its own beside the old one, for whom you name. `--close` takes it away |
| `leave NAME` | Once its clients use that address: it needs this host for nothing any more |
| `status` | Shows who has each container's connection, by which way clients come, its points and its forks |
| `watch --install` | A service that keeps all this in order, also after this host or its Docker has started again |
| `recover` | The same, once. `recover NAME --original`: for a move that cannot end, because its machine will never run again. The original goes on with what it had when it was stopped. It refuses while virtax says that the machine runs, or the machine answers. If virtax cannot be asked, it wants `--yes` as well |
| `drop NAME FORK\|POINT` | Removes a fork or a point |
| `free NAME` | Ends the old copy in Docker, which still holds its memory |
| `forget NAME --yes` | This host keeps nothing for it any more, and its clients lose it |

A move gives up, and the original goes on, if the copy does not run 30 seconds after the program was stopped (`--held-still-at-most`). The first move makes a small disk that all machines start from. That takes 35 to 40 seconds, once.

## After a move

After a move it is an ordinary virtax machine, and `docker exec` and `docker logs` do not reach the program any more: `vx machine logs MACHINE` shows what it prints, and `vx machine exec MACHINE` opens a shell beside it. Its files are in the machine too, so whatever backs up the old volume backs up the past.

## Docker Compose

`docker compose` does not know of the move. So before its next `down` or `up`, say in the compose file that this service has moved. Then compose leaves it alone, and the others go on finding it by its name:

```yaml
services:
  db: {profiles: [moved]}
  web: {depends_on: {db: {condition: service_healthy, required: false}}}   # if it waits for db
```

## Without the old server

An open connection cannot be told to go on at another address. So after a move all clients still come in through the old host, and none of them has to know of it. That is for the change-over, and need not stay so:

1. `transplant open db --from 203.0.113.0/24` takes one of the cluster's public ports and prints its address. Both ways lead to the same program, so each client changes over whenever it suits you.
2. `transplant status` says who still comes by way of the old host, and with how many connections.
3. `transplant leave db` goes through once nobody has come that way for five minutes (`--quiet-for`), the container has called none of its neighbours there either, and each port that it published has its new address. Otherwise it says what is missing, and `--yes` overrules it. The container gets a network of its own in the machine, and runs on with its memory and with the connections that came straight there. The old host removes the old container, the gate and the tunnel. The volumes stay there, as they were at the move.

## The demo

[`demo/run.sh`](../demo/run.sh) is a compose stack with Postgres, a shop (Postgres's own `pgbench`, 8 connections, each opened once), and an open `psql`:

1. `psql` begins a transaction and leaves it open.
2. The database is forked straight out of Docker, where it goes on. All tables are dropped in the fork, and the live one keeps its own. The slowest payment meanwhile took 1.07 seconds in the slowest of three runs.
3. The database moves into a machine while the shop goes on. `psql` is still in its transaction, and commits it.
4. The shop closes. The payments that it had confirmed and those in the database are the same number.
5. The database sleeps, with `psql` connected. The next question from `psql` wakes it.
6. Somebody runs an `UPDATE` without a `WHERE`. The database goes back to the point before it, and the `psql` from step 1 is still connected.

This is what the move and the sleep look like, cut from [a run](https://github.com/foggysteam/virtax-entry/actions/runs/52391194100):

```
$ transplant move transplant-demo-db-1
   1.50s  machine transplant-demo-db-1-9c047c at 10.127.238.240, kernel 6.18.66
  14.57s  files: 463 MiB while it runs
  15.46s  memory, round 1: 145 MiB, with a stop of 71 ms
          ...
  15.89s  memory, round 4: 8.0 MiB, with a stop of 60 ms
  16.97s  moved: 18 processes, held still for 509 ms
ok    the same Postgres, never restarted, now on the kernel of machine mch_4a310b3539060716689f
ok    psql is still in its open transaction: server process 101, transaction 1502
ok    and commits it: "written before the move"
ok    no connection broke, and no payment failed
ok    the shop had 21484 payments confirmed, and the database has exactly as many: none lost, none made twice

$ transplant sleep transplant-demo-db-1
   6.23s  transplant-demo-db-1 sleeps, after 6.2 s, with 1 connection open. The first packet that says anything wakes it
ok    psql asks something, which wakes it, and has its answer from server process 101 after 0.3 s
```
