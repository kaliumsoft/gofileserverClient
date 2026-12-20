#!/usr/bin/env python3
"""TCP proxy that throttles server->client bytes and drops connections.

Put it between the client and the server to test slow "internet" downloads
and mid-transfer connection loss. Byte-level, so it works for any HTTP.

  python3 slow_proxy.py --listen 0.0.0.0:18090 --target 127.0.0.1:18080 \
      --rate-mbps 2 --reset-every-mb 300

--rate-mbps    cap on server->client bytes per second (MiB/s); 0 = no cap
--reset-every-mb  close the client connection after this many MiB of
                  server->client data on each connection; 0 = never
Stdlib only.
"""
import argparse, socket, threading, time


def pump_limited(src, dst, rate, reset_after, stats):
    sent = 0
    window_start, window_bytes = time.monotonic(), 0
    while True:
        data = src.recv(64 * 1024)
        if not data:
            return
        if reset_after and sent + len(data) > reset_after:
            cut = reset_after - sent
            dst.sendall(data[:cut])
            stats["resets"] += 1
            raise ConnectionResetError("reset-every-mb reached")
        if rate:
            # Sleep so the average over 1 s windows stays at `rate` bytes.
            now = time.monotonic()
            if now - window_start >= 1.0:
                window_start, window_bytes = now, 0
            window_bytes += len(data)
            allowed = rate * (now - window_start + 1e-9)
            if window_bytes > allowed:
                time.sleep((window_bytes - allowed) / rate)
        dst.sendall(data)
        sent += len(data)


def handle(client, target, rate, reset_after, stats):
    try:
        server = socket.create_connection(target)
    except OSError:
        client.close()
        return

    def up():
        try:
            while True:
                data = client.recv(64 * 1024)
                if not data:
                    break
                server.sendall(data)
        except OSError:
            pass
        finally:
            try:
                server.shutdown(socket.SHUT_WR)
            except OSError:
                pass

    t = threading.Thread(target=up, daemon=True)
    t.start()
    try:
        pump_limited(server, client, rate, reset_after, stats)
    except OSError:
        pass
    finally:
        for s in (client, server):
            try:
                s.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            s.close()


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--listen", default="0.0.0.0:18090")
    p.add_argument("--target", default="127.0.0.1:18080")
    p.add_argument("--rate-mbps", type=float, default=0)
    p.add_argument("--reset-every-mb", type=float, default=0)
    a = p.parse_args()
    lh, lp = a.listen.rsplit(":", 1)
    th, tp = a.target.rsplit(":", 1)
    rate = int(a.rate_mbps * 1024 * 1024)
    reset_after = int(a.reset_every_mb * 1024 * 1024)
    stats = {"resets": 0}
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind((lh, int(lp)))
    srv.listen(64)
    print(f"proxy {a.listen} -> {a.target} rate={a.rate_mbps} MiB/s reset-every={a.reset_every_mb} MiB", flush=True)
    while True:
        c, _ = srv.accept()
        threading.Thread(target=handle, args=(c, (th, int(tp)), rate, reset_after, stats), daemon=True).start()


if __name__ == "__main__":
    main()
