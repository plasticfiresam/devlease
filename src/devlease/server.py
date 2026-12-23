"""Local web page: the device registry, who holds what, memory, and cache cleaning."""
import json
import re
import sqlite3
import sys
import threading
import time
from contextlib import closing
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from socketserver import TCPServer

from . import backends, controls, idle, pool, system
from .db import connect
from .page import PAGE


class Handler(BaseHTTPRequestHandler):
    server_version = "devlease"

    def log_message(self, *args):
        pass

    @property
    def con(self):
        """One connection per request, closed when the request ends."""
        if getattr(self, "_con", None) is None:
            self._con = connect()
        return self._con

    def finish(self):
        if getattr(self, "_con", None) is not None:
            self._con.close()
        super().finish()

    # The page is local, but any website can make the browser send requests to localhost.
    # A custom header forces a CORS preflight that this server never answers, and the Host
    # check stops DNS rebinding.
    def _trusted(self) -> bool:
        host = (self.headers.get("Host") or "").rsplit(":", 1)[0]
        return host in ("127.0.0.1", "localhost", "[::1]")

    def _send(self, code, body, ctype="application/json", *, metrics_at=None):
        data = body if isinstance(body, bytes) else json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Cache-Control", "no-store")
        if metrics_at is not None:
            self.send_header("X-Devlease-Metrics-At", str(metrics_at))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if not self._trusted():
            return self._send(403, {"error": "bad host"})
        if self.path == "/":
            return self._send(200, PAGE, "text/html; charset=utf-8")
        if self.path == "/api/state":
            data = pool.state(self.con)
            metrics, sampled_at = self.server.metrics.sample()
            data.update(metrics)
            return self._send(200, data, metrics_at=sampled_at)
        if self.path.startswith("/api/caches"):
            fresh = "refresh=1" in self.path
            out = [{"key": k, "label": c["label"], "note": c["note"], "size": system.cache_size(k, 0 if fresh else 3600)}
                   for k, c in system.CACHES.items()]
            return self._send(200, out)
        self._send(404, {"error": "not found"})

    def do_POST(self):
        if not self._trusted() or self.headers.get("X-Devlease") != "1":
            return self._send(403, {"error": "forbidden"})
        try:
            length = int(self.headers.get("Content-Length") or 0)
            if not 0 <= length <= 16384:
                return self._send(400, {"error": "invalid request size"})
            body = json.loads(self.rfile.read(length) or b"{}")
            if not isinstance(body, dict):
                return self._send(400, {"error": "expected a JSON object"})
        except (ValueError, TypeError):
            return self._send(400, {"error": "invalid JSON request"})
        con = self.con
        try:
            if m := re.fullmatch(r"/api/devices/(\d+)/(start|shutdown|apps|uninstall)", self.path):
                generation = body.get("generation") if m[2] == "uninstall" else None
                if m[2] == "uninstall" and type(generation) is not int:
                    raise pool.BadRequest("Refresh apps before confirming removal.")
                return self._send(200, controls.operate(
                    con, int(m[1]), m[2], app_id=body.get("app_id"), confirm=body.get("confirm"),
                    generation=generation))
            if m := re.fullmatch(r"/api/leases/(\d+)/release", self.path):
                return self._send(200, pool.release(con, int(m[1]), source="web"))
            if m := re.fullmatch(r"/api/requests/(\d+)/(approve|reject)", self.path):
                return self._send(200, pool.decide(con, int(m[1]), m[2] == "approve"))
            if m := re.fullmatch(r"/api/caches/([\w-]+)/clean", self.path):
                if m[1] not in system.CACHES:
                    return self._send(404, {"error": "unknown cache"})
                return self._send(200, system.clean_cache(m[1], bool(body.get("force"))))
            if self.path == "/api/sync":
                for kind in pool.KINDS:
                    try:
                        controls.refresh(con, kind)
                    except Exception as e:
                        return self._send(500, {"error": f"{kind}: {e}"})
                return self._send(200, {"status": "ok"})
        except pool.BadRequest as e:
            return self._send(400, {"error": str(e)})
        except (backends.BackendError, OSError, ValueError) as e:
            return self._send(500, {"error": str(e)})
        self._send(404, {"error": "not found"})


class _LoopbackServer(ThreadingHTTPServer):
    def server_bind(self):
        # HTTPServer looks up the FQDN synchronously, delaying lease expiry if DNS stalls.
        TCPServer.server_bind(self)
        self.server_name, self.server_port = self.server_address


def make_server(port: int) -> ThreadingHTTPServer:
    # WAL setup precedes BEGIN IMMEDIATE. Finish it before discovery, maintenance
    # and the first HTTP request can race to initialize the same registry.
    connect().close()
    server = _LoopbackServer(("127.0.0.1", port), Handler)
    server.metrics = system.Metrics()
    return server


def serve(port: int) -> None:
    server = make_server(port)
    print(f"devlease: http://127.0.0.1:{server.server_address[1]}", flush=True)
    stop = threading.Event()
    threading.Thread(target=_maintain, args=(stop,), daemon=True).start()
    threading.Thread(target=_rescan, args=(stop,), daemon=True).start()
    try:
        with server:
            server.serve_forever()
    finally:
        stop.set()


def _rescan(stop: threading.Event) -> None:
    """Run inventory and idle checks independently of HTTP traffic and lease expiry.

    Each platform has its own next scan deadline and observation history. A
    failed scan discards only that platform's idle timers and retries in 30
    seconds. Discovery and shutdown can block, so they must not run in the
    maintenance thread responsible for expiring leases.
    """
    due = dict.fromkeys(pool.KINDS, 0)
    monitors = {kind: idle.Monitor() for kind in pool.KINDS}
    while not stop.is_set():
        for kind in pool.KINDS:
            if time.time() < due[kind]:
                continue
            try:
                with closing(connect()) as con:
                    due[kind] = min(monitors[kind].scan(con, kind), time.time() + 30)
            except (sqlite3.Error, OSError, RuntimeError, ValueError) as e:
                monitors[kind] = idle.Monitor()
                print(f"devlease: cannot scan {kind} for idle devices: {e}", file=sys.stderr)
                due[kind] = time.time() + 30
        stop.wait(max(0, min(due.values()) - time.time()))


def _maintain(stop: threading.Event) -> None:
    while not stop.is_set():
        try:
            with closing(connect()) as con:
                pool.maintain(con, source="serve")
        except (sqlite3.Error, OSError) as e:
            print(f"devlease: registry maintenance failed: {e}", file=sys.stderr)
        stop.wait(3)
