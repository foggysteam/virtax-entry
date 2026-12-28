# Measured

All of this ran on GitHub's standard runner, with virtax 0.1.24: 4 processors, which run Docker, virtax, the load and the machine all at once. There is a link to each run, which names its commit. What has changed in the code since then is in this repository's history. (GitHub shows the log to whoever is signed in there.) To repeat one, fork this repository: *Actions*, *demo*, with the command as input. Tests that need more than one server say *cluster* or *outage* here, which is the second input: then the servers are virtual machines on the runner. That takes an Intel processor. If GitHub gives the run another one, it cancels itself at once, and has to be started again.

## Moved while in use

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

These are the slowest of three runs, each with a rehearsal and a move ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52237129488), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52235651681), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52237129208), and the demo: [1](https://github.com/foggysteam/virtax-entry/actions/runs/52262701401), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52264426001), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52264986235)). The commands are `python3 -u test/real.py`, `test/crowd.py`, `test/large.py` and `demo/run.sh`. "Stood still" is the last pause, and its clock begins before Docker is even asked to pause, so a client can wait for less than that. The rounds before it stop the program as well, for a moment each, and clients are answered in between: four times for 0.06 to 0.07 seconds in the move at the top of the [README](README.md). The pause grows with the memory, because in it every shared page is compared once more, and the marks of all others are read: from 0.29 to 1.03 seconds for 1 GiB in the table below. No request was lost in any of them, and no connection broke.

The whole move takes longer, while the program goes on: 23, 30 and 158 seconds for the Postgres with 1 GiB, nearly all of it for its files, because the copy gives way when the disk is busy. Its rounds stopped it five or six times before the pause, for 0.26 seconds at most and 0.84 together.

**Between two real servers** the only numbers so far are from 27 December, with older code and without a log that you could open: two rented machines with 4 processors each. The demo's Postgres stood still for 0.69 seconds there, and one with 4 GiB in its shared buffers for 1.61.

## Killed at every moment

After every try exactly one copy went on, the right one, and nothing was lost or done twice. Some tries came too late, so there are fewer hits than tries.

| Killed or stopped | Tries | Hits | Repeat it with |
| - | - | - | - |
| Mover killed before and after each of the 12 steps, with and without its guard | [48](https://github.com/foggysteam/virtax-entry/actions/runs/52328569834) | 48 | `python3 -u test/chaos.py --steps` |
| Mover, guard, CRIU, agent or machine killed at a random moment | [45](https://github.com/foggysteam/virtax-entry/actions/runs/52328569834) and [90](https://github.com/foggysteam/virtax-entry/actions/runs/52242840425) | 117 | `python3 -u test/chaos.py --random 90` |
| The same, only in the moments between the commit and the end | [40](https://github.com/foggysteam/virtax-entry/actions/runs/52319525339) | 40 | `python3 -u test/chaos.py --late 40` |
| Ctrl-C, a closed terminal, a service manager's stop | [60](https://github.com/foggysteam/virtax-entry/actions/runs/52318650245) | 60 | `python3 -u test/chaos.py --only stop --random 60` |
| `sleep`, `wake` and `back` killed at each step, and at random | [32](https://github.com/foggysteam/virtax-entry/actions/runs/52324051311) | 32 | `python3 -u test/nights.py` |
| `leave` killed at each step, and at random | [33](https://github.com/foggysteam/virtax-entry/actions/runs/52327823483) | 27 | `python3 -u test/leave.py --kills 22` |
| Power cut on the old server, at seven moments of a move ([three](https://github.com/foggysteam/virtax-entry/actions/runs/52222454840), [four](https://github.com/foggysteam/virtax-entry/actions/runs/52222459545)) | 7 | 7 | `python3 -u test/outage.py power`, with *outage* |

In the first four rows a small counter moves that keeps everything in memory, because that shows best what was lost or done twice. It answered 2.2 million requests meanwhile, and the longest that a client waited was 1.52 seconds.

## The pause against the memory of a program

The middle of three moves each ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52237849550), `test/pause.py`):

| In memory | Stood still for | If all of it were copied in the pause |
| - | - | - |
| nothing | 0.29 s | 0.48 s |
| 256 MiB | 0.44 s | 3.5 s |
| 1 GiB | 1.03 s | 8.1 s |
| 1 GiB, and it writes 40 MiB a second | 1.08 s | |

## Other things that go wrong

Nothing that a client had been told was lost in any of them.

- A step of the move fails, and in half of the tries so does cleaning up after it: in six tries the original went on four times and the copy twice, and a client waited 0.37 seconds at most ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52242913028), `test/unhappy.py`, also for the next two).
- The network to the machine is cut for 17 seconds. Just before the copy, the original goes on, and a client waits 4.1 seconds. Just after the commit, the copy goes on, after 17.2 seconds.
- The machine is killed after the commit, before the copy was heard: the original goes on, after 0.9 seconds.
- The old server restarts, or only its Docker, or the watcher is killed ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52326245117), `test/outage.py restart`): a client was answered again 1.6 seconds after Docker had restarted, and 12 seconds after the old server had started again, whether the container slept at that time or not. With the watcher killed while the container slept, the next request took 4.8 seconds.
- One server that has both Docker and all of virtax starts again ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52324790960), `test/outage.py alone`). A container that slept meanwhile answers 14 seconds after the start, with its memory. One that was awake answers after 28 seconds, as a new process with all its files: for its machine it was a power cut.
- A compose stack with a web server and its database moves, sleeps, and goes through two restarts of the old server ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52323593131), `test/outage.py shop`).
- virtax's storage pool is short of room, or full ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52265650179), `test/full.py`): transplant refuses a point, a fork, a sleep and a way back within 0.7 seconds, and the program goes on. A move into a pool that is full gives up after 20 seconds, and the original goes on. Its clients waited 24 ms at most.

## More tests

Forks, points, sleep and rollback as such (`test/payoff.py`), and a stack whose machine is stopped, started and killed after the move (`test/stack.py`, both in [this run](https://github.com/foggysteam/virtax-entry/actions/runs/52324636126)). In that run also a stack of which two containers have moved, and which `docker compose` takes down and up three times: both were found again 1.0 seconds after `up` had ended, or sooner, by name and at their published ports. And a container that leaves, with Docker stopped behind it ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52262040081), `test/leave.py`).

## Which programs

[`test/images.py`](test/images.py) takes 40 images as they come from Docker Hub, in Go, Java, C, C++, Rust, Erlang, .NET, Node, PHP, Ruby and Python, and moves each while a client goes on asking on one connection (for MySQL and MariaDB, on a new one each time). All 40 moved, 39 of them at the first try in this round. influxdb failed once and moved in the next run ([Limits](LIMITS.md#the-move)). The runs: [1](https://github.com/foggysteam/virtax-entry/actions/runs/52224552678), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52224923997), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52235649488), [4](https://github.com/foggysteam/virtax-entry/actions/runs/52225207347), [5](https://github.com/foggysteam/virtax-entry/actions/runs/52225691035), [6](https://github.com/foggysteam/virtax-entry/actions/runs/52225890625). Eight of the CRIU patches exist because of programs that could not move at first: whatever is built with a current Go, .NET, ClickHouse, CouchDB and Envoy.
