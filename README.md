# transplant

Moves a running Docker container into a [virtax](https://virtax.dev) machine without stopping it. It is the same processes, with the same memory and the same open connections, but from then on in a microVM with a kernel of its own. There you can do with it what virtax can do with a machine: fork it, put it to sleep, take it back to an earlier moment.

Nothing has to be prepared. The container was started by plain `docker run` or `docker compose up`, the image knows nothing about it, and clients keep the address and port that they have. Docker and virtax can be on one server or on two.

```
$ transplant move transplant-demo-db-1
   2.31s  machine transplant-demo-db-1-c16db1 at 10.64.0.2, kernel 6.18.66
  35.27s  files: 473 MiB while it runs
  36.55s  memory, round 1: 150 MiB, with a stop of 203 ms
  36.89s  memory, round 2: 9.8 MiB, with a stop of 191 ms
  37.23s  memory, round 3: 8.8 MiB, with a stop of 194 ms
  37.57s  memory, round 4: 9.0 MiB, with a stop of 195 ms
  40.10s    no mask over /proc/latency_stats, which this kernel does not have
  40.10s    no AppArmor profile docker-default, which this kernel cannot enforce
  40.22s  moved: 18 processes, held still for 892 ms
```

That was a Postgres that took 300 payments a second all the while, on a GitHub runner with 2 processors. No connection broke and no payment failed. The database stood still for 0.9 seconds, and the slowest payment took 1.4. At the end, the client had 47,818 payments confirmed, and the database had 47,818.

## Try it

**On GitHub, without a server.** Fork this repository, open *Actions* and allow workflows there, choose *demo*, and press *Run workflow*. It installs a one-server virtax on the runner, builds everything and runs the demo, in 5 to 7 minutes.

**On a virtax node that has Docker** (x86-64), with `VIRTAX_API` and `VIRTAX_API_KEY` set or after `vx login`:

```sh
demo/run.sh
```

It builds both programs with Docker into `out/`, and removes at the end what it made. `KEEP=1 demo/run.sh` leaves it running, so that you can look around. Machines need the internet for the first move. Docker's firewall denies them that unless you allow it: virtax's installer warns of it, and the two `iptables` lines in [`test/virtax-up.sh`](test/virtax-up.sh) do it.

**On a server with Docker, into a virtax elsewhere.** The same command. The server with Docker needs `vx` and access to the cluster's API (and what every Ubuntu has: `ip`, `bridge`, `nsenter`), and nothing else of virtax: no KVM and no kernel module. It reaches the machine through two of the cluster's public ports, which transplant takes for the move and which let in this one server. So the cluster needs a range of them (`vx range list`), and `transplant forget` gives them back. If virtax sees your server at another address than its own, as behind NAT, add `--as ADDRESS`.

**On an empty Ubuntu 26.04 server** with Docker, `jq` and `nftables`, that you can throw away, because virtax has no uninstall: `bash test/virtax-up.sh && . ~/virtax/virtax.env && demo/run.sh`

The demo is a compose stack with Postgres, a shop that makes 300 payments a second into it (Postgres's own `pgbench`, 8 connections, each opened once), and an open `psql`:

1. `psql` begins a transaction and leaves it open.
2. The database moves into a machine while the shop goes on. `psql` is still in its transaction, and commits it.
3. The database is forked. All tables are dropped in the fork, and the live one keeps its own.
4. The machine sleeps for 3 seconds with all connections open, and goes on.
5. The shop closes. The payments that it had confirmed and those in the database are the same number.
6. Somebody runs an `UPDATE` without a `WHERE`. The machine goes back to the point before it, and the `psql` from step 1 is still connected.

## Use

```sh
docker build -o out .                      # out/transplant and out/criu, two static files
out/transplant move NAME --rehearse        # everything but the last step. It stops the program about as long as a move, and then the original goes on
out/transplant move NAME                   # as root, on the host where the container is
out/transplant status                      # who has each container's connection now
out/transplant recover                     # after this host lost its power in the middle of a move. Nothing runs it by itself
out/transplant forget NAME                 # removes the old copy and what this host keeps for the new one
```

A move gives up, and the original goes on, if the program would stand still for more than 30 seconds. `--held-still-at-most 5s` sets another limit.

The first move makes a small disk that all machines start from (Ubuntu with `runc`, CRIU and transplant). That takes 35 to 40 seconds, once. After a move it is an ordinary machine:

```sh
vx machine capture MACHINE --name before   # a point: memory and disk at one instant
vx machine hibernate MACHINE               # and vx machine wake
```

[`demo/run.sh`](demo/run.sh) shows how to start a fork from a point, and how to go back to one at the same address. A fork of a database also remembers the sessions of the original's clients, who will never speak to it. End those first (`pg_terminate_backend`), or their locks stay.

## How it works

CRIU can write down a process and make it again elsewhere. What is hard is to do that to a service that is in use, so that no client notices and no failure at any moment leaves two copies, or none.

**One gate, one owner.** Each move has an nftables table on the old host that says who may be heard: the original, nobody, or the copy. Opening it for the copy is one atomic `nft -f`, the commit. Before it, whatever fails, the original goes on. After it, the original stays silent for good, with one exception: if the machine dies before the copy was heard, the original goes on after all. If the mover is killed, a second process reads the owner from the kernel and ends the move in the right direction.

**And a second lock, in the machine.** A power cut takes the gate away. So the copy's tunnel has no other end at first, and nothing that the copy says leaves its machine. The last step, the release, notes on the machine's disk that the copy may speak, and only then gives the tunnel its other end. So `transplant recover` can ask the machine, even when this host remembers nothing: a copy that was never released was never heard, and may be thrown away.

```
                          the original        the gate on the old host     the copy in the machine
until "pause"             runs, is heard      original                     -
pause, close, copy        stands still        nobody                       is being made
restore                   stands still        nobody                       runs, and is mute: its tunnel leads nowhere
commit (one nft -f)       stands still        the copy                     runs, and is still mute
release                   ends                the copy                     is heard
```

**Twelve steps, most of them while the program runs.** Make the machine, prepare it, copy the files, copy the memory in rounds, sync. Only then: hold new connections, pause, close the gate, copy what is left, restore, commit, release.

**Packets wait instead of being lost.** While the gate is closed, the host has forgotten the container's hardware address and keeps asking for it, so packets for the container queue in the kernel. New connections, and those of neighbours on the same Docker network, are led into the same queue. After the commit it empties into a VXLAN tunnel to the machine, which is one more port of the container's own bridge. Docker's rules, the container's addresses and its MAC stay as they are. Answers can also come from the host itself while the program stands still, above all those of Docker's name server. CRIU drops what a UDP socket holds unread, and a program that misses such an answer asks again only after 2.5 seconds or more. So the mover copies those datagrams, and the agent delivers them after the restore.

**Shared memory goes in rounds too.** CRIU leaves the memory that processes share for the pause, and for a database that is most of it. Asking the kernel which of its pages were written does not work: the marks go away with the process that wrote, and Postgres ends processes all the time. So one of my patches to CRIU compares the content. It keeps a tag of 256 bits of every page it has sent, made with a random key, and sends a page again when its tag differs. The rounds do that while the program runs, and the last one, during the pause, looks at every page once more, on all processors together. The test for it writes each page from a process that ends at once, and checks all of them after the move ([`test/apps/shared.py`](test/apps/shared.py)).

**The copy gives way to the program.** Copying files at full speed can starve a database of its own disk. So the copy keeps measuring how long a small write takes there. It gets half as fast whenever that takes too long, and faster again little by little. On four GitHub runners with a slow disk, payments came up to 6.6 seconds late at full speed (median of 16 moves, 11.7 at worst). With the brake it was 1.0 second (2.0 at worst), which is the pause itself, and the whole move took 31 seconds and not 12. On fast disks it makes no difference. `--full-speed` turns it off.

**A stock virtax machine.** It has virtax's own guest kernel and a normal disk. That kernel lacks some of what CRIU counts on. Two of my [six patches](criu/) to CRIU make up for that, and the others make the pause shorter or safer.

**What was special about virtax:**

- Every two seconds virtax takes back what memory is free in a machine, and a machine has to fetch each page again from its host. A restore of 1 GiB takes 0.9 seconds when the memory is there. When the host had just taken it, I measured up to 3.7. So the agent fetches the memory while the program still runs elsewhere, holds it, and lets go of it piece by piece as the restore uses it. The guest's kernel offers only whole blocks to the host, of 2 MiB or more. So the agent keeps one page of each such block until the end. Afterwards it gives the rest back slowly, because the clients wait while virtax takes memory back.
- A fork wakes up with the original's connections and tunnel in its memory. The old host takes tunnel packets from one machine only. The fork notices its new address and gets a network and a token of its own. Its published TCP ports answer at that address, and connections to the internet leave from there.
- To go back to a point at the same address, a new machine gets the old one's address, and the tunnel still fits. But its TCP clock is back at the point as well, and whoever heard from the machine since would drop its packets as old ones. So the agent moves the timestamps of all connections ahead by the time that is missing.
- A machine that stops and starts again loses its memory, as any computer does. The agent then starts the container from its files, by Docker's restart policy.

The code: [`internal/mover`](internal/mover) is the old host's side, [`internal/land`](internal/land) is process 1 and the agent in the machine, [`internal/mirror`](internal/mirror) copies files in passes, [`internal/ckpt`](internal/ckpt) fits a checkpoint to the other kernel.

## Measured

With virtax 0.1.21, in two places. **One server** is GitHub's standard runner: 2 processors, which run Docker, virtax, the load and the machine all at once. Each line can be repeated there: *Actions*, *demo*, with the command as input. **Two servers** are two cloud machines with 4 processors each. Docker ran in a virtual machine inside the first, and virtax with its machines inside the second, so real servers will differ.

| Moved while in use | One server: stood still for | longest wait of a client | Two servers: stood still for | longest wait |
| - | - | - | - | - |
| Postgres 18: transactions, and one that stays open | 0.56 s | 0.60 s | 0.67 s | 0.62 s |
| Redis 8: pipelines, blocking pops, a subscriber | 0.80 s | 0.77 s | 0.30 s | 0.25 s |
| A WebSocket chat on Node 24 | 0.28 s | 0.27 s | 0.39 s | 0.35 s |
| A UDP service, asked 200 times a second | 0.47 s | 0.19 s | 0.35 s | 0.28 s |
| 96 MiB of shared memory, written by processes that end at once | 0.51 s | 0.57 s | 0.53 s | 0.67 s |
| The demo's Postgres, with 300 payments a second | 0.89 s | 1.38 s | 0.83 s | 0.78 s |

One move each, and where there were two, the slower one. The demo is `demo/run.sh`, all others are `python3 -u test/real.py`. "Stood still" is one pause, from its beginning until the copy may speak. The rounds before it stop the program too, for a moment each, and clients are answered in between: @STOPS@ Runners differ: in three rounds, Redis stood still for 0.24, 0.98 and 0.80 seconds.

| Killed or stopped | One server: tries | ended right | Two servers: tries | ended right | Repeat it with |
| - | - | - | - | - | - |
| Mover killed before and after each of the 12 steps, with and without its guard | 48 | 48 | 47 | 47 | `python3 -u test/chaos.py --steps` |
| Mover, guard, CRIU, agent or machine killed at a random moment | 91 | 91 | 32 | 32 | `python3 -u test/chaos.py --random 90` |
| Ctrl-C, a closed terminal, a service manager's stop | 42 | 42 | 39 | 39 | `python3 -u test/chaos.py --only stop --random 60` |

What moves in these tests is a small counter that keeps everything in memory, because that shows best what was lost or done twice. "Ended right" means that exactly one copy answers afterwards, that it is the right one, and that every request was answered once. @GONE@ There were 3.2 million of them in these tests, and the longest that a client waited, with an open connection or a new one, was 0.59 seconds. Of the 123 random kills, 20 hit nothing, because what they were aimed at, mostly CRIU, was not running at that moment.

Earlier rounds, with older versions, had two things that this one did not happen to meet. One of 108 random kills hit CRIU itself with `kill -9` in the first moment of a round, and ended the program (see [Limits](#limits)). And when the machine died during the pause, clients waited up to 4.6 seconds.

| Memory of the program | Stood still for | and if all is copied at once |
| - | - | - |
| almost none | 0.24 s | 0.38 s |
| 256 MiB | 0.37 s | 2.95 s |
| 256 MiB, of which it writes 40 MiB/s | 0.51 s | not measured |
| 1 GiB | 0.85 s | 10.54 s |
| 1 GiB, of which it writes 40 MiB/s | 0.82 s | not measured |

One server, each number is the median of 3 moves, and the version is one from before the patch for shared memory, which this program does not use. "All at once" is the simple way: pause, copy, restore. It is there to show what the rounds are worth.

## Limits

- **There is no way back to Docker.** Once the commit is done, the container lives in its machine, and what it writes stays there. Its old volumes on the old host are as they were at the move, and get stale. You can only go back to a point in virtax.
- **The old host stays in the path.** Clients still reach the container through it. If it or its Docker restarts, the container lives on in its machine, but the old address no longer leads there.
- **A lot of memory takes a while.** @LARGE@
- **It needs room.** The machine gets a little more than twice the container's memory, and 768 MiB, because the checkpoint and the processes made from it are there together. On one server the original is there as well, until `transplant forget`.
- **Never on real hardware so far.** Every server in the tests was a virtual machine itself. arm64 does not work now.
- **The machine's processor has to be able to do all that the old one can.** Programs look once, when they start. transplant compares the two and refuses, unless you say `--other-cpu`.
- **Not everything can move.** It refuses, and says why: privileged containers and those with `CAP_NET_ADMIN`, devices, a terminal (`-t`), a network, processes or IPC shared with the host or another container, the host's name, IPv6, user namespaces, cgroup v1, and volumes that another running container uses.
- **Hosts other than Ubuntu 26.04 are untested**, though both programs are static and need nothing of the host but Docker, `vx`, `ip` and `nft`. Its kernel has to have nftables with hooks on network devices, and has to track written pages (`CONFIG_NETFILTER_EGRESS`, `CONFIG_MEM_SOFT_DIRTY`). Ubuntu's has both, and one cloud kernel that I met had neither.
- **Only so much can wait.** While the program stands still, the host's kernel keeps 208 KiB of packets for it, its own overhead included. What comes on top is dropped. TCP sends it again, UDP does not. The UDP test stays below that, with 200 datagrams a second.
- **AppArmor stays behind.** virtax's guest kernel cannot enforce Docker's profile. The container's seccomp filter, capabilities and user come along.
- **Killing CRIU itself can end the program.** For a moment in each round CRIU has a breakpoint in the program. transplant kills it only if it has not ended 15 seconds after it was told to. If you do, with `kill -9`, the program may end in that moment, and Docker's restart policy has to start it again.
- **Going back cuts connections that were used since the point.** The two ends no longer agree on what was said, so the client hears nothing until it gives up, and has to connect again. Those that were idle since then go on.
- **A long sleep cuts connections from the old host itself.** Those go through Docker's proxy, which gives up a side that is silent for two and a half minutes. How long others last is up to the client.
- **A fork costs the original time, if they share few processors.** It has to fetch its memory anew. On the runner that takes most of both processors for some seconds, and payments into the live database came 1.5 to 15 seconds late meanwhile (11 runs of the demo). With 4 processors it was 0.26 seconds (2 runs). None failed.
- **A fork is alone.** It has its memory, its files and the internet, but not the other containers of its stack.
- **Names are noted once.** The container finds its neighbours at the addresses they had when it moved.
- **The tunnel is not encrypted.** Memory and files always travel encrypted, with a key that reaches the machine through virtax. But what the container and its clients say to each other crosses between two servers as they said it, in plain VXLAN. Somebody on the way can read it. And the port takes packets that carry your server's address, which anybody can write on a packet unless a network on the way refuses that. So use a network that you trust, or let the clients speak TLS.
- **After a move, clients wait once more, for a moment.** virtax then takes back memory that the move needed, and on a server with 2 processors nothing is left for the container meanwhile. With 1 GiB it was 0.14 seconds (median of 18 moves, 0.53 at worst), in the 8 seconds after the move.

## What is new, and what is not

New here, and all written during the hackathon (25 December 2026 to 2 January 2027): everything in this repository, which is the mover, the gate and its recovery, the agent, the file copy, the six CRIU patches, the tests and the demo. None of it existed before.

Moving a process with [CRIU](https://criu.org/Main_Page) is not new. Containers have been moved between ordinary hosts with it, open TCP connections included ([a paper on that](https://zenodo.org/records/11637685), [a project](https://github.com/nadecancode/live-container-migration)). Neither is live migration of a virtual machine, which virtax does by itself. Even the step in between is not a new thought: Virtuozzo has patents from 2020 on moving a running process from a host into a virtual machine on it, sockets included ([1](https://patents.google.com/patent/US11567794B1/en), [2](https://patents.google.com/patent/US11977910B1/en), [3](https://patents.google.com/patent/US12001877B1/en)). They describe it for one host, whose memory pages are handed to the guest. transplant copies everything, so the machine can be on another server. What I looked for and have not found is a tool that anybody can run which does it: from a live container on a plain Docker host into a microVM with another kernel, with its connections, and with a way back at every moment before the commit.

Used, and not mine:

- [CRIU](https://github.com/checkpoint-restore/criu) 4.3.1, GPL-2.0-only. It is not in this repository: the [Dockerfile](Dockerfile) builds it from its own source at a fixed commit. My patches to it are in [`criu/`](criu/) under the same licence, whose text is [there](criu/COPYING). transplant only runs it as a separate program.
- [runc](https://github.com/opencontainers/runc) (Apache-2.0), from Ubuntu's packages, inside the machine.
- [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) (BSD-3-Clause), the only library.
- [virtax](https://github.com/boxd-sh/virtax), through its `vx` program.

Everything else here is under the [MIT licence](LICENSE).
