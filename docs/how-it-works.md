# How it works

[The move](#the-move) · [What is hard about it](#what-is-hard-about-it) · [What virtax makes of it](#what-virtax-makes-of-it) · [Where to look in the code](#where-to-look-in-the-code) · [What is new, and what is not](#what-is-new-and-what-is-not)

![The old server keeps the address and one switch that says which copy may answer. The machine in virtax has the same processes, memory and connections.](pictures/overview.svg)

## The move

CRIU can write down a process and make it again elsewhere. What is hard is to do that to a service that is in use, so that no client notices, and so that whatever fails on the way, exactly one copy goes on.

| Step | The original | The gate on the old host | The copy in the machine |
| - | - | - | - |
| until `pause` | runs, is heard | original | |
| `pause`, `close`, `copy` | stands still | nobody | is being made |
| `restore` | stands still | nobody | runs, and is mute: its tunnel leads nowhere |
| `commit` (one `nft -f`) | stands still | the copy | runs, and is still mute |
| `release` | ends | the copy | is heard |

**One gate, one owner.** Each move has an nftables table on the old host that says who may be heard: the original, nobody, or the copy. Opening it for the copy is one atomic `nft -f`, the commit. Before it, whatever fails, the original goes on. After it, the original stays silent for good, with one exception: if the machine dies before the copy was heard, the original goes on after all. If the mover is killed, or fails and cannot clean up, a second process reads the owner from the kernel and ends the move in the right direction.

**And a second lock, in the machine.** A power cut takes the gate away, with everything else that this host's kernel knew. So the copy's tunnel has no other end at first. The last step, the release, notes on the machine's disk that the copy may speak, and only then gives the tunnel its other end. So `transplant recover` can ask the machine, even when this host remembers nothing: a copy that was never released was never heard, and may be thrown away.

**Packets wait instead of being lost.** While the gate is closed, the host has forgotten the container's hardware address and keeps asking for it, so packets for the container queue in the kernel. After the release the queue empties into a VXLAN tunnel to the machine, which is one more port of the container's own bridge. Docker's rules, the container's addresses and its MAC stay as they are.

**Shared memory goes in rounds too, and arrives where it stays.** CRIU leaves the memory that processes share for the pause, and for a database that is most of it. The kernel cannot say which of its pages were written: the marks go away with the process that wrote, and Postgres ends processes all the time. So one of my [twenty-one patches](../criu/) to CRIU compares the content, by a tag of 256 bits for each page that it has sent, made with a random key. Another writes these pages, in the machine, into the very memory that the restored processes will share. A third lets all processors walk the page tables at once, because a database with 20 connections is 25 processes that map the same memory. (Nobody has offered them to CRIU yet.)

**Files that are written while they are copied** go in passes, and in the last one only what changed. A file that is written through a mapping hides that, because only the first write changes its time stamp. So the mover finds such mappings and compares those files block by block. Files in memory (tmpfs) may not even tell of the first one, so they are all compared, each time. And MySQL and MariaDB hand their reads and writes to the disk without waiting for them. When the program is stopped, the disk still writes into its files, and into its memory, which no page table tells. The kernel counts for each program what it still owes it, and its tracing can read that. So each stop waits until the count is zero. A database keeps its tables in files of 1 GiB, of which it writes a page here and there, so the kernel's own tracing tells which parts of a large file were written. And the copy gives way to the program: it keeps measuring how long a small write takes on that disk, and slows down when that is too long.

**The place in Docker stays taken.** After the move the original is still there, paused, so Docker keeps its address and its ports for it. When Docker or the host restarts, or after `transplant free`, a stand-in takes the place: a container that does nothing, with the same address, names and ports. If somebody starts the old copy again, or lets `docker compose` make a new one, its files are from before the move. So `transplant watch` takes it off its network at once and then stops it.

**The machine is a stock one**, with virtax's own guest kernel and a normal disk. If it stops and starts again, its memory is gone, as with any computer. The agent in it then starts the container from its files. If the program ends by itself, Docker's restart policy decides.

## What is hard about it

- **Exactly one copy may answer, whatever fails.** One transaction in the old host's kernel is the commit, and a note on the machine's disk decides when a power cut takes that kernel away. In the [tests](measurements.md#killed-at-every-moment) it was killed or stopped 343 times, at each of its 12 steps, at random moments, and by cutting the power. Each time exactly one copy went on, the right one, and nothing was lost or done twice.
- **No client may notice.** While nobody can answer, packets wait in the kernel instead of being lost, and new connections wait outside.
- **The other side has another kernel**, and CRIU, which writes down processes and makes them again, was not made for that, nor for a database with 25 processes that share a gigabyte. It took [twenty-one patches](../criu/). Now 40 images from Docker Hub move as they are.
- **A fork wakes up in the middle of the original's life**, with its connections and its secrets, and must never answer its clients. Two walls see to that before the fork itself knows that it is one, and one of them is virtax's own.

## What virtax makes of it

What makes all of this possible with clients that stay connected is that the old host still stands between them and the machine.

**A fork of something that is in use.** virtax starts a machine from a point as often as you like. Such a fork wakes up in the middle of the original's life, with its open connections, its end of the tunnel and its key, and must not answer the original's clients. Two walls see to that before the fork itself has noticed anything. In the machine, the tunnel sends only from the original's address, which a fork does not have. And outside of it, virtax lets no fork send into the old host's tunnel (an `--egress` rule that only forks get). Then the agent in the fork sees that its address is new, throws the key away and gives it a network of its own. A container that is still in Docker can be forked as well: that is a move without the last step.

What it costs the original: its machine is held for a moment while virtax takes the point, and is slow until it has fetched again what it needs of its memory. On one server with 4 processors a client waited 0.65 seconds at most for a point, and 0.05 while forks started from it, in two runs ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52243382446), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52262063956)). In a cluster whose servers are themselves virtual machines in a virtual machine, where memory is far slower, it was 2.6 and 1.9 seconds at most in six runs (linked below). So transplant lets the forks start only once the original answers as before, or after 5 seconds, and then it says that.

