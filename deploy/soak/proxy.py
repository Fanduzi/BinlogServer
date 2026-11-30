#!/usr/bin/env python3
# input: control API on :9999 (GET /point with optional target/owner conditions, /status, /capabilities), PROXY_LINKS env subsetting which legs this process serves
# output: TCP forwarding 23306->src-a|src-b:3306, 23316->meta:3306, 29000->minio|http503; repoint switches new connections, cut=1 also resets live ones
# pos: the link every soak server path crosses; netem/cut/half-open faults are applied to its eth0 with tc/iptables by scripts/soak/inject.sh; the compose stack splits the meta leg into a dedicated proxy-meta container so bulk binlog/object traffic cannot starve control-plane writes under the GIL
# note: if this file changes, update this header and scripts/soak/README.md.
import json
import os
import re
import socket
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlparse, parse_qs

BIND = "0.0.0.0"
LINKS = {
    "source": {"port": 23306, "targets": {"a": ("src-a", 3306), "b": ("src-b", 3306)}},
    "meta": {"port": 23316, "targets": {"meta": ("meta", 3306), "gone": ("127.0.0.1", 1)}},
    "minio": {"port": 29000, "targets": {"minio": ("s3mock", 9090), "http503": ("http503", 9000), "gone": ("127.0.0.1", 1)}},
}
_only = os.environ.get("PROXY_LINKS", "").strip()
if _only:
    LINKS = {n: LINKS[n] for n in _only.split(",") if n in LINKS}
STATE = {name: next(iter(link["targets"])) for name, link in LINKS.items()}
OWNER = {name: None for name in LINKS}
LIVE = {name: set() for name in LINKS}
LOCK = threading.Lock()


def pipe(a, b, tag):
    try:
        while True:
            data = a.recv(65536)
            if not data:
                break
            b.sendall(data)
    except OSError:
        pass
    finally:
        for s in (a, b):
            try:
                s.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
        with LOCK:
            LIVE[tag].discard(a)


def handle(conn, name):
    with LOCK:
        target_name = STATE[name]
        LIVE[name].add(conn)
    host, port = LINKS[name]["targets"][target_name]
    try:
        up = socket.create_connection((host, port), timeout=10)
        up.settimeout(None)
        if name == "meta":
            # A prepared statement close has no reply. Forward its following
            # request immediately instead of waiting for a delayed ACK.
            conn.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
            up.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
    except OSError:
        conn.close()
        with LOCK:
            LIVE[name].discard(conn)
        return
    threading.Thread(target=pipe, args=(conn, up, name), daemon=True).start()
    threading.Thread(target=pipe, args=(up, conn, name), daemon=True).start()


def listener(name):
    port = LINKS[name]["port"]
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind((BIND, port))
    srv.listen(128)
    while True:
        conn, _ = srv.accept()
        threading.Thread(target=handle, args=(conn, name), daemon=True).start()


class Ctrl(BaseHTTPRequestHandler):
    def do_GET(self):
        u = urlparse(self.path)
        if u.path == "/status":
            body = json.dumps({n: {"to": STATE[n], "live": len(LIVE[n])} for n in LINKS}).encode()
            self.send_response(200)
            self.end_headers()
            self.wfile.write(body)
            return
        if u.path == "/capabilities":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'{"conditional_switch":true,"conditional_switch_owner":true}')
            return
        if u.path == "/point":
            q = parse_qs(u.query, keep_blank_values=True)
            name, to = q.get("name", [""])[0], q.get("to", [""])[0]
            if name not in LINKS or to not in LINKS[name]["targets"]:
                self.send_error(400, "bad link/target")
                return
            expected = q.get("if")
            if expected is not None and (len(expected) != 1 or expected[0] not in LINKS[name]["targets"]):
                self.send_error(400, "bad expected target")
                return
            owner, expected_owner = q.get("owner"), q.get("if_owner")
            for token in (owner, expected_owner):
                if token is not None and (len(token) != 1 or not re.fullmatch(r"[0-9a-f]{32}", token[0])):
                    self.send_error(400, "bad owner token")
                    return
            with LOCK:
                if expected is not None and STATE[name] != expected[0]:
                    self.send_error(409, "target changed")
                    return
                if expected_owner is not None and OWNER[name] != expected_owner[0]:
                    self.send_error(409, "owner changed")
                    return
                STATE[name] = to
                OWNER[name] = owner[0] if owner is not None else None
                if q.get("cut", ["0"])[0] == "1":
                    for s in list(LIVE[name]):
                        try:
                            s.shutdown(socket.SHUT_RDWR)
                        except OSError:
                            pass
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_error(404)

    def log_message(self, *a):
        pass


for n in LINKS:
    threading.Thread(target=listener, args=(n,), daemon=True).start()
HTTPServer((BIND, 9999), Ctrl).serve_forever()
