"""The gateway of ``gateway.py`` beside this file, with a model whose provider does not take pictures: ``python refusing.py
<folder> run <port> <scenario>...``. Every scenario is a conversation of its own, of two members; of every turn one line of
JSON is printed: ``scenario``, ``turn``, ``said`` (what the member read), ``requests`` (how many pictures were in each request
the model got), ``last`` (the text of the user in the last of them), ``size`` (bytes in the second Hermes' folder after it),
``own`` (of each file there that has nothing to do with what is said to it, and is not in ``size``: :data:`OWN`), ``seen`` (which
of these has a picture that was sent in it, or a piece of one; and ``pictures`` where one of the pictures it keeps has),
``left`` (what lies where only failed turns leave something), ``pictures`` (how many the second Hermes keeps), ``waits`` (of how
many the plugin there still waits to hear something), ``state``, ``starts`` (of a second Hermes, so far), ``ran_out`` (how many
of these ended for want of memory), ``memory`` (the address
space this one has, and the most it may have, in bytes). Of the scenario without memory also ``ends``: how each second Hermes
that is gone by then ended, as the broker's log has it, and the last that it printed."""

from __future__ import annotations

import asyncio
import base64
import contextlib
import copy
import datetime
import importlib.util
import io
import json
import os
import re
import socket
import sys
import time
from pathlib import Path

# Not by its name, which is that of Hermes' own package.
_there = importlib.util.spec_from_file_location("whole_gateway", Path(__file__).with_name("gateway.py"))
whole = importlib.util.module_from_spec(_there)
_there.loader.exec_module(whole)                        # it puts Hermes and the plugin into the path

from fakes import marked, stacks, standin_model  # noqa: E402
from fakes.hermes_homes import edit_config  # noqa: E402

SIZE = 4_000_000                # of a picture
# Below the second Hermes' folder: where only turns leave something that nobody reads.
LEFT = re.compile(r"^hermes/(sessions|cache/images|image_cache|cache/vision)/[^/]*$|/\.capture-|^tmp/(hermes_shrink|anthropic_image)_")
# And what is about its own installation: two lists, each one file, and that file while it is written. Nothing else is left out.
OWN = {"plugins": re.compile(r"^hermes/cache/\.?plugin-catalog-parsed\.json(\.tmp-[^/]*)?$"),
       "models": re.compile(r"^hermes/(models_dev_cache\.json|\.models_dev_cache_[^/]*\.tmp)$")}
PNG = whole.PICTURE
TOO_LARGE = (400, "messages.0.content.1.image.source.base64.data: At least one of the image dimensions exceed max allowed size: 8000 pixels")

# What the provider answers to a request with pictures: a status and a text, or what an answer with 200 ends with.
WITH_PICTURES = {
    "refused": (400, "Could not process image"),
    "too long": (400, "This model's maximum context length is 131072 tokens. However, your messages resulted in 900000 tokens."),
    "moderated": (403, "Your input was flagged"),
    "an error of its own": (500, "internal error"),
    "filtered": (200, "content_filter"),
    "broken off": (200, "broken off"),
    "too large": (400, "messages.0.content.1.image.source.base64: image exceeds 5 MB maximum: 5333333 bytes > 5242880 bytes"),
    "one of two": (400, "Could not process image"),
    "good": None,
}
# And to every request, for as long as it lasts.
DOWN = {"down": (503, "overloaded"), "a wrong key": (401, "Invalid API key")}
# What comes of one message of Ben's in a conversation with a picture of Ann's in it that was taken before: how the provider
# answers a request with ``n`` pictures then, the ``k``-th of the turn. ``STREAM``: with these pieces, until nobody listens.
STREAM, QUIET = "stream", "quiet"
TOO_LONG = WITH_PICTURES["too long"]
CALL = {"index": 0, "id": "call_1", "type": "function", "function": {"name": "policy_channel_history", "arguments": " "}}
BENS = {
    "it writes until the limit": lambda n, k: (STREAM, {"content": "word "}),
    "it thinks until the limit": lambda n, k: (STREAM, {"reasoning_content": "hm "}),
    "it calls a tool until the limit": lambda n, k: (STREAM, {"tool_calls": [CALL]}),
    "nothing until the limit, twice": lambda n, k: (QUIET, None),
    "he stops it": lambda n, k: (QUIET, None),
    "his text is too long": lambda n, k: TOO_LONG if n else None,
    "his text is too large": lambda n, k: (413, "Request Entity Too Large") if n else None,
    "his text is said back to him": lambda n, k: (400, "Invalid content: 'this model does not support images'") if n else None,
    "a filter refuses his text": lambda n, k: (400, "Your request was rejected as a result of our safety system."),
    "a filter ends the answer": lambda n, k: (200, "content_filter"),
    "too many requests, twice": lambda n, k: (429, "Rate limit reached: tokens per minute") if n else None,
    "a wrong key, once": lambda n, k: (401, "Invalid API key") if k == 1 else None,
    "no answer five times": lambda n, k: (503, "overloaded") if k <= 5 else None,
}
# Ben writes as often as he can what the provider refuses with a picture: the picture is all there is to it.
EVIL = {"he writes on and on": (400, "Invalid request"),
        "a filter ends his answers": (200, "content_filter")}
