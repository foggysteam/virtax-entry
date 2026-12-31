# Measurements

All of this ran on GitHub's standard runner, with virtax 0.1.24 unless it says otherwise: 4 processors, which run Docker, virtax, the load and the machine all at once. There is a link to each run, which names its commit. What has changed in the code since then is in this repository's history. (GitHub shows the log to whoever is signed in there.) To repeat one, fork this repository: *Actions*, *demo*, with the command as input. Tests that need more than one server say *cluster* or *outage* here, which is the second input: then the servers are virtual machines on the runner. That takes an Intel processor. If GitHub gives the run another one, it cancels itself at once, and has to be started again.

## Moved while in use

| Moved while in use | Stood still for | Longest wait of a client |
| - | - | - |
| Postgres 18: transactions, and one that stays open | 0.54 s | 0.59 s |
| Redis 8: pipelines, blocking pops, a subscriber | 0.32 s | 0.28 s |
| A WebSocket chat on Node 24 | 0.32 s | 0.37 s |
| A UDP service, asked 200 times a second | 0.27 s | 0.26 s |
| 96 MiB of shared memory, written by processes that end at once | 0.38 s | 1.04 s, of which its own work is a part: it reads all 32,768 pages |
| 2,000 open connections | 0.93 s | not measured |
| The demo's Postgres, with 300 payments a second | 0.63 s | 0.66 s |
| Postgres with 1 GiB in its shared buffers, 20 clients | 0.96 s | 0.97 s |

These are the slowest of three runs, each with a rehearsal and a move ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52659723245), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52389449660), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52390473992), and the demo: [1](https://github.com/foggysteam/virtax-entry/actions/runs/52670447045), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52390662250), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52391194100)). The commands are `python3 -u test/real.py`, `test/crowd.py`, `test/large.py` and `demo/run.sh`. "Stood still" is the last pause, and its clock begins before Docker is even asked to pause, so a client can wait for less than that. The rounds before it stop the program as well, for a moment each, and clients are answered in between: four times for 0.07 to 0.08 seconds in the move [shown here](usage.md#the-demo). The pause grows with the memory, because in it every shared page is compared once more, and the marks of all others are read: from 0.27 seconds to 0.91 for 1 GiB in the table below. No request was lost in any of them, and no connection broke.

The whole move takes longer, while the program goes on: 28, 29 and 115 seconds for the Postgres with 1 GiB, nearly all of it for its files, because the copy gives way when the disk is busy. Its rounds stopped it five to six times before the pause, for 0.19 seconds at most and 0.87 together.

**Larger databases** moved once each, in the same way: a Postgres stood still for 1.24 seconds with 2 GiB in its shared buffers, for 1.54 with 4 GiB ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52407816431), whose 5 GiB did not fit into virtax's storage), and for 2.51 with 5 GiB ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52413047544)). Clients waited for up to 1.27, 1.57 and 2.53 seconds. The last one took 11 minutes, because the copy of its 10 GiB of files gave way to a busy disk. The original and its machine share the runner's 16 GiB of memory until the end.

