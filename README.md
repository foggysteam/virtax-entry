# transplant

Moves a running Docker container into a [virtax](https://virtax.dev) machine without restarting it. It is the same processes, with the same memory and the same open connections, but from then on in a microVM with a kernel of its own. There you can fork it, put it to sleep until somebody needs it, and take it back to an earlier moment, while its clients stay connected.

It is for whoever has a Postgres, a Redis or another service with memory and long connections in plain Docker, wants it in virtax, and does not want to plan a night for that. Nothing has to be prepared: the container was started by `docker run` or `docker compose up`, the image knows nothing about it, and clients keep the address and port that they have. In the move below no payment took longer than 0.50 seconds.

```
$ transplant move transplant-demo-db-1
   1.40s  machine transplant-demo-db-1-a77f9b at 10.64.0.2, kernel 6.18.66
  22.74s  files: 466 MiB while it runs
  23.59s  memory, round 1: 148 MiB, with a stop of 73 ms
          ...
  24.25s  memory, round 4: 8.8 MiB, with a stop of 61 ms
  25.29s  moved: 18 processes, held still for 492 ms
ok    the same Postgres, never restarted, now on the kernel of machine mch_df56b09706e04d3ae778
ok    psql is still in its open transaction: server process 100, transaction 1461
ok    and commits it: "written before the move"
ok    no connection broke, and no payment failed
ok    the shop had 26103 payments confirmed, and the database has exactly as many: none lost, none made twice

$ transplant sleep transplant-demo-db-1
   6.27s  transplant-demo-db-1 sleeps, after 6.3 s, with 1 connection open. The first packet that says anything wakes it
ok    psql asks something, which wakes it, and has its answer from server process 100 after 0.3 s
```

That is cut from [a run](https://github.com/foggysteam/virtax-entry/actions/runs/52262701401) of [the demo](demo/run.sh). A shop made 300 payments a second into this Postgres all the while.

```
              the Docker host                                   a virtax worker (the same server, or another one)

clients  -->  published port, bridge, address, as ever          +------------------------------------+
                     |                                          |  machine, with a kernel of its own |
                     |-- the original: silent after the move    |                                    |
                     |                                          |  the same processes, memory        |
                     `-- tunnel --------------------------------|  and connections                   |
                                                                +------------------------------------+
              the gate: one switch in the kernel                        ^
              that says which of the two is heard                       |
                                                                        |
clients  -->  an address of its own, once you want to be rid of the Docker host
```

## Try it

**On GitHub, without a server.** Fork this repository, open *Actions* and allow workflows there, choose *demo*, and press *Run workflow*. It installs a one-server virtax on the runner, builds everything and runs the demo, in 5 to 7 minutes.

**On a virtax node that has Docker** (x86-64), with `VIRTAX_API` and `VIRTAX_API_KEY` set or after `vx login`: `demo/run.sh`. It builds both programs with Docker into `out/`, and removes at the end what it made. `KEEP=1` leaves it running. Machines need the internet for the first move, which Docker's firewall denies them unless you allow it: see the two `iptables` lines in [`test/virtax-up.sh`](test/virtax-up.sh).

**On a server with Docker, into a virtax elsewhere.** The same command. That server needs `vx` and access to the cluster's API, `nft`, `ip`, `bridge` and `nsenter`, and nothing else of virtax: no KVM and no kernel module. Each move takes two of the cluster's public ports, which let in this one server, and which `transplant forget` gives back. So the cluster needs a range of them (`vx range list`).

**On an empty Ubuntu 26.04 server** with Docker, `jq` and `nftables`, that you can throw away, because virtax has no uninstall: `bash test/virtax-up.sh && . ~/virtax/virtax.env && demo/run.sh`

The demo is a compose stack with Postgres, a shop (Postgres's own `pgbench`, 8 connections, each opened once), and an open `psql`:

1. `psql` begins a transaction and leaves it open.
2. The database is forked straight out of Docker, where it goes on. All tables are dropped in the fork, and the live one keeps its own. The slowest payment meanwhile took 0.68 seconds in the slowest of three runs.
3. The database moves into a machine while the shop goes on. `psql` is still in its transaction, and commits it.
4. The shop closes. The payments that it had confirmed and those in the database are the same number.
5. The database sleeps, with `psql` connected. The next question from `psql` wakes it.
6. Somebody runs an `UPDATE` without a `WHERE`. The database goes back to the point before it, and the `psql` from step 1 is still connected.

## Use

All of it runs as root on the host where the container is, and root needs its own `vx login`, or `VIRTAX_API` and `VIRTAX_API_KEY` in its environment (`sudo -E`).

```sh
docker build -o out .                      # out/transplant and out/criu, two static files
transplant move NAME --rehearse            # everything but the last step, and then the original goes on
transplant move NAME                       # into a new machine
transplant fork NAME [FORK] --copies 3     # out of Docker or out of its machine, while it goes on where it is
                                           #   --point POINT: as it was then. --no-internet: it answers, and calls nobody
transplant point NAME [POINT]              # keep it as it is at this moment. transplant points NAME lists them
transplant back NAME POINT                 # and the moment before is kept as a point too
transplant sleep NAME                      # until somebody needs it. --after 10m: whenever it has had nothing to do for so long
transplant wake NAME                       # and stay awake
transplant open NAME --from ADDRESS        # an address of its own, beside the old one, for whom you name. --close takes it away
transplant leave NAME                      # once its clients use that: it needs this host for nothing any more
transplant status                          # who has each container's connection, by which way clients come, its points and forks
transplant watch --install                 # a service that keeps all this in order, also after this host or its Docker has started again
transplant recover                         # the same, once
transplant drop NAME FORK|POINT
transplant free NAME                       # ends the old copy in Docker, which still holds its memory
transplant forget NAME --yes               # its clients lose it: this host keeps nothing for it any more
```

A move gives up, and the original goes on, if the program would stand still for more than 30 seconds (`--held-still-at-most`). The first move makes a small disk that all machines start from. That takes 35 to 40 seconds, once.

After a move it is an ordinary virtax machine, and `docker exec` and `docker logs` do not reach the program any more: `vx machine logs MACHINE` shows what it prints, and `vx machine exec MACHINE` opens a shell beside it. Its files are in the machine too, so whatever backs up the old volume backs up the past.

### Without the old server

An open connection cannot be told to go on at another address. So after a move all clients still come in through the old host, and none of them has to know of it. That is for the change-over, and need not stay so:

1. `transplant open db --from 203.0.113.0/24` takes one of the cluster's public ports and prints its address. Both ways lead to the same program, so each client changes over whenever it suits you.
2. `transplant status` says who still comes by way of the old host, and with how many connections.
3. `transplant leave db` goes through once nobody has come that way for five minutes (`--quiet-for`), the container has called none of its neighbours there either, and each port that it published has its new address. Otherwise it says what is missing, and `--yes` overrules it. The container gets a network of its own in the machine, and runs on with its memory and with the connections that came straight there. The old host removes the old container, the gate and the tunnel. The volumes stay there, as they were at the move.

## What virtax makes of it

A container in Docker can be started and stopped. In a virtax machine it is something that can be copied and put away, memory and all. What transplant adds is that its clients can stay connected meanwhile, because the old host still stands between them and the machine.

**A fork of something that is in use.** virtax starts a machine from a point as often as you like. Such a fork wakes up in the middle of the original's life, with its open connections, its end of the tunnel and its key, and must not answer the original's clients. Two walls see to that before the fork itself has noticed anything. In the machine, the tunnel sends only from the original's address, which a fork does not have. And outside of it, virtax lets no fork send into the old host's tunnel (an `--egress` rule that only forks get). Then the agent in the fork sees that its address is new, throws the key away and gives it a network of its own. A container that is still in Docker can be forked as well: that is a move without the last step.

What it costs the original: its machine is held for a moment while virtax takes the point, and is slow until it has fetched again what it needs of its memory. On one server with 4 processors a client waited 0.65 seconds at most for a point, and 0.05 while forks started from it, in two runs ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52243382446), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52262063956)). In a cluster whose servers are themselves virtual machines in a virtual machine, where memory is far slower, it was 2.6 and 1.9 seconds at most in six runs (linked below). So transplant lets the forks start only once the original answers as before.

**Asleep, with its connections open.** virtax puts a machine away within seconds and wakes it in a fraction of one, and it can do the waking by itself when a new connection comes for a name that it serves. But a database has clients who stay connected for days. While it sleeps, the old host receives what comes for it. It answers those who only ask whether the other side is still there, as Docker's proxy does every 15 seconds. The first packet that says anything more wakes the machine, and is delivered.

**Back, at the same address.** A new machine starts from the point, with the address of the old one, so the tunnel still fits. But its TCP clock is back at the point too, and whoever heard from it since would drop its packets as old ones. So the agent moves the timestamps of all connections ahead by the time that is missing. Connections on which nothing was said since the point go on. On the others the two ends no longer agree on what was said, so both are told that it is over, and those clients connect again at once.

**On to other servers.** In a cluster virtax moves a running machine from one worker to another, and empties a worker for maintenance. The container's clients still come by way of the old host then, and nothing has to be told to it. One connection that was opened in Docker lasted through the move into virtax, four live moves, a drain, a point, forks and a sleep, in each of six runs ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52262735200), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52264256843), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52266526889), [4](https://github.com/foggysteam/virtax-entry/actions/runs/52268264983), [5](https://github.com/foggysteam/virtax-entry/actions/runs/52269860265), [6](https://github.com/foggysteam/virtax-entry/actions/runs/52271484071)). With them 1.7 million requests were answered, and none was lost or done twice. The longest that a client waited was 3.6 seconds, for one of virtax's own moves. The servers of that test are virtual machines in a virtual machine, so it says that this works, and little about how long it takes on real ones.

## How it works

CRIU can write down a process and make it again elsewhere. What is hard is to do that to a service that is in use, so that no client notices, and so that whatever fails on the way, exactly one copy goes on.

```
                          the original        the gate on the old host     the copy in the machine
until "pause"             runs, is heard      original                     -
pause, close, copy        stands still        nobody                       is being made
restore                   stands still        nobody                       runs, and is mute: its tunnel leads nowhere
commit (one nft -f)       stands still        the copy                     runs, and is still mute
release                   ends                the copy                     is heard
```

**One gate, one owner.** Each move has an nftables table on the old host that says who may be heard: the original, nobody, or the copy. Opening it for the copy is one atomic `nft -f`, the commit. Before it, whatever fails, the original goes on. After it, the original stays silent for good, with one exception: if the machine dies before the copy was heard, the original goes on after all. If the mover is killed, or fails and cannot clean up, a second process reads the owner from the kernel and ends the move in the right direction.

**And a second lock, in the machine.** A power cut takes the gate away, with everything else that this host's kernel knew. So the copy's tunnel has no other end at first. The last step, the release, notes on the machine's disk that the copy may speak, and only then gives the tunnel its other end. So `transplant recover` can ask the machine, even when this host remembers nothing: a copy that was never released was never heard, and may be thrown away.

**Packets wait instead of being lost.** While the gate is closed, the host has forgotten the container's hardware address and keeps asking for it, so packets for the container queue in the kernel. After the release the queue empties into a VXLAN tunnel to the machine, which is one more port of the container's own bridge. Docker's rules, the container's addresses and its MAC stay as they are.

**Shared memory goes in rounds too, and arrives where it stays.** CRIU leaves the memory that processes share for the pause, and for a database that is most of it. The kernel cannot say which of its pages were written: the marks go away with the process that wrote, and Postgres ends processes all the time. So one of my [eighteen patches](criu/) to CRIU compares the content, by a tag of 256 bits for each page that it has sent, made with a random key. Another writes these pages, in the machine, into the very memory that the restored processes will share. A third lets all processors walk the page tables at once, because a database with 20 connections is 25 processes that map the same memory. (Nobody has offered them to CRIU yet.)

**Files that are written while they are copied** go in passes, and in the last one only what changed. A file that is written through a mapping hides that, because only the first write changes its time stamp. So the mover finds such mappings and compares those files block by block. A database keeps its tables in files of 1 GiB, of which it writes a page here and there, so the kernel's own tracing tells which parts of a large file were written. And the copy gives way to the program: it keeps measuring how long a small write takes on that disk, and slows down when that is too long.

**The place in Docker stays taken.** After the move the original is still there, paused, so Docker keeps its address and its ports for it. When Docker or the host restarts, or after `transplant free`, a stand-in takes the place: a container that does nothing, with the same address, names and ports. If somebody starts the old copy again, or lets `docker compose` make a new one, `transplant watch` stops it, because its files are from before the move.

**The machine is a stock one**, with virtax's own guest kernel and a normal disk. If it stops and starts again, its memory is gone, as with any computer. The agent in it then starts the container from its files, by Docker's restart policy.

The code: [`internal/mover`](internal/mover) is the old host's side, [`internal/land`](internal/land) is process 1 and the agent in the machine, [`internal/mirror`](internal/mirror) copies files in passes, [`internal/ckpt`](internal/ckpt) fits a checkpoint to the other kernel.

## Measured

All of this ran on GitHub's standard runner, with virtax 0.1.24: 4 processors, which run Docker, virtax, the load and the machine all at once. There is a link to each run, which names its commit. Since the oldest of them, only the way in which a container gets a network of its own has changed, for forks and for `leave`, and the runs that test those are newer. (GitHub shows the log to whoever is signed in there.) To repeat one, fork this repository: *Actions*, *demo*, with the command as input. Tests that need more than one server say *cluster* or *outage* here, which is the second input: then the servers are virtual machines on the runner. That takes an Intel processor. If GitHub gives the run another one, it cancels itself at once, and has to be started again.

| Moved while in use | Stood still for | Longest wait of a client |
| - | - | - |
| Postgres 18: transactions, and one that stays open | 0.65 s | 0.75 s |
| Redis 8: pipelines, blocking pops, a subscriber | 0.34 s | 0.32 s |
| A WebSocket chat on Node 24 | 0.30 s | 0.32 s |
| A UDP service, asked 200 times a second | 0.34 s | 0.33 s |
| 96 MiB of shared memory, written by processes that end at once | 0.37 s | 0.98 s, of which its own work is a part: it reads all 32,768 pages |
| 2,000 open connections | 0.93 s | not measured |
| The demo's Postgres, with 300 payments a second | 0.49 s | 0.50 s |
| Postgres with 1 GiB in its shared buffers, 20 clients | 0.95 s | 0.98 s |

These are the slowest of three runs, each with a rehearsal and a move ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52237129488), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52235651681), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52237129208), and the demo: [1](https://github.com/foggysteam/virtax-entry/actions/runs/52262701401), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52264426001), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52264986235)). The commands are `python3 -u test/real.py`, `test/crowd.py`, `test/large.py` and `demo/run.sh`. "Stood still" is the last pause, and its clock begins before Docker is even asked to pause, so a client can wait for less than that. The rounds before it stop the program as well, for a moment each, and clients are answered in between: four times for 0.06 to 0.07 seconds in the move at the top of this page. The pause grows with the memory, because in it every shared page is compared once more, and the marks of all others are read: from 0.29 to 1.03 seconds for 1 GiB in the table below. No request was lost in any of them, and no connection broke.

**Between two real servers** the only numbers so far are from 27 December, with older code and without a log that you could open: two rented machines with 4 processors each. The demo's Postgres stood still for 0.69 seconds there, and one with 4 GiB in its shared buffers for 1.61.

| Killed or stopped | Tries | Exactly one copy answers, the right one, and nothing was lost or done twice | Repeat it with |
| - | - | - | - |
| Mover killed before and after each of the 12 steps, with and without its guard | [48](https://github.com/foggysteam/virtax-entry/actions/runs/52221988204) | 48 | `python3 -u test/chaos.py --steps` |
| Mover, guard, CRIU, agent or machine killed at a random moment | [45](https://github.com/foggysteam/virtax-entry/actions/runs/52221988204) and [90](https://github.com/foggysteam/virtax-entry/actions/runs/52242840425) | 135 | `python3 -u test/chaos.py --random 90` |
| Ctrl-C, a closed terminal, a service manager's stop | [60](https://github.com/foggysteam/virtax-entry/actions/runs/52242913028) | 60 | `python3 -u test/chaos.py --only stop --random 60` |
| `sleep`, `wake` and `back` killed at each step, and at random | [30](https://github.com/foggysteam/virtax-entry/actions/runs/52263413623) | 30 | `python3 -u test/nights.py` |
| `leave` killed at each step, and at random | [33](https://github.com/foggysteam/virtax-entry/actions/runs/52264656126) | 33 | `python3 -u test/leave.py --kills 22` |
| Power cut on the old server, at seven moments of a move ([three](https://github.com/foggysteam/virtax-entry/actions/runs/52222454840), [four](https://github.com/foggysteam/virtax-entry/actions/runs/52222459545)) | 7 | 7 | `python3 -u test/outage.py power`, with *outage* |

In the first three rows a small counter moves that keeps everything in memory, because that shows best what was lost or done twice. It answered 1.9 million requests meanwhile, and the longest that a client waited was 0.85 seconds. Some kills came too late or hit nothing: 18 of the 135 at random, 1 of the 60 stops, and 10 of the 30 in the fourth row. The test of `leave` does not record that.

**The pause against the memory of a program**, the middle of three moves each ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52237849550), `test/pause.py`):

| In memory | Stood still for | If all of it were copied in the pause |
| - | - | - |
| nothing | 0.29 s | 0.48 s |
| 256 MiB | 0.44 s | 3.5 s |
| 1 GiB | 1.03 s | 8.1 s |
| 1 GiB, and it writes 40 MiB a second | 1.08 s | |

**Other things that go wrong.** Nothing that a client had been told was lost in any of them.

- A step of the move fails, and in half of the tries so does cleaning up after it: in six tries the original went on four times and the copy twice, and a client waited 0.37 seconds at most ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52242913028), `test/unhappy.py`, also for the next two).
- The network to the machine is cut for 17 seconds. Just before the copy, the original goes on, and a client waits 4.1 seconds. Just after the commit, the copy goes on, after 17.2 seconds.
- The machine is killed after the commit, before the copy was heard: the original goes on, after 0.9 seconds.
- The old server restarts, or only its Docker, or the watcher is killed ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52263148987), `test/outage.py restart`): a client was answered again 1.1 seconds after Docker had restarted, and 39 seconds after the old server had started again, whether the container slept at that time or not. With the watcher killed while the container slept, the next request took 3.7 seconds.
- A compose stack with a web server and its database moves, sleeps, and goes through two restarts of the old server ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52221143205), `test/outage.py shop`).
- virtax's storage pool is short of room, or full ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52265650179), `test/full.py`): transplant refuses a point, a fork, a sleep and a way back within 0.7 seconds, and the program goes on. A move into a pool that is full gives up after 20 seconds, and the original goes on. Its clients waited 24 ms at most.

More tests: forks, points, sleep and rollback as such (`test/payoff.py`), and a stack whose machine is stopped, started and killed after the move (`test/stack.py`, both in [this run](https://github.com/foggysteam/virtax-entry/actions/runs/52262063956)). And a container that leaves, with Docker stopped behind it ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52262040081), `test/leave.py`).

**Which programs?** [`test/images.py`](test/images.py) takes 40 images as they come from Docker Hub, in Go, Java, C, C++, Rust, Erlang, .NET, Node, PHP, Ruby and Python, and moves each while a client goes on asking on one connection (for MySQL and MariaDB, on a new one each time). All 40 moved, 39 of them at the first try in this round. influxdb failed once and moved in the next run ([Limits](LIMITS.md#the-move)). The runs: [1](https://github.com/foggysteam/virtax-entry/actions/runs/52224552678), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52224923997), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52235649488), [4](https://github.com/foggysteam/virtax-entry/actions/runs/52225207347), [5](https://github.com/foggysteam/virtax-entry/actions/runs/52225691035), [6](https://github.com/foggysteam/virtax-entry/actions/runs/52225890625). Eight of the CRIU patches exist because of programs that could not move at first: whatever is built with a current Go, .NET, ClickHouse, CouchDB and Envoy.

## Limits

These decide whether it is for you. [LIMITS.md](LIMITS.md) has all that I know of.

- **There is no way back to Docker.** Once the commit is done, the container lives in its machine, and what it writes stays there. You can only go back to a point in virtax.
- **The old host stays in the path until the container [leaves](#without-the-old-server) it.** Until then, who comes that way cannot reach the container while the old host restarts. After it left, sleep, points and forks are virtax's own, which do not look after open connections.
- **The tunnel is not encrypted.** Memory and files always travel encrypted, with a key that reaches the machine through virtax. But what the container and its clients say to each other crosses between two servers in plain VXLAN. Use a network that you trust, or let the clients speak TLS.
- **Not everything can move.** It refuses, and says why: privileged containers and those with `CAP_NET_ADMIN`, devices, a terminal (`-t`), a network, processes or IPC shared with the host or another container, IPv6, user namespaces, cgroup v1, and volumes that another running container uses.
- **More than 4 GiB of memory is untested**, and so are real hardware (every server in the tests was a virtual machine itself), arm64, and hosts other than Ubuntu 26.04.
- **In the cluster test two moved programs crashed, and a third stopped answering**, while forks of them were made or just after. The same happened to virtax machines that transplant had never touched, in the same kind of cluster, whose servers are virtual machines in a virtual machine. So I think that it was those, but I have [not proven it](LIMITS.md#forks-sleep-and-going-back).
- **A fork is alone, but not harmless.** It cannot reach the other containers of its stack. But it has all that the program had in its memory, and the internet unless you say `--no-internet`: a worker that was about to send an invoice sends it again from each fork.

## What is new, and what is not

New here, and all written during the hackathon (25 December 2026 to 2 January 2027): everything in this repository, which is the mover, the gate and its recovery, the agent, the file copy, the eighteen CRIU patches, the tests and the demo. None of it existed before.

Moving a process with [CRIU](https://criu.org/Main_Page) is not new. Containers have been moved between ordinary hosts with it, open TCP connections included ([a paper on that](https://zenodo.org/records/11637685), [a project](https://github.com/nadecancode/live-container-migration)). Neither is live migration of a virtual machine, which virtax does by itself. Virtuozzo has patents from 2020 on moving a running process from a host into a virtual machine on it, sockets included ([1](https://patents.google.com/patent/US11567794B1/en), [2](https://patents.google.com/patent/US11977910B1/en), [3](https://patents.google.com/patent/US12001877B1/en)). They describe it for one host, whose memory pages are handed to the guest. transplant copies everything, so the machine can be on another server. What I looked for and have not found is a tool that anybody can run which does it: from a live container on a plain Docker host into a microVM with another kernel, with its connections, and with a way back at every moment before the commit.

Used, and not mine:

- [CRIU](https://github.com/checkpoint-restore/criu) 4.3.1, GPL-2.0-only. It is not in this repository: the [Dockerfile](Dockerfile) builds it from its own source at a fixed commit. My patches to it are in [`criu/`](criu/) under the same licence, whose text is [there](criu/COPYING). transplant only runs it as a separate program.
- [runc](https://github.com/opencontainers/runc) (Apache-2.0), from Ubuntu's packages, inside the machine.
- [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) (BSD-3-Clause), the only library.
- [virtax](https://github.com/boxd-sh/virtax), through its `vx` program.

Everything else here is under the [MIT licence](LICENSE).