# In the plugin's file in the second Hermes: once somebody asks for it, it takes all the memory that process may have, and again
# whatever that gives back, so that it is full until it ends.
TAKES_IT_ALL = '''
def _takes_it_all(home):
    import _thread, mmap, os, time
    asked, kept = home / "take-it-all", []
    while not asked.exists():
        time.sleep(0.1)
    asked.unlink()
    took = os.open(home / "took-it-all", os.O_WRONLY | os.O_CREAT, 0o600)       # with no memory left it cannot be opened
    while True:
        try:
            size = 1 << 30
            while size >= 1 << 20:
                try:
                    kept.append(mmap.mmap(-1, size))
                except (OSError, MemoryError):
                    size //= 2
            while True:                                     # and every thread that is left in what Hermes has already.
                try:                                        # Thread.start() would wait for one that has no memory to say
                    _thread.start_new_thread(time.sleep, (3600,))                               # that it is there
                except (RuntimeError, MemoryError):
                    break
        except MemoryError:                                 # wherever else it met it
            pass
        os.write(took, b"x")
        time.sleep(0.05)


def _begin(home=__import__("pathlib").Path(__import__("os").environ["HERMES_HOME"])):
    import threading
    threading.Thread(target=_takes_it_all, args=(home,), daemon=True).start()


_begin()
'''


