# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""TCP and UDP upstream for the stream proxy conformance cases.

Each port named on the command line answers every line it reads with
"<port>:<line>". A port given as "<port>/banner" first greets the client with
"banner <port>" (a server-speaks-first protocol, as SMTP or MySQL).

A port given as "<port>/udp" answers each datagram with
"<port>:<sender port>:<datagram>", twice when the datagram starts with "2x"."""

import asyncio
import sys


async def serve(port, banner):
    async def handle(reader, writer):
        try:
            if banner:
                writer.write(f"banner {port}\n".encode())
                await writer.drain()
            while line := await reader.readline():
                writer.write(f"{port}:".encode() + line)
                await writer.drain()
        except ConnectionError:
            pass
        finally:
            writer.close()

    server = await asyncio.start_server(handle, "0.0.0.0", port)
    async with server:
        await server.serve_forever()


class Datagrams(asyncio.DatagramProtocol):
    def __init__(self, port):
        self.port = port

    def connection_made(self, transport):
        self.transport = transport

    def datagram_received(self, data, addr):
        out = f"{self.port}:{addr[1]}:".encode() + data
        for _ in range(2 if data.startswith(b"2x") else 1):
            self.transport.sendto(out, addr)


async def serve_udp(port):
    loop = asyncio.get_running_loop()
    await loop.create_datagram_endpoint(lambda: Datagrams(port), local_addr=("0.0.0.0", port))
    await asyncio.Event().wait()


async def main():
    servers = []
    for arg in sys.argv[1:]:
        port, _, kind = arg.partition("/")
        if kind == "udp":
            servers.append(serve_udp(int(port)))
        else:
            servers.append(serve(int(port), kind == "banner"))
    await asyncio.gather(*servers)


asyncio.run(main())
