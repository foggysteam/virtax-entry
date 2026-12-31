# transplant

**Moves a running Docker container into a [virtax](https://virtax.dev) microVM, without restarting it.**

The same processes go on, with the same memory and the same open connections. The people and programs that use it stay connected.

![A shop pays into a Postgres in Docker. The database moves into a virtax machine, stands still for a moment while payments wait, and goes on there. No payment fails.](docs/pictures/move.gif)

<sub>A real move, drawn from [its recording](https://github.com/foggysteam/virtax-entry/actions/runs/52409285021). One payment in six is drawn as a dot. The copying is sped up, and the pause slowed down.</sub>

It is for a Postgres, a Redis or any other service that runs in plain Docker, has to get into virtax, and should not wait for a quiet night. Nothing needs to be prepared. The image stays as it is, and clients keep the address that they have.

```sh
transplant move my-db --rehearse   # a trial: everything but the last step
transplant move my-db              # the move
```

## What you can do then

virtax can copy a running machine and put it away, memory and all. transplant gives that to a container that is already in use, and keeps its clients connected meanwhile.

<table>
<tr>
<td width="50%"><img src="docs/pictures/fork.svg" alt="A database with three copies beside it"><br><b>Fork it.</b> Try the risky change on a copy with the same memory, while the original goes on.</td>
<td width="50%"><img src="docs/pictures/sleep.svg" alt="A sleeping database, with its client still connected"><br><b>Let it sleep.</b> It wakes when somebody asks something. In the demo the answer came after 0.4 seconds.</td>
</tr>
<tr>
<td><img src="docs/pictures/back.svg" alt="A database that goes back to an earlier point"><br><b>Take it back.</b> Undo a mistake, and find the database at the same address.</td>
<td><img src="docs/pictures/leave.svg" alt="Clients that reach the machine directly, and an old server that is switched off"><br><b>Leave the old server.</b> Give the container an address of its own, and switch the old server off.</td>
</tr>
</table>

## In numbers

<table>
<tr><td align="right"><b>0.63&nbsp;s</b></td><td>That long a Postgres stood still, with 300 payments a second coming in. Docker and virtax were on one server here. <a href="https://github.com/foggysteam/virtax-entry/actions/runs/52670447045">All 17,161 payments</a> were there afterwards, each of them once.</td></tr>
<tr><td align="right"><b>40</b></td><td><a href="docs/measurements.md#which-programs">Images from Docker Hub</a> move as they are, MySQL, MongoDB and ClickHouse among them.</td></tr>
<tr><td align="right"><b>340</b></td><td>Times it was <a href="docs/measurements.md#killed-at-every-moment">killed or stopped on purpose</a> in the middle of its work. Each time exactly one copy went on.</td></tr>
<tr><td align="right"><b>21</b></td><td><a href="criu/">Patches to CRIU</a>, the program that writes processes down and makes them again, were needed for this.</td></tr>
</table>

Every number comes from a public run that you can open and repeat: [Measurements](docs/measurements.md).

## Why it is hard

- **Two copies exist, and only one may ever answer.** One step in the old server's kernel decides which, even if transplant is killed or the power goes in the middle.
- **Nobody may notice.** While the program stands still, what clients send waits in the kernel.
- **The other side has another kernel**, and a database is many processes that share their memory and write all the time.
- **A fork wakes up with the original's connections and secrets.** It must never speak to the original's clients.

## How it works

![The old server keeps the address and one switch that says which copy may answer. The machine in virtax has the same processes, memory and connections.](docs/pictures/overview.svg)

Files and memory are copied while the program works, then again only what has changed, until little is left. Then the program stops for a moment, the last changes go across, and the copy starts. Until the switch is turned, the original can always go on.

[How it works](docs/how-it-works.md) has the whole design, and says where to look in the code.

## Try it

**Without a server:** fork this repository, open *Actions* and allow workflows there, choose *demo* and press *Run workflow*. It installs virtax on GitHub's machine and runs the whole demo there, in 5 to 7 minutes.

**On a virtax server with Docker:** `demo/run.sh` (tested with virtax 0.1.24 and [0.1.28](docs/measurements.md#on-virtax-0128))

[Usage](docs/usage.md) has the other ways, all commands, and what to do about Docker Compose.

## Limits to know first

- There is no way back to Docker, only to a point in virtax. So rehearse first.
- The old server stays in the path until the container [leaves it](docs/usage.md#without-the-old-server).
- What clients and the container say to each other is not encrypted between the two servers, unless they use TLS.
- Some containers cannot move, such as privileged ones. transplant refuses them, and says why.
- A fork can do real things: it has the original's secrets, and the internet unless you say `--no-internet`.

[Limits](docs/limits.md) has all that I know of.

## What is new, and whose work it uses

Everything in this repository was written during the hackathon, from 25 December 2026. Moving processes with CRIU is not new, and neither is the live migration of whole machines. I have found no other tool that anybody can run which takes a live container from a plain Docker host into a microVM with another kernel, with its connections. [What exists already](docs/how-it-works.md#what-is-new-and-what-is-not)

It uses [CRIU](https://github.com/checkpoint-restore/criu) (GPL-2.0, as are [my patches](criu/) to it), [runc](https://github.com/opencontainers/runc) (Apache-2.0), [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) (BSD-3-Clause) and [virtax](https://github.com/boxd-sh/virtax). The rest is mine, under the [Functional Source License](LICENSE): free to use, for companies too, but not in a commercial product or service that competes with it. Each version becomes MIT after two years.