**A database that writes its memory to its disk during the move** leaves much to copy at the end. So its files are copied again until little is left, like its memory. With a checkpoint placed into the move on purpose, on virtax 0.1.28, a Postgres with 5 GiB in its shared buffers stood still for [2.1 seconds](https://github.com/foggysteam/virtax-entry/actions/runs/52874614786), and every payment was there. Without those further copies the same move [was given up](https://github.com/foggysteam/virtax-entry/actions/runs/52873794066) after 30 seconds, and the original went on. Such a move takes longer: 19 minutes there, with 14 short stops of up to 0.84 seconds before the pause.

**Between two real servers** (30 December, commit 271f7eb): two rented machines with 4 processors each, virtax alone on one of them, and the old server a virtual machine on the other. That is not a run that you can open, but the commands are the same. The demo's Postgres stood still for 0.68 and 0.67 seconds in two takes, and none of the 37,907 and 27,724 payments was lost, through a killed move, three forks, a sleep, a way back, and an old server that was switched off. The video is drawn from the first. The programs of `test/real.py` stood still for 0.35 to 0.58 seconds, and a Postgres for 0.93 with 1 GiB in its shared buffers, for 1.19 with 2, and for 1.48 with 4.

## Killed at every moment

After every try exactly one copy went on, the right one, and nothing was lost or done twice. Some tries came too late, so there are fewer hits than tries.

| Killed or stopped | Tries | Hits | Repeat it with |
| - | - | - | - |
| Mover killed before and after each of the 12 steps, while it waits for the disk, and when all is done, with and without its guard | [54](https://github.com/foggysteam/virtax-entry/actions/runs/52661098922) | 54 | `python3 -u test/chaos.py --steps` |
| Mover, guard, CRIU, agent or machine killed at a random moment | [45](https://github.com/foggysteam/virtax-entry/actions/runs/52661098922) and [90](https://github.com/foggysteam/virtax-entry/actions/runs/52661782329) | 113 | `python3 -u test/chaos.py --random 90` |
| The same, only in the moments between the commit and the end | [40](https://github.com/foggysteam/virtax-entry/actions/runs/52662205826) | 40 | `python3 -u test/chaos.py --late 40` |
| Ctrl-C, a closed terminal, a service manager's stop | [60](https://github.com/foggysteam/virtax-entry/actions/runs/52671671229) | 58 | `python3 -u test/chaos.py --only stop --random 60` |
| `sleep`, `wake` and `back` killed at each step, and at random | [32](https://github.com/foggysteam/virtax-entry/actions/runs/52404388949) | 32 | `python3 -u test/nights.py` |
| `leave` killed at each step, and at random | [33](https://github.com/foggysteam/virtax-entry/actions/runs/52663905845) | 30 | `python3 -u test/leave.py --kills 22` |
| Power cut on the old server, at seven moments of a move ([three](https://github.com/foggysteam/virtax-entry/actions/runs/52666540250), [four](https://github.com/foggysteam/virtax-entry/actions/runs/52667026580)) | 7 | 7 | `python3 -u test/outage.py power`, with *outage* |
| The same on one server that has both Docker and all of virtax, at six moments ([three](https://github.com/foggysteam/virtax-entry/actions/runs/52667265280), [three](https://github.com/foggysteam/virtax-entry/actions/runs/52667550400)) | 6 | 6 | the same, with *alone* |

In the first four rows a small counter moves that keeps everything in memory, because that shows best what was lost or done twice. It answered 2.4 million requests meanwhile, and the longest that a client waited was 1.29 seconds.

## The pause against the memory of a program

The middle of three moves each ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52669956810), `test/pause.py`):

| In memory | Stood still for | If all of it were copied in the pause |
| - | - | - |
| nothing | 0.27 s | 0.4 s |
| 256 MiB | 0.38 s | 2.7 s |
| 1 GiB | 0.91 s | 6.4 s |
| 1 GiB, and it writes 40 MiB a second | 0.92 s | |

## Other things that go wrong

Nothing that a client had been told was lost in any of them.

- A step of the move fails, and in half of the tries so does cleaning up after it: in six tries the original went on four times and the copy twice, and a client waited 0.35 seconds at most ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52671671229), `test/unhappy.py`, also for the next two).
- The network to the machine is cut for 17 seconds. If the program stands still at that moment, in the pause or in a round before it, the original goes on, and a client waits 4.2 seconds. Just after the commit, the copy goes on, after 17.2 seconds.
- The machine is killed right after the commit, before the copy was heard: the original goes on, after 1.1 seconds.
- The machine is killed shortly before the pause or in it, 219 times ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52628974671), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52663041317), `python3 -u test/chaos.py --only "the machine" --near --random 130`): a client waited 1.29 seconds at most. The copy had already taken over in 3 of them. Then the memory is lost with the machine, and the container starts again from its files when the machine does. These are not among the 340 above.
- The old server restarts, or only its Docker, or the watcher is killed ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52381212826), `test/outage.py restart`): a client was answered again 1.2 seconds after Docker had restarted, and 10 seconds after the old server had started again, whether the container slept at that time or not. With the watcher killed while the container slept, the next request took 3.7 seconds.
- One server that has both Docker and all of virtax starts again ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52658846358), `test/outage.py alone`). A container that slept meanwhile answers 14 seconds after the start, with its memory. One that was awake answers after 22 seconds, as a new process with all its files: for its machine it was a power cut.
- A compose stack with a web server and its database moves, sleeps, and goes through two restarts of the old server ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52658182866), `test/outage.py shop`).
- virtax's storage pool is short of room, or full ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52669767334), `test/full.py`): transplant refuses a point, a fork, a sleep, a way back and a move within 0.8 seconds, and the program goes on. If somebody fills the pool during a move, that ends within a second, and the original goes on. Its clients waited 28 ms at most.
- In a cluster, the machine's worker has used up its share of the pool, and another has 47 GiB left ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52668710464), `test/share.py`): a move onto the full one is refused before it copies anything, one that is under way ends by itself, and the same container then moves to the other worker.

## Databases that do not wait for their disk

