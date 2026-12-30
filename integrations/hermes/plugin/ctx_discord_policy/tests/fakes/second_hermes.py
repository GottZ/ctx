"""A stand-in for the second Hermes, as much of it as the broker uses: ``/health``, ``/health/detailed`` and the runs
API with keys, one run after the other in a conversation, and runs that a killed process leaves "unknown". Started as
a process by the broker's own keeper (``Member.path``), so everything around it is real. Standard library only.

A message says what its run does: ``HANG`` never ends and does not stop, ``MUTE`` makes the whole process answer
nothing from then on, ``SPIN`` the same while using a processor, ``SLOW <s>`` takes that long and can be stopped,
``LATE`` ends two seconds after it was stopped and uses a processor until then, ``WORK <s>`` uses one for that long and does not
stop, ``DIE`` ends the process, ``LEAVE``
starts a process in a session of its own, ``HOP <n>`` so many that start another and end, over and over (each writes a
byte into ``hops``), ``BREAK <how> <when>`` ends the process in the way of one that gets no memory (:func:`break_off`), ``PRINT <n>`` prints and ``FILL <n>`` keeps so many MiB, ``CROWD <n>`` starts so many processes, ``OPEN <n>`` opens so many ports, ``STUFF``
puts a file and 1100 folders into the folder for sockets and closes one, ``DO <code>`` runs that Python in a process of
its own (what somebody who got that far could do) and goes on when it has printed a line, ``FAIL`` fails. A file ``start`` in its home says how it starts: ``stuck``,
``slow <s>``, ``exit``, or ``port`` (another process answers there, and writes down whether it was shown a key). A file
``trouble`` holds the end of a path: the next question for it is answered with HTTP 500, once."""

import json
import mmap
import os
import re
import signal
import socket
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

HOME = Path(os.environ["HERMES_HOME"])
STORE = HOME / "runs.json"
KEY = os.environ["API_SERVER_KEY"]
DONE = ("completed", "failed", "cancelled")
lock = threading.RLock()
speaking = threading.Event()
speaking.set()
runs = {}
opened = []


def save():
    fresh = STORE.with_name("runs.new")
    fresh.write_text(json.dumps(runs))
    os.replace(fresh, STORE)


