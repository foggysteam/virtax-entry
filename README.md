# transplant

Moves a running Docker container into a [virtax](https://virtax.dev) machine without stopping it. It is the same processes, with the same memory and the same open connections, but from then on in a microVM with a kernel of its own. There you can fork it, put it to sleep until somebody needs it, and take it back to an earlier moment, while its clients stay connected.

Nothing has to be prepared. The container was started by plain `docker run` or `docker compose up`, the image knows nothing about it, and clients keep the address and port that they have. Docker and virtax can be on one server or on two. If you want to be rid of the old one, the container gets an address of its own, and [leaves](#without-the-old-server) once its clients use that.

```
$ transplant move transplant-demo-db-1
   2.20s  machine transplant-demo-db-1-8cff75, kernel 6.18.66
  15.04s  files: 458 MiB while it runs
  17.78s  memory, round 1: 132 MiB, with a stop of 264 ms
          ...
  18.73s  memory, round 5: 8.3 MiB, with a stop of 96 ms
  19.63s  moved: 18 processes, held still for 690 ms
ok    the same Postgres, never restarted, now on the kernel of machine mch_2697e23262ec17803ce0
ok    psql is still in its open transaction: server process 100, transaction 1520
ok    and commits it: "written before the move"
ok    no connection broke, and no payment failed
ok    the shop had 12971 payments confirmed, and the database has exactly as many: none lost, none made twice

$ transplant sleep transplant-demo-db-1
   2.68s  transplant-demo-db-1 sleeps, after 2.6 s, with 1 connection open. The first packet that says anything wakes it
ok    psql asks something, which wakes it, and has its answer from server process 100 after 0.3 s
```

That is cut from a run of [the demo](demo/run.sh) between two servers. A shop made 300 payments a second into this Postgres all the while.

## Try it

**On GitHub, without a server.** Fork this repository, open *Actions* and allow workflows there, choose *demo*, and press *Run workflow*. It installs a one-server virtax on the runner, builds everything and runs the demo, in 5 to 7 minutes.

**On a virtax node that has Docker** (x86-64), with `VIRTAX_API` and `VIRTAX_API_KEY` set or after `vx login`:

```sh
demo/run.sh
```

It builds both programs with Docker into `out/`, and removes at the end what it made. `KEEP=1 demo/run.sh` leaves it running, so that you can look around. Machines need the internet for the first move. Docker's firewall denies them that unless you allow it: virtax's installer warns of it, and the two `iptables` lines in [`test/virtax-up.sh`](test/virtax-up.sh) do it.

**On a server with Docker, into a virtax elsewhere.** The same command. The server with Docker needs `vx` and access to the cluster's API, and `nft`, `ip`, `bridge` and `nsenter`, of which Ubuntu's server has all, and nothing else of virtax: no KVM and no kernel module. It reaches the machine through two of the cluster's public ports, which transplant takes for the move and which let in this one server. So the cluster needs a range of them (`vx range list`), and gives back when its machine is forgotten. If virtax sees your server at another address than its own, as behind NAT, add `--as ADDRESS`.

**On an empty Ubuntu 26.04 server** with Docker, `jq` and `nftables`, that you can throw away, because virtax has no uninstall: `bash test/virtax-up.sh && . ~/virtax/virtax.env && demo/run.sh`

The demo is a compose stack with Postgres, a shop that makes 300 payments a second into it (Postgres's own `pgbench`, 8 connections, each opened once), and an open `psql`:

1. `psql` begins a transaction and leaves it open.
2. The database is forked straight out of Docker, where it goes on. All tables are dropped in the fork, and the live one keeps its own.
3. The database moves into a machine while the shop goes on. `psql` is still in its transaction, and commits it.
4. The shop closes. The payments that it had confirmed and those in the database are the same number.
5. The database sleeps, with `psql` connected. The next question from `psql` wakes it.
6. Somebody runs an `UPDATE` without a `WHERE`. The database goes back to the point before it, and the `psql` from step 1 is still connected.

## Use

All of it runs as root on the host where the container is, and root needs its own `vx login`, or `VIRTAX_API` and `VIRTAX_API_KEY` in its environment (`sudo -E`).

```sh
docker build -o out .                      # out/transplant and out/criu, two static files
transplant move NAME --rehearse            # everything but the last step. It stops the program about as long as a move, and then the original goes on
transplant move NAME                       # into a new machine
transplant fork NAME [FORK] --copies 3     # out of Docker or out of its machine, while it goes on where it is. --point POINT: as it was then
transplant point NAME [POINT]              # keep it as it is at this moment. transplant points NAME lists them
transplant back NAME POINT                 # and the moment before is kept as a point too
transplant sleep NAME                      # until somebody needs it. --after 10m: from now on, whenever it has had nothing to do for so long
transplant wake NAME                       # and stay awake
transplant open NAME --from ADDRESS        # an address of its own on the new server, beside the old one, for whom you name
transplant leave NAME                      # once its clients use that: it needs this host for nothing any more
transplant status                          # who has each container's connection now, by which way clients come, its points and its forks
transplant watch --install                 # a service that keeps all this in order, also after this host or its Docker has started again
transplant recover                         # the same, once
transplant drop NAME FORK|POINT
transplant free NAME                       # ends the old copy in Docker, which still holds its memory
transplant forget NAME --yes               # its clients lose it: this host does not lead to its machine any more, and keeps nothing for it
```

A move gives up, and the original goes on, if the program would stand still for more than 30 seconds. `--held-still-at-most 5s` sets another limit. The first move makes a small disk that all machines start from (Ubuntu with `runc`, CRIU and transplant). That takes 35 to 40 seconds, once.

After a move it is an ordinary virtax machine, and `docker exec` and `docker logs` do not reach the program any more. `vx machine logs MACHINE` shows what it prints, and `vx machine exec MACHINE` opens a shell beside it. Its files are in the machine too: whatever backs up the old volume backs up the past.

A fork of a database remembers the sessions of the original's clients, who will never speak to it. End those first (`pg_terminate_backend`), or their locks stay.

### Without the old server

An open connection cannot be told to go on at another address. So after a move all clients still come in through the old host, and none of them has to know of it. That is for the change-over, and need not stay so:

1. `transplant open db --from 203.0.113.0/24` takes one of the cluster's public ports and prints its address. Both ways lead to the same program, so each client changes over whenever it suits you.
2. `transplant status` says who still comes by way of the old host, and with how many connections.
3. `transplant leave db` refuses as long as somebody does, or nobody could reach the container afterwards, unless you say `--yes`. Then the container gets a network of its own in the machine, while it runs on with its memory and with the connections that came straight there. The old host removes the old container, the gate and the tunnel, and nothing needs that host any more. The volumes stay there, as they were at the move.

## What virtax makes of it

A container in Docker can be started and stopped. In a virtax machine it is something that can be copied and put away, memory and all. What transplant adds is that its clients can stay connected meanwhile, because the old host still stands between them and the machine.

**A fork of something that is in use.** virtax starts a machine from a point as often as you like. A fork wakes up in the middle of the original's life: with its open connections, its tunnel to the old host and its key. Three walls keep it from answering the original's clients before it has noticed that: its tunnel sends only from the original's address, which a fork does not have, virtax lets a machine only answer those who wrote to it first, and the old host takes tunnel packets from one machine only. Then the agent in the fork notices that its address is new, throws the key away and gives it a network of its own. Its published ports answer at an address that `transplant fork` prints, and it reaches the internet. A container that is still in Docker can be forked as well. That is a move without the last step, and the original goes on where it is.

**Asleep, with its connections open.** virtax puts a machine away within seconds and wakes it in a fraction of one, and it can do the waking by itself when a new connection comes for a name that it serves. But a database has clients who stay connected for days. While it sleeps, the old host receives what comes for it. It answers those who only ask whether the other side is still there, as Docker's proxy does every 15 seconds. The first packet that says anything more wakes the machine, and is delivered. It does not fall asleep while somebody waits for an answer.

**Back, at the same address.** A new machine starts from the point, with the address of the old one, so the tunnel still fits. But its TCP clock is back at the point too, and whoever heard from it since would drop its packets as old ones. So the agent moves the timestamps of all connections ahead by the time that is missing. Connections on which nothing was said since the point go on. On the others the two ends no longer agree on what was said, so both are told that it is over, and those clients connect again at once instead of waiting for nothing.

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

**Packets wait instead of being lost.** While the gate is closed, the host has forgotten the container's hardware address and keeps asking for it, so packets for the container queue in the kernel. After the release the queue empties into a VXLAN tunnel to the machine, which is one more port of the container's own bridge. Docker's rules, the container's addresses and its MAC stay as they are. Until the release, nobody can ask for the copy's hardware address either. It would learn from the question where to send its first answers, while its tunnel still leads nowhere, and TCP repeats what is lost only a second later.

**Shared memory goes in rounds too, and arrives where it stays.** CRIU leaves the memory that processes share for the pause, and for a database that is most of it. The kernel cannot say which of its pages were written: the marks go away with the process that wrote, and Postgres ends processes all the time. So one of my [ten patches](criu/) to CRIU compares the content, by a tag of 256 bits for each page that it has sent, made with a random key. In the machine, another patch writes these pages into the very memory that the restored processes will share, so nothing is copied there during the pause. A third lets all processors walk the page tables at once, because a database with 20 connections is 25 processes that map the same memory.

<details>
<summary>More: files that change while they are copied, a copy that gives way to the program, the place in Docker, and what a virtax machine lacks</summary>

**Files that are written while they are copied.** They go in passes, and in the last one only what changed. A file that is written through a mapping hides that: only the first write changes its time stamp. So the mover finds such mappings and compares those files block by block ([`test/apps/maps.py`](test/apps/maps.py) found 6 of 128 files with old content without that). And a database keeps its tables in files of 1 GiB, of which it writes a page here and there. To read them all again in the pause takes seconds, so the kernel's own tracing tells which parts of a large file were written. A Postgres of 4 GiB that writes its tables to the disk all the time stood still for 3.1 seconds with that, and 4.9 without (one move each, between two servers).

**The copy gives way to the program.** At full speed it can starve a database of its own disk. So it keeps measuring how long a small write takes there, gets half as fast whenever that is too long, and faster again little by little. On four GitHub runners with a slow disk, payments came up to 6.6 seconds late at full speed (median of 16 moves), and 1.0 second with the brake, which is the pause itself (`python3 -u test/neighbour.py`, an earlier version).

**The place in Docker stays taken.** After the move the original is still there, paused, so Docker keeps its address and its ports for it. When Docker or the host restarts, or after `transplant free`, a stand-in takes the place: a container that does nothing, with the same address, names and ports. If somebody starts the old copy again, or lets `docker compose` make a new one, `transplant watch` stops it, because its files are from before the move. Even after `docker compose down` and `up` the rest of the stack finds the moved database again ([`test/shop.py`](test/shop.py)).

**A stock virtax machine**, with virtax's own guest kernel and a normal disk. That kernel lacks some of what CRIU counts on, which two of the patches make up for. And every two seconds virtax takes back what memory is free in a machine, so a restore of 1 GiB that takes 0.9 seconds took up to 3.7. So the agent fetches the memory while the program still runs elsewhere, holds it, and lets go of it piece by piece as the restore uses it. A machine that stops and starts again has lost its memory, as any computer has. The agent then starts the container from its files, by Docker's restart policy.

</details>

The code: [`internal/mover`](internal/mover) is the old host's side, [`internal/land`](internal/land) is process 1 and the agent in the machine, [`internal/mirror`](internal/mirror) copies files in passes, [`internal/ckpt`](internal/ckpt) fits a checkpoint to the other kernel.

## Measured

In two places.

**One server** is GitHub's standard runner, with virtax 0.1.22: 2 processors, which run Docker, virtax, the load and the machine all at once. Those numbers are from the final code, and there is a link to each run. (GitHub shows the log to whoever is signed in there.) To repeat one, fork this repository: *Actions*, *demo*, with the command as input.

The failed runs in the list are from 27 December, with older code. In most of them a test was wrong, but [one](https://github.com/foggysteam/virtax-entry/actions/runs/52099714745) found a fault in transplant: a copied file of more than 32 MiB had old content in it. That run did not record why, but this is the likely cause: the kernel says when a program begins to shift the content of a file, and not when that is done. On a busy disk it was done 300 ms later, and what was read until then stayed old. Provoked on purpose, that went wrong in 5 of 300 rounds (3 of them in [this log](https://github.com/foggysteam/virtax-entry/actions/runs/52126753793)), and with the [fix](https://github.com/foggysteam/virtax-entry/commit/a754e2b) in none of 900 ([one of the six runs](https://github.com/foggysteam/virtax-entry/actions/runs/52127769856)).

**Two servers** were two rented cloud machines with 4 processors each, and virtax 0.1.21. Docker ran in a virtual machine inside the first, and virtax with its machines inside the second, so real servers will differ. They are gone, so of these there is no run to open. They had the code of the night before the last fixes. Most of those concern sleep, and two the move: the one above, and [one](https://github.com/foggysteam/virtax-entry/commit/2f16d77) that ended an extra wait of one second that clients had after some moves.

| Moved while in use | One server: stood still for | longest wait of a client | Two servers: stood still for | longest wait |
| - | - | - | - | - |
| Postgres 18: transactions, and one that stays open | 0.58 s | 0.61 s | 0.61 s | 0.72 s |
| Redis 8: pipelines, blocking pops, a subscriber | 0.32 s | 0.30 s | 0.39 s | 0.38 s |
| A WebSocket chat on Node 24 | 0.30 s | 0.44 s | 0.37 s | 0.48 s |
| A UDP service, asked 200 times a second | 0.39 s | 0.35 s | 0.33 s | 0.32 s |
| 96 MiB of shared memory, written by processes that end at once | 0.38 s | 0.99 s | 0.51 s | 0.62 s |
| 2,000 open connections | 1.03 s | not measured | 1.11 s | not measured |
| The demo's Postgres, with 300 payments a second | 0.53 s | 0.55 s | 0.69 s | 0.72 s |

On one server these are the slowest of three runs ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52130963859), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52132428013), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52132559989), and the demo: [1](https://github.com/foggysteam/virtax-entry/actions/runs/52133055436), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52133371857), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52133495438)), and between two servers of one. The first five rows are a rehearsal and a move in each run, and the slower of the two counts. The demo is `demo/run.sh`, the connections are `python3 -u test/crowd.py`, all others `python3 -u test/real.py`. "Stood still" is one pause, from its beginning until the copy may speak. The rounds before it stop the program as well, for a moment each, and clients are answered in between: in the move at the top of this page that was five times, for 0.10 to 0.26 seconds. For the shared memory, a wait includes the answer's own work, which reads all of its 32,768 pages.

Runs differ, and runners do too. Before this repository was public, slower ones with nearly the same code took up to 0.85 seconds for Postgres and 2.00 for the first line below. And in one demo a payment came 4.1 seconds late: not in the pause, but while the new machine started beside the database, on two processors.

| Postgres with this much in its shared buffers, 20 clients | One server: stood still for | the stops before that, together | Two servers: stood still for | the stops before that, together |
| - | - | - | - | - |
| 1 GiB | 0.63 to 1.01 s | 0.6 to 0.9 s | 0.95 and 1.01 s | 0.8 s |
| 2 GiB | no room | | 1.20 and 1.22 s | 1.2 s |
| 4 GiB | no room | | 1.61 s | 1.5 s |
| 4 GiB, and it writes its tables to the disk all the time | no room | | 3.05 s | 1.7 s |

One or two moves each between two servers, and on one server the same three runs as above, with `python3 -u test/large.py`, and `--writes` for the last line. No payment failed, and the books balanced. In the pause every shared page is compared once more, so it grows with the memory, by about a quarter of a second for each GiB. A database that writes much has more left to bring over at the end, and the network between the two servers carries about 90 MiB a second. On the runner virtax has 12 GiB, and the machine for 2 GiB of them does not fit any more.

| Killed or stopped | One server: tries | ended right | Two servers: tries | ended right | Repeat it with |
| - | - | - | - | - | - |
| Mover killed before and after each of the 12 steps, with and without its guard | [48](https://github.com/foggysteam/virtax-entry/actions/runs/52129610500) | 48 | 48 | 48 | `python3 -u test/chaos.py --steps` |
| Mover, guard, CRIU, agent or machine killed at a random moment | [45](https://github.com/foggysteam/virtax-entry/actions/runs/52129610500) and [90](https://github.com/foggysteam/virtax-entry/actions/runs/52129610696) | 135 | 60 | 59 | `python3 -u test/chaos.py --random 90` |
| Ctrl-C, a closed terminal, a service manager's stop | [60](https://github.com/foggysteam/virtax-entry/actions/runs/52131347569) | 60 | 40 | 40 | `python3 -u test/chaos.py --only stop --random 60` |
| Power cut on the old server: after the copy, the restore or the commit, before the release or after it | not tried | | 6 | 6 | `python3 -u test/powercut.py` |

In the first three rows a small counter moves that keeps everything in memory, because that shows best what was lost or done twice. "Ended right" means that exactly one copy answers afterwards, that it is the right one, and that every request was answered once. There were 3.3 million of them. The longest that a client waited, with an open connection or a new one, was 0.41 seconds on one server and 0.53 between two. It can be four seconds more: that is how long the mover waits for a machine that says nothing, and in an earlier round a client did wait 4.1 seconds, when the machine was killed while the program stood still.

In the one try that did not end right, the test hit CRIU itself with `kill -9` while it had the program stopped, and that ended the program ([Limits](#limits)). Of the 195 random kills at least 18 hit nothing, and of the 100 stops 1, because the move was over by then, or what they were aimed at, mostly CRIU, was not running at that moment.

In the last row the old server is reset without writing anything back to its disk, and it is a virtual machine. What moves there is a program that writes to a file, and makes sure that it is on the disk before it confirms. After `transplant recover`, whoever went on had every confirmed line: the original in four cases, and in the two where clients had already heard the copy, the copy.

`sleep`, `wake` and `back` were killed as well, after each of their steps and at random moments: 48 times between two servers and 242 times on one ([the last 30](https://github.com/foggysteam/virtax-entry/actions/runs/52131662553)). 77 of all these came too late (`python3 -u test/nights.py`). Each time `transplant recover` brought the container back to where it was or to the point, with no request lost on the way, and with the connections open that had said nothing.

Three more tests check what no table shows: forks, points, sleep and rollback as such (`test/payoff.py`), a stack whose machine is stopped, started and killed after the move (`test/stack.py`, [one run with both](https://github.com/foggysteam/virtax-entry/actions/runs/52131531038)), and real restarts of the old host and its services (`test/restart.py`, by hand, because the host restarts in between).

`test/leave.py` goes the whole way of [a container that leaves](#without-the-old-server): a client on another machine reaches the new address, and only when it may, a connection that came straight there goes on while the container leaves, and with Docker stopped on the old host everything still works. With `--kills 22`, `transplant leave` is killed at each of its steps and 22 times at random.

**What goes wrong without a kill** (`test/unhappy.py` in [this run](https://github.com/foggysteam/virtax-entry/actions/runs/52131347569), `test/after.py` in [this one](https://github.com/foggysteam/virtax-entry/actions/runs/52131531038), and `test/full.py`):

| | Who goes on | Longest wait of a client: one server | two servers |
| - | - | - | - |
| A step of the move fails, and in three of the six tries so does cleaning up after it | the original in 4, the copy in 2 | 0.37 s | 0.5 s |
| The network to the machine is cut for 17 s, just before the copy | the original | 4.2 s | 4.2 s |
| The same, just after the commit | the copy | 17.3 s | 17.4 s |
| The machine is killed after the commit, before the copy was heard | the original | 8.6 s | 9.0 s |
| virtax's disk pool is full (0.1.21, where a write then waits without end) | the original. The move gives up after 20 s | not tried | 0.02 s |

No request was lost in any of them.

| Memory of the program | Stood still for | and if all is copied at once |
| - | - | - |
| almost none | 0.23 s | 0.42 s |
| 256 MiB | 0.36 s | 2.77 s |
| 256 MiB, of which it writes 40 MiB/s | 0.37 s | not measured |
| 1 GiB | 0.84 s | 6.35 s |
| 1 GiB, of which it writes 40 MiB/s | 0.83 s | not measured |

One server, `python3 -u test/pause.py --sizes 0,256,1024`, [this run](https://github.com/foggysteam/virtax-entry/actions/runs/52132235305), and each number is the median of 3 moves. The slowest single one with rounds took 1.21 s. This program shares no memory, so nothing has to be compared in the pause. "All at once" is the simple way: pause, copy, restore. It is there to show what the rounds are worth.

## Limits

**What decides whether it is for you**

- **There is no way back to Docker.** Once the commit is done, the container lives in its machine, and what it writes stays there. Its old volumes on the old host are as they were at the move, and get stale. You can only go back to a point in virtax.
- **The old host stays in the path until the container [leaves](#without-the-old-server) it.** Until then, who comes that way cannot reach the container while the old host restarts. Afterwards `transplant watch --install` leads to the machine again by itself. Without that service it takes a `transplant recover`.
- **After `transplant leave` it is an ordinary virtax machine, and transplant has no more to do with it.** Sleep, points and forks are then virtax's own, which do not look after open connections. Containers of its stack that stayed on the old host and the container do not find each other by name any more. And take it out of the compose file: the next `up` would make a new database on the old files.
- **An address of its own is for TCP, and hides who comes.** The agent in the machine passes the connections on, so the program sees them come from its own address. Rules by client address, such as those in `pg_hba.conf`, belong into `--from` then. And with such an address the container does not sleep, because virtax does not wake a machine for a public port.
- **The tunnel is not encrypted.** Memory and files always travel encrypted, with a key that reaches the machine through virtax. But what the container and its clients say to each other crosses between two servers as they said it, in plain VXLAN. Somebody on the way can read it. And the port takes packets that carry your server's address, which anybody can write on a packet unless a network on the way refuses that. So use a network that you trust, or let the clients speak TLS.
- **More than 4 GiB is untested**, and a program that writes to its memory faster than the network carries it would stand still for long. Then there is `--held-still-at-most`.
- **Never on real hardware so far.** Every server in the tests was a virtual machine itself. arm64 does not work now.
- **Hosts other than Ubuntu 26.04 are untested**, though both programs are static and need nothing of the host but Docker, `vx`, `ip`, `bridge`, `nsenter` and `nft`. Its kernel has to have nftables with hooks on network devices, and has to track written pages (`CONFIG_NETFILTER_EGRESS`, `CONFIG_MEM_SOFT_DIRTY`). Ubuntu's has both, and one cloud kernel that I met had neither.

**The move**

- **Not everything can move.** It refuses, and says why: privileged containers and those with `CAP_NET_ADMIN`, devices, a terminal (`-t`), a network, processes or IPC shared with the host or another container, the host's name, IPv6, user namespaces, cgroup v1, and volumes that another running container uses.
- **It needs room.** The machine gets a quarter more than the container's memory, and 768 MiB. On one server the original holds its memory as well, until `transplant free`. New clients wait about a second meanwhile, and connections go on, except those that a program on this host opened to a published port of `localhost`: Docker's own proxy holds them, and it ends with the old copy.
- **The machine's processor has to be able to do all that the old one can.** Programs look once, when they start. transplant compares the two and refuses, unless you say `--other-cpu`. It leaves out Intel's AMX, which virtax's machines do not have. A program has to ask the kernel for that unit first, and hardly any does. One that did would crash after the move, and transplant does not notice it.
- **Killing CRIU itself can end the program.** For a moment in each round CRIU has a breakpoint in the program. transplant kills it only if it has not ended 15 seconds after it was told to. If you do, with `kill -9`, the program may end in that moment, and Docker's restart policy has to start it again.
- **Only so much can wait.** While the program stands still, the host's kernel keeps 208 KiB of packets for it, its own overhead included. What comes on top is dropped. TCP sends it again, UDP does not. The UDP test stays below that, with 200 datagrams a second.
- **Large files are followed on ext4 only.** On another file system, a file that was written since the last pass is read as a whole during the pause.
- **AppArmor stays behind.** virtax's guest kernel cannot enforce Docker's profile. The container's seccomp filter, capabilities and user come along.
- **After a move, clients wait once more, for a moment.** virtax then takes back memory that the move needed, and on a server with 2 processors nothing is left for the container meanwhile. With an earlier version and 1 GiB it was 0.14 seconds (median of 18 moves, 0.53 at worst). In the last measurement it was hardly to be seen any more: 0.02 seconds (medians of 3 moves).

**Forks, sleep and going back**

- **A fork is alone, but not harmless.** It cannot reach the other containers of its stack. But it has the internet, and all that the program had in its memory. A worker that was about to send an invoice sends it again from each fork.
- **A fork costs the original time, if they share few processors.** It has to fetch its memory anew. On the runner that takes most of both processors for some seconds, and payments into the live database came 0.4 to 15 seconds late meanwhile (22 runs of the demo, 0.5 to 0.7 in the last three). With 4 processors it was 0.3 to 0.8 seconds (3 runs), and up to 1.9 with three forks at once (3 runs). None failed.
- **Going back ends the connections that were used since the point.** Their clients are told so at once, and have to connect again.
- **What sleeps does nothing by itself.** Its timers stand still too, so a job that should run at night does not wake it. Everything that comes from outside does, a health check included, unless it only asks whether the connection is still there.
- **Sleep and going back take as long as the disk needs.** virtax writes a machine's memory down for both. For the demo's database that took 0.5 to 2.6 and 1.3 to 1.8 seconds between two servers, but 2.1 to 14 on GitHub's runner. Waking took 0.3 seconds, and on the runner 0.3 to 4.8, because virtax reads all of the memory again every few times. Clients wait meanwhile.
- **While a container sleeps, its Docker network waits longer for others too.** The kernel has one setting for a whole bridge that says how often to ask for an address that does not answer. Until the sleeper wakes, whoever connects to an address there that nobody has waits for his own timeout, and is not told after three seconds.

**What Docker does around it**

- **Without the watcher, little is kept in order.** Most of what is said here about restarts, about sleep and about the place in Docker is done by `transplant watch`, which looks every five seconds. A new database that `docker compose` starts on the old files can run for that long.
- **Docker Compose does not know of the move.** `up -d` says that it cannot start a paused container, and changes nothing. If it makes a new database, that one is stopped, as said above. `down` removes the network, and nobody reaches the moved container until `up` makes it again with the same addresses.
- **Neighbours are followed only while something looks.** The container finds the others of its Docker networks by name. If one gets another address, `transplant watch --install` tells the machine within some seconds. Without that service it takes a `transplant recover`.

## What is new, and what is not

New here, and all written during the hackathon (25 December 2026 to 2 January 2027): everything in this repository, which is the mover, the gate and its recovery, the agent, the file copy, the ten CRIU patches, the tests and the demo. None of it existed before.

Moving a process with [CRIU](https://criu.org/Main_Page) is not new. Containers have been moved between ordinary hosts with it, open TCP connections included ([a paper on that](https://zenodo.org/records/11637685), [a project](https://github.com/nadecancode/live-container-migration)). Neither is live migration of a virtual machine, which virtax does by itself. Even the step in between is not a new thought: Virtuozzo has patents from 2020 on moving a running process from a host into a virtual machine on it, sockets included ([1](https://patents.google.com/patent/US11567794B1/en), [2](https://patents.google.com/patent/US11977910B1/en), [3](https://patents.google.com/patent/US12001877B1/en)). They describe it for one host, whose memory pages are handed to the guest. transplant copies everything, so the machine can be on another server. What I looked for and have not found is a tool that anybody can run which does it: from a live container on a plain Docker host into a microVM with another kernel, with its connections, and with a way back at every moment before the commit.

Used, and not mine:

- [CRIU](https://github.com/checkpoint-restore/criu) 4.3.1, GPL-2.0-only. It is not in this repository: the [Dockerfile](Dockerfile) builds it from its own source at a fixed commit. My patches to it are in [`criu/`](criu/) under the same licence, whose text is [there](criu/COPYING). transplant only runs it as a separate program.
- [runc](https://github.com/opencontainers/runc) (Apache-2.0), from Ubuntu's packages, inside the machine.
- [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) (BSD-3-Clause), the only library.
- [virtax](https://github.com/boxd-sh/virtax), through its `vx` program.

Everything else here is under the [MIT licence](LICENSE).