MySQL and MariaDB hand their reads and writes to the disk, past the page cache, and go on. When such a container is stopped, the disk is not: it still writes into its files and into its memory. So each stop waits until the disk is done.

- [`test/mysql.py`](../test/mysql.py): both, with data four times as large as the memory that they have for it. Six clients pay into it and two read large parts of it. After 6 moves every payment that was confirmed was there, once, and every page of the tables was whole. On a disk that is held back to 3,000 reads and 3,000 writes a second they stood still for 0.7 to 1.6 seconds, and where they wrote as fast as the disk took it, for 3.0 to 3.1 ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52659606850)). That depends on the server's disk: in another run, on the same kind of server, it was up to 5.6 ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52495397641)).
- [`test/direct.py`](../test/direct.py): a program that has up to 64 such requests under way at any moment, and knows what has to be in each block of its files and in each page of its memory. In 12 moves nothing was missing and nothing was wrong ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52658891336)). With a version that does not wait, some of its requests never came to an end in 3 of 7 moves ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52339307447)). MySQL and MariaDB showed no damage in six moves with that version ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52342540422)), so for them the wait is a precaution.

## Files that need not be read again

While the program stands still, a move reads only the files, and in large ones only the parts, that may have changed since the last pass. It knows that from time stamps, from what the program has mapped, and from the kernel's tracing. With `TRANSPLANT_DOUBT=yes` the last pass reads everything all the same, and ends the move if anything had changed that nothing had told of. In 34 moves of databases, web servers and test programs under load it found no such thing (runs [1](https://github.com/foggysteam/virtax-entry/actions/runs/52392968248), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52656305926), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52394594847), [4](https://github.com/foggysteam/virtax-entry/actions/runs/52397230323)).

## More tests

