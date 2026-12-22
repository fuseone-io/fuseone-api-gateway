"""TCP upstream for the stream proxy conformance cases.

Each port named on the command line answers every line it reads with
"<port>:<line>". A port given as "<port>/banner" first greets the client with
"banner <port>" (a server-speaks-first protocol, as SMTP or MySQL)."""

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


async def main():
    servers = []
    for arg in sys.argv[1:]:
        port, _, kind = arg.partition("/")
        servers.append(serve(int(port), kind == "banner"))
    await asyncio.gather(*servers)


asyncio.run(main())