def blank(mode: str, kind: str, pixels: int) -> bytes:
    """A picture of many pixels in a small file, wider than the provider is said to take."""
    from PIL import Image

    Image.new(mode, (8100, pixels // 8100)).save(out := io.BytesIO(), kind)
    return out.getvalue()


class Model(standin_model.Model):
    answer: "tuple[int, str] | None" = None             # to those with pictures
    always: "tuple[int, str] | None" = None
    bens = None                                         # one of those in ``BENS``, while it lasts
    bad = b""                                           # only those with this in it, where it is set
    takes = 0                                           # and none that is no longer than this
    requests: list = []
    last = ""

    def do_POST(self):  # noqa: N802
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        users = [m for m in json.loads(body or b"{}").get("messages") or [] if m.get("role") == "user"]
        type(self).last = standin_model._text(users[-1]) if users else ""
        number = body.count(b"data:image/")
        self.requests.append(number)
        if number and self.takes and len(body) <= self.takes:           # what Hermes made of one that is too large
            marked.know(base64.b64decode(re.search(rb"base64,([\w+/=]+)", body)[1]))
        said = self.always or (self.answer if number and self.bad in body and len(body) > self.takes else None)
        said = type(self).bens(number, len(self.requests)) if type(self).bens else said
        if said is not None and said[0] in (STREAM, QUIET):
            return self.until_nobody_listens(said[1])
        if said is not None and said[0] != 200:
            return self._json({"error": {"message": said[1], "type": "invalid_request_error", "code": None}}, said[0])
        if said is not None:
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            for delta, end in (({"role": "assistant", "content": "half of" if said[1] == "broken off" else ""}, None), ({}, said[1])):
                if end == "broken off":                 # in the middle of a word
                    self.close_connection = True
                    return self.connection.shutdown(socket.SHUT_RDWR)
                self.wfile.write(b"data: " + json.dumps({"id": "c1", "object": "chat.completion.chunk", "created": 1,
                                                         "model": "test-model", "choices": [
                                                             {"index": 0, "delta": delta, "finish_reason": end}]}).encode() + b"\n\n")
            self.wfile.write(b"data: [DONE]\n\n")
            return None
        self.rfile = io.BytesIO(body)
        return super().do_POST()

    def until_nobody_listens(self, piece) -> None:
        until = time.monotonic() + 60
        if piece is not None:
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
        while time.monotonic() < until:
            time.sleep(0.2)
            if piece is not None:
                try:
                    self.wfile.write(b"data: " + json.dumps({
                        "id": "c1", "object": "chat.completion.chunk", "created": 1, "model": "test-model",
                        "choices": [{"index": 0, "delta": {"role": "assistant", **piece}, "finish_reason": None}]}).encode() + b"\n\n")
                    self.wfile.flush()
                except OSError:
                    return


def waits() -> int:
    try:
        return len(json.loads((whole.RUN / "hermes/plugin-data/ctx_discord_policy/pictures.json").read_text())["on_the_way"])
    except FileNotFoundError:
        return 0


def memory(pid) -> "list[int] | None":
    """The address space a process has, and may have. None where it has ended."""
    try:
        has = re.search(r"VmSize:\s+(\d+) kB", Path(f"/proc/{pid}/status").read_text())
        may = re.search(r"Max address space\s+(\d+)", Path(f"/proc/{pid}/limits").read_text())
        return [int(has[1]) << 10, int(may[1])] if has and may else None
    except OSError:
        return None


def ends(known: list = []) -> list[str]:
    """Asked after each turn: the log of a second Hermes is there until the second one after it is started. Which of the two files it is
    depends on whether the next one has begun its own by now: it is the one written last after the one before was gone and before it was."""
    log = whole.ROOT / "plugin-data" / "ctx_discord_policy" / "broker" / "broker.log"
    gone = [line for line in log.read_text(encoding="utf-8").splitlines() if " is gone: " in line]
    at = [0.0, *(datetime.datetime.strptime(line[:23], "%Y-%m-%d %H:%M:%S,%f").timestamp() for line in gone)]
    for number in range(len(known), len(gone)):
        words = "(no log of it)"
        for name in ("second.log", "second.log.1"):     # in this order: it can be put aside between the two looks
            with contextlib.suppress(FileNotFoundError), open(whole.RUN.parent / name, encoding="utf-8", errors="replace") as printed:
                if at[number] < os.fstat(printed.fileno()).st_mtime <= at[number + 1]:
                    words = printed.read()
                    break
        broke = words.rfind("Fatal Python error")       # with what a library said right before, and where each thread was
        known.append(f"{gone[number]}\n{words[max(broke - 500, 0):][:4000] if broke >= 0 else words[-3000:]}")
    return known


def in_folder() -> tuple[int, dict[str, int], list[str], int, set[str]]:
    size, own, left, pictures, seen = 0, dict.fromkeys(OWN, 0), [], 0, set()
    for top, _folders, names in os.walk(whole.RUN):
        for name in names:
            path = os.path.join(top, name)
            place = os.path.relpath(path, whole.RUN)
            what = next((what for what, form in OWN.items() if form.search(place)), None)
            one = "/native-inputs/" in place and name.startswith("api_")
            try:
                file = os.lstat(path)
                if (what or one and "pictures" not in seen) and marked.is_in(Path(path).read_bytes()):
                    seen.add(what or "pictures")
            except FileNotFoundError:
                continue
            if what:
                own[what] += file.st_size
                continue
            size += file.st_blocks * 512
            pictures += one
            if LEFT.search(place):
                left.append(place)
    return size, own, left, pictures, seen


async def main(scenarios: list[str]) -> None:
    from gateway.platforms.base import BasePlatformAdapter, MessageType, cache_image_from_bytes

    gateway = await whole.Gateway.start()
    ann, ben = gateway.d.member, gateway.d.role_holder
    broker = lambda: gateway.module("second.relay")._RELAYS[str(whole.ROOT)].hold.broker  # noqa: E731

    async def stopped(event, author) -> None:
        """Through the adapter's own entry: only there does a command reach a turn that runs."""
        await BasePlatformAdapter.handle_message(gateway.adapter, event)
        while not Model.requests:
            await asyncio.sleep(0.2)
        await BasePlatformAdapter.handle_message(gateway.adapter, await gateway.event("/stop", author))
        while [task for task in list(gateway.adapter._background_tasks) if not task.done()]:
            await asyncio.sleep(0.2)

    def elsewhere() -> None:
        """What comes next is in a conversation of its own."""
        place = copy.copy(gateway.d.channel)
        place.id += 1
        gateway.d.guild._add_channel(place)
        gateway.d.channel = place

    async def tell(scenario: str, text: str, author, *pictures: bytes, real: bool = False, stop: bool = False) -> str:
        gateway.attached = ([cache_image_from_bytes(p if real else PNG + p, ".png") for p in pictures], ["image/png"] * len(pictures),
                            [False] * len(pictures), None) if pictures else ()
        event = await gateway.event(text, author)
        gateway.attached = ()
        if pictures:
            event.message_type = MessageType.PHOTO
        Model.requests, sent, began = [], len(gateway.sent), time.monotonic()
        answer = await stacks.within(400, stopped(event, author) if stop else gateway.adapter._message_handler(event),
                                     f"{scenario}, {text}", whole.ROOT)
        size, own, left, kept, seen = in_folder()
        said = "\n".join([str(answer)] if answer is not None else gateway.sent[sent:])
        second = broker().status()["members"]["members"]
        print(json.dumps({"scenario": scenario, "turn": text, "said": said, "requests": Model.requests, "last": Model.last,
                          "size": size, "own": own, "seen": sorted(seen), "left": left, "pictures": kept, "waits": waits(),
                          "seconds": round(time.monotonic() - began, 1),
                          "state": second["state"], "starts": second["starts"], "ran_out": second["out_of_memory"], "memory": memory(second["pid"]),
                          **({"ends": ends()} if scenario == "no memory left" else {})}), flush=True)
        return said

    await tell("start", "hello", ann)
    for what in scenarios:
        scenario, _, number = what.partition(":")
        texts = int(number or 3)
        Model.answer, Model.always, Model.bens, Model.bad, Model.takes = None, None, None, b"", 0
        elsewhere()
        if scenario == "too many pixels":
            # So large that there is room to make one smaller, and that three at once would be too many
            has, may = memory(broker().status()["members"]["members"]["pid"])
            pixels = (may - has) // 3 // 12
            for mode, kind in (("RGBA", "PNG"), ("I;16", "PNG"), ("L", "GIF")):
                large = blank(mode, kind, pixels)
                Model.answer, Model.bad, hers = TOO_LARGE, base64.b64encode(large)[:120], gateway.d.channel
                bens = []
                for n in range(3):                      # beside each other, and Ann writes in hers meanwhile
                    elsewhere()
                    bens.append(asyncio.create_task(tell(scenario, f"Ben {kind} {n}", ben, *[large] * 4, real=True)))
                    await asyncio.sleep(0.3)
                gateway.d.channel, last, n = hers, gateway.d.channel, 0
                while not n or not all(task.done() for task in bens):
                    await tell(scenario, f"SLOW 2 {kind} {n}", ann)
                    n += 1
                await asyncio.gather(*bens)
                gateway.d.channel = last
                elsewhere()
                await tell(scenario, f"one {kind}", ben, large, real=True)
                await tell(scenario, f"and later {kind}", ann)
                elsewhere()
        elif scenario == "no memory left":                # the last one: this one's files are not the others'
            files = gateway.module("second.history").plugin_files()
            name = next(name for name in files if name.endswith("__init__.py"))
            files[name] += TAKES_IT_ALL
            home = whole.RUN / "hermes"
            for picture in ((), (marked.picture(SIZE),)):
                await tell(scenario, "before", ann)
                pid = broker().status()["members"]["members"]["pid"]
                (home / "take-it-all").touch()

                async def is_full(took=home / "took-it-all"):
                    while memory(pid) and not (took.exists() and took.stat().st_size):      # or it has seen that by itself
                        await asyncio.sleep(0.1)
                await stacks.within(120, is_full(), "it was to take all its memory", whole.ROOT)
                for left in ("take-it-all", "took-it-all"):     # nothing for the one after it
                    (home / left).unlink(missing_ok=True)
                await tell(scenario, "with a picture" if picture else "with none", ben, *picture)
                await tell(scenario, "after", ann)
                await tell(scenario, "and later", ann)
        elif scenario in EVIL:
            await tell(scenario, "look at this", ann, marked.picture(SIZE))
            for n in range(texts):                      # two in a row that come to nothing, and then one of hers
                Model.answer = EVIL[scenario]
                await tell(scenario, f"Ben {n}", ben)
                await tell(scenario, f"Ben {n}, again", ben)
                Model.answer = None
                await tell(scenario, f"text {n}", ann)
        elif scenario in BENS:
            await tell(scenario, "look at this", ann, marked.picture(SIZE))
            Model.bens = BENS[scenario]
            for n in range(2 if scenario.endswith("twice") else 1):
                await tell(scenario, f"Ben {n}", ben, *[marked.picture(SIZE)] * (scenario == "a wrong key, once"),
                           stop=scenario == "he stops it")
            Model.bens = None
            for n in range(texts):
                await tell(scenario, f"text {n}", ann)
        elif scenario in DOWN:
            await tell(scenario, "look at this", ann, marked.picture(SIZE))
            Model.always = DOWN[scenario]
            await tell(scenario, "another", ben, marked.picture(SIZE))
            for n in range(texts):
                await tell(scenario, f"text {n}", (ann, ben)[n % 2])
            Model.always = None
            await tell(scenario, "and now", ann)
        elif scenario == "an outage":                   # of a few seconds: as long as Hermes tries it with the pictures
            await tell(scenario, "look at this", ann, marked.picture(SIZE))
            Model.answer = (503, "overloaded")
            await tell(scenario, "another", ben, marked.picture(SIZE))
            Model.answer = None
            await tell(scenario, "and now", ann)
        elif scenario == "filtered later":
            await tell(scenario, "look at this", ann, marked.picture(SIZE))
            Model.answer = WITH_PICTURES["filtered"]
            for n in range(texts):
                await tell(scenario, f"text {n}", (ann, ben)[n % 2])
        elif scenario == "too large":                   # a real one: Hermes makes it smaller
            from PIL import Image

            large = io.BytesIO()
            Image.frombytes("RGB", (1400, 1400), os.urandom(3 * 1400 * 1400)).save(large, "PNG")
            marked.know(large.getvalue())
            Model.answer, Model.takes = WITH_PICTURES[scenario], 5_000_000
            await tell(scenario, "look at this", ann, large.getvalue(), real=True)
            for n in range(texts):
                await tell(scenario, f"text {n}", (ann, ben)[n % 2])
        elif scenario == "one of three is spoiled":      # all are too large, and Hermes cannot make that one smaller
            from PIL import Image

            files = []
            for shade in (0, 99, 199):
                Image.new("L", (8100, 300), shade).save(out := io.BytesIO(), "PNG")
                files.append(out.getvalue())
            files[1] = files[1][:60] + bytes(20) + files[1][80:]
            Model.answer, Model.bad = TOO_LARGE, base64.b64encode(files[0][:24])        # up to its size, the same in all three
            await tell(scenario, "look at these", ben, *files, real=True)
            for n in range(texts):
                await tell(scenario, f"text {n}", (ann, ben)[n % 2])
        elif scenario == "one of two":                  # the first is taken, the second is not
            await tell(scenario, "look at this", ann, marked.picture(SIZE))
            second = marked.picture(SIZE)
            Model.answer, Model.bad = WITH_PICTURES[scenario], base64.b64encode(PNG + second)[300:900]
            await tell(scenario, "and at this", ben, second)
            for n in range(texts):
                await tell(scenario, f"text {n}", (ann, ben)[n % 2])
        else:
            Model.answer = WITH_PICTURES[scenario.removesuffix(", five")]
            if scenario.endswith(", five"):             # five by the time anybody finds out that they are not taken
                Model.answer, later = None, Model.answer
                for n in range(5):
                    await tell(scenario, f"picture {n}", (ann, ben)[n % 2], marked.picture(SIZE))
                Model.answer = later
            else:
                await tell(scenario, "look at this", ann, marked.picture(SIZE))
            for n in range(texts):
                await tell(scenario, f"text {n}", (ben, ann)[n % 2])
    gateway.module("second.relay").stop(whole.ROOT)
    await asyncio.sleep(3)


if __name__ == "__main__":
    import logging
    import threading

    stacks.of_this_one()
    os.environ.update(HERMES_HOME=str(whole.ROOT), HERMES_DISCORD_TEXT_BATCH_DELAY_SECONDS="0", DISCORD_BOT_TOKEN="",
                      HOME=str(whole.FOLDER / "home"), HERMES_DISABLE_LAZY_INSTALLS="1")
    (whole.FOLDER / "home").mkdir(exist_ok=True)
    edit_config(whole.ROOT, lambda doc: doc["discord"]["group_user_allowed_commands"].append("stop"))       # a member may
    edit_config(whole.ROOT, lambda doc: doc["plugins"]["entries"]["ctx_discord_policy"]["settings"].update(
        member_folder_mb=int(os.environ.get("FOLDER_MB") or 1000), member_turn_seconds=30))
    logging.basicConfig(level=logging.INFO, filename=str(whole.FOLDER / "gateway.log"))
    server = standin_model._Server(("127.0.0.1", int(sys.argv[3])), Model)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    asyncio.run(main(sys.argv[4:]))
    sys.stdout.flush()
    os._exit(0)
