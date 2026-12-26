# The program under test: it counts what it was asked, in memory only. A request that is lost, or done twice, or done by
# another copy, shows as a wrong count. Its timers run on the monotonic clock, which differs between two hosts.
import asyncio, os, secrets, sys, time

secret, total, ballast = secrets.token_hex(4), 0, []


def kernel():
    with open("/proc/sys/kernel/osrelease") as f:
        return f.read().strip()


async def serve(reader, writer):
    global total
    kind, count = (await reader.readline()).decode().strip(), 0
    try:
        if kind == "push":
            while True:
                count += 1
                writer.write(f"{count} {secret} {kernel()} {time.monotonic():.3f}\n".encode())
                await writer.drain()
                await asyncio.sleep(0.02)
        while line := await reader.readline():
            count += 1
            total += 1
            writer.write(f"{line.decode().strip()} {count} {total} {secret} {kernel()} {time.monotonic():.3f}\n".encode())
            await writer.drain()
    except ConnectionError:
        pass
    writer.close()


async def scribble(mib, rate):
    # Memory that stays, and memory that is written all the time: MIB_IDLE and MIB_PER_SECOND.
    data = bytearray(os.urandom(1 << 20)) * mib
    ballast.append(data)
    at = 0
    while rate:
        for _ in range(max(1, rate * 256 // 50)):
            data[at] = (data[at] + 1) & 255
            at = (at + 4096) % len(data)
        await asyncio.sleep(0.02)


async def main():
    idle, rate = int(os.environ.get("MIB_IDLE", 0)), int(os.environ.get("MIB_PER_SECOND", 0))
    if idle:
        asyncio.create_task(scribble(idle, rate))
        await asyncio.sleep(0)
    server = await asyncio.start_server(serve, "0.0.0.0", 7000, backlog=512)
    async with server:
        await server.serve_forever()


asyncio.run(main())