Forks, points, sleep and rollback as such (`test/payoff.py`), and a stack whose machine is stopped, started and killed after the move (`test/stack.py`, both in [this run](https://github.com/foggysteam/virtax-entry/actions/runs/52658428258)). In that run also a stack of which two containers have moved, and which `docker compose` takes down and up three times: both were found again 1.5 seconds after `up` had ended, or sooner, by name and at their published ports. And a container that leaves, with Docker stopped behind it ([run](https://github.com/foggysteam/virtax-entry/actions/runs/52262040081), `test/leave.py`).

## Which programs

[`test/images.py`](../test/images.py) takes 40 images as they come from Docker Hub, in Go, Java, C, C++, Rust, Erlang, .NET, Node, PHP, Ruby and Python, and moves each while a client goes on asking on one connection (for MySQL and MariaDB, on a new one each time). All 40 moved, 39 of them at the first try in this round. influxdb failed once and moved in the next run ([Limits](limits.md#the-move)). The runs: [1](https://github.com/foggysteam/virtax-entry/actions/runs/52224552678), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52224923997), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52235649488), [4](https://github.com/foggysteam/virtax-entry/actions/runs/52225207347), [5](https://github.com/foggysteam/virtax-entry/actions/runs/52225691035), [6](https://github.com/foggysteam/virtax-entry/actions/runs/52225890625). Eight of the CRIU patches exist because of programs that could not move at first: whatever is built with a current Go, .NET, ClickHouse, CouchDB and Envoy.

## On virtax 0.1.28

The numbers above are from virtax 0.1.24, unless it says otherwise. On 31 December 2026 the tests ran again on 0.1.28, the newest release on that day, with [commit e8b201d](https://github.com/foggysteam/virtax-entry/commit/e8b201d). All 42 of them passed, two of them at the second try: at the first, the installation alone took about 20 of the 25 minutes that a run may take. The versions in between are untested.

| Postgres stood still for | virtax 0.1.24 | virtax 0.1.28 |
| - | - | - |
| The demo's, with 300 payments a second | up to 0.63 s | [0.46 s](https://github.com/foggysteam/virtax-entry/actions/runs/52880283181), [0.55 s](https://github.com/foggysteam/virtax-entry/actions/runs/52851376712) |
| 1 GiB in its shared buffers, 20 clients | up to 0.96 s | [0.74 s](https://github.com/foggysteam/virtax-entry/actions/runs/52879224994), [0.80 s](https://github.com/foggysteam/virtax-entry/actions/runs/52851458134) |
| 2 GiB | 1.24 s | [0.88 s](https://github.com/foggysteam/virtax-entry/actions/runs/52879183868), [1.12 s](https://github.com/foggysteam/virtax-entry/actions/runs/52869903745) |
| 4 GiB | 1.54 s | [1.02 s](https://github.com/foggysteam/virtax-entry/actions/runs/52879183868), [1.55 s](https://github.com/foggysteam/virtax-entry/actions/runs/52869903745) |
| 5 GiB | 2.51 s | 1.7 to 2.0 s in 4 moves ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52901862177), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52901881377), [3](https://github.com/foggysteam/virtax-entry/actions/runs/52902661164), [4](https://github.com/foggysteam/virtax-entry/actions/runs/52901920042)), and [11.4 s](https://github.com/foggysteam/virtax-entry/actions/runs/52869903745) in one, before its files were copied until little was left |

Where there are two numbers, the second is from the code before that commit, and so are moves 1 and 2 with 5 GiB.

With 5 GiB, the runner's 16 GiB of memory are hardly enough for the original and its machine. transplant refused 4 of 11 such moves before the pause, because too much of the database was in swap ([1](https://github.com/foggysteam/virtax-entry/actions/runs/52902724936), [2](https://github.com/foggysteam/virtax-entry/actions/runs/52879183868), which is red for that reason, although its 2 and 4 GiB moved).

The runs, by the names that I gave them: [after](https://github.com/foggysteam/virtax-entry/actions/runs/52879204916), [alone](https://github.com/foggysteam/virtax-entry/actions/runs/52882474366), [away](https://github.com/foggysteam/virtax-entry/actions/runs/52881541211), [cluster](https://github.com/foggysteam/virtax-entry/actions/runs/52881523997), [clusterleave](https://github.com/foggysteam/virtax-entry/actions/runs/52882175807), [demo1](https://github.com/foggysteam/virtax-entry/actions/runs/52880283181), [direct](https://github.com/foggysteam/virtax-entry/actions/runs/52880427871), [doubt2](https://github.com/foggysteam/virtax-entry/actions/runs/52882587690), [far](https://github.com/foggysteam/virtax-entry/actions/runs/52882771567), [full](https://github.com/foggysteam/virtax-entry/actions/runs/52883081701), [images1](https://github.com/foggysteam/virtax-entry/actions/runs/52883174322), [images2](https://github.com/foggysteam/virtax-entry/actions/runs/52883683429), [images3](https://github.com/foggysteam/virtax-entry/actions/runs/52883947661), [images4](https://github.com/foggysteam/virtax-entry/actions/runs/52884174850), [images5](https://github.com/foggysteam/virtax-entry/actions/runs/52884628463), [images6](https://github.com/foggysteam/virtax-entry/actions/runs/52884945495), [late](https://github.com/foggysteam/virtax-entry/actions/runs/52885225145), [leave](https://github.com/foggysteam/virtax-entry/actions/runs/52885367580), [leavekills](https://github.com/foggysteam/virtax-entry/actions/runs/52885836461), [left](https://github.com/foggysteam/virtax-entry/actions/runs/52886073015), [lost](https://github.com/foggysteam/virtax-entry/actions/runs/52886800109), [many](https://github.com/foggysteam/virtax-entry/actions/runs/52880905049), [mysql](https://github.com/foggysteam/virtax-entry/actions/runs/52880448620), [near](https://github.com/foggysteam/virtax-entry/actions/runs/52886775719), [neighbour](https://github.com/foggysteam/virtax-entry/actions/runs/52887095030), [nights](https://github.com/foggysteam/virtax-entry/actions/runs/52888096539), [off](https://github.com/foggysteam/virtax-entry/actions/runs/52889006876), [pause](https://github.com/foggysteam/virtax-entry/actions/runs/52888846389), [power1](https://github.com/foggysteam/virtax-entry/actions/runs/52889150640), [power2](https://github.com/foggysteam/virtax-entry/actions/runs/52889119485), [powera1](https://github.com/foggysteam/virtax-entry/actions/runs/52890418979), [powera2](https://github.com/foggysteam/virtax-entry/actions/runs/52890375195), [race](https://github.com/foggysteam/virtax-entry/actions/runs/52890554813), [random](https://github.com/foggysteam/virtax-entry/actions/runs/52890931492), [real1](https://github.com/foggysteam/virtax-entry/actions/runs/52879224994), [rest](https://github.com/foggysteam/virtax-entry/actions/runs/52891345852), [rest2](https://github.com/foggysteam/virtax-entry/actions/runs/52891871875), [share](https://github.com/foggysteam/virtax-entry/actions/runs/52899324139), [shop](https://github.com/foggysteam/virtax-entry/actions/runs/52893241969), [steps](https://github.com/foggysteam/virtax-entry/actions/runs/52893372082), [stops](https://github.com/foggysteam/virtax-entry/actions/runs/52893629429), [unhappy](https://github.com/foggysteam/virtax-entry/actions/runs/52898594061).