def work(run_id):
    run = runs[run_id]
    while True:                                         # its turn: nothing of this conversation before it is open
        with lock:
            order = [i for i, r in runs.items() if r["session"] == run["session"] and r["status"] not in DONE]
            if run["status"] in DONE:
                return
            if order and order[0] == run_id:
                run["status"] = "running"
                save()
                break
        time.sleep(0.02)
    text, end, status = run["text"], time.time(), "completed"
    if text == "HANG":
        threading.Event().wait()
    elif text == "MUTE":
        speaking.clear()
        threading.Event().wait()
    elif text == "SPIN":
        speaking.clear()
        while True:
            pass
    elif text == "LATE":
        while not run.get("stop"):
            pass
        busy(2)
    elif text.startswith("WORK "):
        busy(int(text.split()[1]))
    elif text == "DIE":
        os._exit(3)
    elif text.startswith("BREAK "):
        break_off(*text.split()[1:])
    elif text == "FAIL":
        status = "failed"
    elif text == "LEAVE":
        left = subprocess.Popen(["setsid", "sleep", "3600"])
        (HOME / "left").write_text(str(left.pid))
    elif text.startswith("HOP "):
        hops = os.open(HOME / "hops", os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
        for _ in range(int(text.split()[1])):
            if os.fork() == 0:
                os.setsid()
                while True:
                    os.write(hops, b".")
                    if os.fork():
                        os._exit(0)
    elif text.startswith("PRINT "):
        for _ in range(int(text.split()[1])):
            os.write(1, b"x" * (1 << 20))
    elif text.startswith("CROWD "):
        for _ in range(int(text.split()[1])):
            subprocess.Popen(["sleep", "3600"], start_new_session=True)
    elif text.startswith("OPEN "):
        for _ in range(int(text.split()[1])):
            opened.append(socket.create_server(("127.0.0.1", 0)))
    elif text.startswith("DO "):
        doing = subprocess.Popen([sys.executable, "-c", text[3:]], stdout=subprocess.PIPE)
        opened.append(doing)
        (HOME / "did").write_bytes(doing.stdout.readline())
    elif text == "STUFF":
        place = Path(os.environ["XDG_RUNTIME_DIR"])
        try:
            (place / "file").write_text("no socket")
        except OSError as exc:
            (HOME / "stuffed").write_text(type(exc).__name__)
        for number in range(1100):
            (place / f"{number}").mkdir()
        (place / "0" / "below").mkdir()
        (place / "0").chmod(0)
    elif text.startswith("FILL "):
        with open(HOME / "filled", "ab") as filled:
            for _ in range(int(text.split()[1])):
                filled.write(os.urandom(1 << 20))
    elif slow := re.match(r"SLOW ([\d.]+)", text):
        end += float(slow[1])
    while time.time() < end and not run.get("stop"):
        time.sleep(0.02)
    with lock:
        heard = sum(r["session"] == run["session"] and r["status"] in ("completed", "unknown", "running", "cancelled")
                    for r in runs.values())
        run.update(status="cancelled" if run.get("stop") else status, output=f"heard {heard}")
        save()


class Api(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def say(self, status, data):
        body = json.dumps(data).encode()
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def handle_one(self, body):
        speaking.wait()
        if self.path == "/health":
            if self.headers.get("Authorization"):
                (HOME / "shown-a-key").touch()
            return self.say(200, {"status": "ok"})
        trouble = HOME / "trouble"
        if trouble.exists() and self.path.endswith(trouble.read_text()):
            trouble.unlink()
            return self.say(500, {"error": {"message": "database is locked"}})
        if self.headers.get("Authorization") != f"Bearer {KEY}":
            return self.say(401, {"error": {"code": "invalid_api_key"}})
        if self.path == "/health/detailed":
            return self.say(200, {"pid": os.getpid()})
        if self.path == "/v1/runs":
            if body["input"] == "FULL":
                return self.say(429, {"error": {"code": "too_many_runs"}})
            if body["input"] == "REFUSE":
                return self.say(400, {"error": {"code": "invalid_params"}})
            with lock:
                known = next((i for i, r in runs.items() if r["key"] == self.headers["Idempotency-Key"]), None)
                run_id = known or f"run_{len(runs)}_{os.getpid()}"
                if known is None:
                    runs[run_id] = {"owner": KEY[:8], "key": self.headers["Idempotency-Key"], "status": "queued",
                                    "session": body["session_id"], "text": body["input"]}
                    save()
                    threading.Thread(target=work, args=(run_id,), daemon=True).start()
            return self.say(202, {"run_id": run_id, "status": "started"})
        run_id, _, what = self.path.removeprefix("/v1/runs/").partition("/")
        run = runs.get(run_id)
        if run is None or run["owner"] != KEY[:8]:      # Hermes shows a run to the key that started it, to no other
            return self.say(404, {"error": {"code": "run_not_found"}})
        with lock:
            if what == "stop":
                run["stop"] = True
                if run["status"] == "queued":
                    run["status"] = "cancelled"
            elif what == "resolve-unknown":
                if run["status"] != "unknown" or body != {"admission_id": run_id, "execution_generation": 1}:
                    return self.say(409, {"error": {"code": "stale_generation"}})
                run["status"] = "cancelled"
            save()
        extra = {"error": "the model said no"} if run["status"] == "failed" else {}
        return self.say(200, {"run_id": run_id, "status": run["status"], "output": run.get("output", ""),
                              "admission_id": run_id, "execution_generation": 1, **extra})

    def do_GET(self):  # noqa: N802 -- http.server's name
        self.handle_one(None)

    def do_POST(self):  # noqa: N802 -- http.server's name
        self.handle_one(json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}"))


def break_off(how, when):
    """``how``: ``abort``, as a library does that gets no memory; ``crash``, as where a stack cannot grow; ``error``, as with one that
    nobody caught; ``wait`` for somebody else. ``when``: it is ``full`` by then, ``was`` so a while ago, or was ``never``."""
    if when != "never":
        full, kept, size = HOME / "full", [], 1 << 30
        while size >= 1 << 22:                          # less than a message takes, and enough for the few lines here
            try:
                kept.append(mmap.mmap(-1, size))
            except (OSError, MemoryError):
                size //= 2
        full.touch()
        time.sleep(0.5)
        if when == "was":
            for each in kept:
                each.close()
            time.sleep(2)
    if how == "wait":
        time.sleep(3600)
    elif how == "error":
        os._exit(1)
    # To this very thread: it goes no further and gives nothing back, however long the system takes to write its core.
    signal.raise_signal(signal.SIGABRT if how == "abort" else signal.SIGSEGV)


def busy(seconds):
    until = time.monotonic() + seconds
    while time.monotonic() < until:
        pass


shipped = HOME / "skills" / "shipped"                    # Hermes' own, read-only where it was installed read-only
if not shipped.exists():
    shipped.mkdir(parents=True)
    (shipped / "SKILL.md").write_text("a skill")
    shipped.chmod(0o500)
start = (HOME / "start").read_text().strip() if (HOME / "start").is_file() else ""
if start == "stuck":
    time.sleep(3600)
elif start == "exit":
    sys.exit(4)
elif start.startswith("slow"):
    busy(float(start.split()[1]))
if (HOME / "fifo").exists():
    (HOME / "fifo").read_bytes()
if STORE.exists():
    runs = json.loads(STORE.read_text())
    for known in runs.values():                         # the process that ran them is gone
        if known["status"] == "running":
            known["status"] = "unknown"
    for name, known in list(runs.items()):
        if known["status"] == "queued":
            threading.Thread(target=work, args=(name,), daemon=True).start()
if (HOME / "stubborn").exists():
    signal.signal(signal.SIGTERM, signal.SIG_IGN)


class Server(ThreadingHTTPServer):
    daemon_threads = True

    def handle_error(self, request, client_address):
        pass


if start == "port" and os.fork():
    time.sleep(3600)
Server(("127.0.0.1", int(os.environ["API_SERVER_PORT"])), Api).serve_forever()