**Asleep, with its connections open.** virtax puts a machine away within seconds and wakes it in a fraction of one, and it can do the waking by itself when a new connection comes for a name that it serves. But a database has clients who stay connected for days. While it sleeps, the old host receives what comes for it. It answers those who only ask whether the other side is still there, as Docker's proxy does every 15 seconds. The first packet that says anything more wakes the machine, and is delivered.

**Back, at the same address.** A new machine starts from the point, with the address of the old one, so the tunnel still fits. But its TCP clock is back at the point too, and whoever heard from it since would drop its packets as old ones. So the agent moves the timestamps of all connections ahead by the time that is missing. Connections on which nothing was said since the point go on. On the others the two ends no longer agree on what was said, so both are told that it is over, and those clients connect again at once.

**On to other servers.** In a cluster virtax moves a running machine from one worker to another, and empties a worker for maintenance. The container's clients still come by way of the old host then, and nothing has to be told to it. One connection that was opened in Docker lasted through the move into virtax, four live moves, a drain, a point, forks and a sleep, in each of six runs ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52262735200), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52264256843), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52266526889), [4](https://github.com/foggysteam/virtax-entry/actions/runs/52268264983), [5](https://github.com/foggysteam/virtax-entry/actions/runs/52269860265), [6](https://github.com/foggysteam/virtax-entry/actions/runs/52271484071)). With them 1.7 million requests were answered, and none was lost or done twice. The longest that a client waited was 3.6 seconds, for one of virtax's own moves. The servers of that test are virtual machines in a virtual machine, so it says that this works, and little about how long it takes on real ones.

## Where to look in the code

If you have a quarter of an hour:

| Question | File |
| - | - |
| The twelve steps, in order | `run` in [`internal/mover/move.go`](../internal/mover/move.go) |
| How exactly one copy is heard, and the commit | [`internal/mover/gate.go`](../internal/mover/gate.go) |
| What happens after a kill or a power cut | `forward`, `undo` and `Recover` in [`internal/mover/recover.go`](../internal/mover/recover.go) |
| How a fork finds out that it is one | [`internal/land/fork.go`](../internal/land/fork.go) |
| How a file is copied while it is written | [`internal/mirror/send.go`](../internal/mirror/send.go), and [`disk.go`](../internal/mirror/disk.go) for what the disk still owes |
| Shared memory in rounds | [`criu/0006`](../criu/0006-shmem-copy-in-rounds-by-content.patch) |
| The kills | [`test/chaos.py`](../test/chaos.py) |

[`internal/mover`](../internal/mover) is the old host's side, [`internal/land`](../internal/land) is process 1 and the agent in the machine, and [`internal/ckpt`](../internal/ckpt) fits a checkpoint to the other kernel.

## What is new, and what is not

New here, and all written during the hackathon (25 December 2026 to 2 January 2027): everything in this repository, which is the mover, the gate and its recovery, the agent, the file copy, the twenty-one CRIU patches, the tests and the demo. None of it existed before.

Moving a process with [CRIU](https://criu.org/Main_Page) is not new. Containers have been moved between ordinary hosts with it, open TCP connections included ([a paper on that](https://zenodo.org/records/11637685), [a project](https://github.com/nadecancode/live-container-migration)). Neither is live migration of a virtual machine, which virtax does by itself. Virtuozzo has patents from 2020 on moving a running process from a host into a virtual machine on it, sockets included ([1](https://patents.google.com/patent/US11567794B1/en), [2](https://patents.google.com/patent/US11977910B1/en), [3](https://patents.google.com/patent/US12001877B1/en)). They describe it for one host, whose memory pages are handed to the guest. transplant copies everything, so the machine can be on another server. What I looked for and have not found is a tool that anybody can run which does it: from a live container on a plain Docker host into a microVM with another kernel, with its connections, and with a way back at every moment before the commit.

Used, and not mine:

- [CRIU](https://github.com/checkpoint-restore/criu) 4.3.1, GPL-2.0-only. It is not in this repository: the [Dockerfile](../Dockerfile) builds it from its own source at a fixed commit. My patches to it are in [`criu/`](../criu/) under the same licence, whose text is [there](../criu/COPYING). transplant only runs it as a separate program. They are made for 4.3.1, the newest release. On CRIU's code in development (28 December 2026) fourteen of the twenty-one apply as they are, and seven would have to be adapted.
- [runc](https://github.com/opencontainers/runc) (Apache-2.0), from Ubuntu's packages, inside the machine.
- [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) (BSD-3-Clause), the only library.
- [virtax](https://github.com/boxd-sh/virtax), through its `vx` program.

Everything else here is under the [Functional Source License](../LICENSE) (FSL-1.1-MIT). Anybody may use, change and pass it on, companies too, except in a commercial product or service that does the same or replaces it. Two years after it was published, each version is under the MIT licence. The versions of 27 and 28 December 2026 before this change were published under MIT, and stay so.
