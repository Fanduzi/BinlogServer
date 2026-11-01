#!/usr/bin/env python3
# input: isolated proxy container prefix and eight distinct localhost ports
# output: loopback-only TCP streams through docker exec into the internal network
# pos: optional smoke-only Docker Desktop internal-network forwarder
# note: if this file changes, update this header and scripts/soak/README.md.
"""Forward localhost sockets to the isolated Docker network via docker exec."""
import os
import re
import signal
import socket
import socketserver
import subprocess
import sys
import threading


REMOTE = """
import os, socket, sys, threading
s = socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=5)
s.settimeout(None)
def send():
    try:
        while True:
            data = os.read(0, 65536)
            if not data:
                break
            s.sendall(data)
    except OSError:
        pass
    finally:
        try:
            s.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
threading.Thread(target=send, daemon=True).start()
try:
    while True:
        data = s.recv(65536)
        if not data:
            break
        view = memoryview(data)
        while view:
            view = view[os.write(1, view):]
except OSError:
    pass
finally:
    s.close()
"""

stop = threading.Event()
children = set()
children_lock = threading.Lock()


class Forwarder(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True
    block_on_close = False

    def __init__(self, port, proxy, target):
        self.proxy = proxy
        self.target = target
        super().__init__(("127.0.0.1", port), Connection)


class Connection(socketserver.BaseRequestHandler):
    def handle(self):
        try:
            with children_lock:
                if stop.is_set():
                    return
                child = subprocess.Popen(
                    ["docker", "exec", "-i", self.server.proxy, "python3", "-u", "-c",
                     REMOTE, self.server.target[0], str(self.server.target[1])],
                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                    bufsize=0,
                )
                children.add(child)
        except OSError:
            return

        def send():
            try:
                while True:
                    data = self.request.recv(65536)
                    if not data:
                        break
                    view = memoryview(data)
                    while view:
                        view = view[os.write(child.stdin.fileno(), view):]
            except (OSError, ValueError):
                pass
            finally:
                try:
                    child.stdin.close()
                except OSError:
                    pass

        thread = threading.Thread(target=send, daemon=True)
        thread.start()
        try:
            while True:
                data = os.read(child.stdout.fileno(), 65536)
                if not data:
                    break
                self.request.sendall(data)
        except OSError:
            pass
        finally:
            try:
                self.request.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            child.terminate()
            try:
                child.wait(timeout=3)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait()
            child.stdout.close()
            thread.join(timeout=1)
            with children_lock:
                children.discard(child)


def main():
    if len(sys.argv) != 10 or not re.fullmatch(r"[a-z0-9][a-z0-9_-]{0,39}", sys.argv[1]):
        raise SystemExit("expected prefix and eight localhost ports")
    try:
        ports = [int(port) for port in sys.argv[2:]]
    except ValueError:
        raise SystemExit("invalid port")
    if len(set(ports)) != 8 or any(port < 1 or port > 65535 for port in ports):
        raise SystemExit("invalid or duplicate ports")
    targets = [("src-a", 3306), ("src-b", 3306), ("s3mock", 9090),
               ("proxy", 9999), ("proxy", 23306), ("cp", 8080),
               ("w1", 8081), ("w2", 8081)]
    servers = []
    started = []
    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    signal.signal(signal.SIGINT, lambda *_: stop.set())
    try:
        for port, target in zip(ports, targets):
            servers.append(Forwarder(port, sys.argv[1] + "-proxy", target))
        for server in servers:
            threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.2},
                             daemon=True).start()
            started.append(server)
        print("READY", flush=True)
        stop.wait()
    finally:
        stop.set()
        with children_lock:
            active = list(children)
        for child in active:
            child.terminate()
        for child in active:
            try:
                child.wait(timeout=3)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait()
        for server in servers:
            if server in started:
                server.shutdown()
            server.server_close()


if __name__ == "__main__":
    main()
