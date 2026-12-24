"""The checker's process with Hermes (#738, the first layer of the rebuild): one verdict for every way that asks about a
member profile, also at each bound of the look (T5); what a home can cost its reader is the process's, a verdict or an end,
never the gateway's (T6 to T8); its two limits, and one check at a time (T9). ``checker_process``: the real process."""

from __future__ import annotations

import asyncio
import contextlib
import io
import shutil
import threading
import time
from pathlib import Path

import pytest

from contract.test_with_plugin import _store_activate, loaded  # noqa: F401  (fixture)
from contract.test_without_plugin import _forget_plugin_modules, build_world, event_for, message

BOT = "910000000000000009"


def skills(home: Path, count: int) -> None:
    for i in range(count):
        folder = home / "skills" / "many" / f"s{i:05}"
        folder.mkdir(parents=True)
        (folder / "SKILL.md").write_text(f"---\nname: s{i:05}\ndescription: number {i}\n---\n# S\n", encoding="utf-8")


def ways(root: Path) -> dict[str, bool]:
    """Whether the profile passes, by each way that asks about it as the plugin would prepare it, then by the apply that
    prepares it, then by each way that asks about it as it is."""
    from dsp import cli, manage

    def ran(run) -> bool:
        try:
            return run().checks["members"].ok
        except manage.Refused:
            return False

    def check_profile() -> bool:
        import argparse

        parser = argparse.ArgumentParser()
        cli.setup(parser)
        with contextlib.redirect_stdout(io.StringIO()):
            return cli.handler(parser.parse_args(["check-profile", "members"])) == 0

    return {"the choice": manage.check_member_profile("members", root, prepared=True).ok,
            "the list of choices": "members" in manage.eligible_profiles(root).eligible,
            "/policy's preview": ran(lambda: manage.preview(BOT, root=root)),
            "the dry run": ran(lambda: manage.reconcile(BOT, root=root, dry_run=True)),
            "the apply": ran(lambda: manage.reconcile(BOT, root=root)),
            "check-profile": check_profile(),
            "a member's message": bool(message_passes(root))}


def message_passes(root: Path) -> bool:
    from dsp.policy import hooks

    return hooks.member_profile_ok("members", root)


@pytest.fixture
def root(hermes, tmp_path, monkeypatch):
    w = build_world(hermes, tmp_path, monkeypatch)
    _store_activate(w)
    yield w.root
    _forget_plugin_modules()


@pytest.mark.checker_process
def test_480_skills_get_one_verdict_whoever_asks(root):
    """T5 (W4-NERF): a dry run passed what the apply then refused."""
    from dsp import manage

    skills(root / "profiles" / "members", 480)
    assert not manage.check_member_profile("members", root).ok          # the new skills are not turned off yet
    assert set(ways(root).values()) == {True}, ways(root)


def _config(home: Path, change) -> None:
    from hermes_yaml import safe_dump, safe_load

    path = home / "config.yaml"
    data = safe_load(path.read_text(encoding="utf-8"))
    change(data)
    path.write_text(safe_dump(data), encoding="utf-8")


def _entries(home: Path, over: int) -> None:
    from dsp import hermes_api

    folder = home / "skills" / "wide"
    folder.mkdir(parents=True)
    have = 0
    while not hermes_api.home_unreadable(home) and have < hermes_api.HOME_ENTRIES + 10:
        step = max(1, (hermes_api.HOME_ENTRIES - have) // 2)
        for i in range(have, have + step):
            (folder / f"f{i}").mkdir()
        have += step
    while hermes_api.home_unreadable(home):
        have -= 1
        (folder / f"f{have}").rmdir()
    for i in range(have, have + over):
        (folder / f"f{i}").mkdir()


def _depth(home: Path, over: int) -> None:
    from dsp import hermes_api

    folder = home / "skills"
    for i in range(hermes_api.HOME_DEPTH + over):
        folder = folder / "d"
    folder.mkdir(parents=True)


def _size(home: Path, over: int) -> None:
    """``config.yaml`` so close to the largest file the look takes that it fits as it is; with ``over``, not once the
    plugin's own entries (one skill to turn off) are in it."""
    from dsp import hermes_api

    if over:
        skills(home, 1)
    path = home / "config.yaml"
    text = path.read_text(encoding="utf-8")
    room = hermes_api.SMALL_FILE_LIMIT - len(text.encode("utf-8"))
    path.write_text(text + "# " + "x" * (room - 40) + "\n", encoding="utf-8")


def _names(home: Path, over: int) -> None:
    from dsp import hermes_api

    count = hermes_api.HOME_ENV_NAMES - 1 + over
    (home / ".env").write_text("OPENAI_API_KEY=x\n" + "".join(f"OPENAI_API_KEY{i}=\n" for i in range(count)), encoding="utf-8")


def _values(home: Path, over: int) -> None:
    from dsp import hermes_api

    count = hermes_api.HOME_VALUES // 2 if not over else hermes_api.HOME_VALUES + 1
    (home / "status_phrases.yaml").write_text("status: [" + "a, " * count + "a]\n", encoding="utf-8")


def _nested(home: Path, over: int) -> None:
    from dsp import hermes_api

    deep = hermes_api.HOME_YAML_DEPTH - 2 + 3 * over
    (home / "status_phrases.yaml").write_text("a: " + "[" * deep + "]" * deep + "\n", encoding="utf-8")


BOUNDS = {"entries": _entries, "folders below skills/": _depth, "the size of config.yaml": _size, "values": _values,
          "nesting": _nested}


@pytest.mark.parametrize("bound", sorted(BOUNDS))
def test_at_each_bound_of_the_look_every_way_gives_the_same_verdict(root, bound):
    """T5: at the bound the profile passes everywhere, beyond it nowhere."""
    home = root / "profiles" / "members"
    for over, verdict in ((0, True), (1, False)):
        for name in ("skills", "status_phrases.yaml"):
            path = home / name
            shutil.rmtree(path) if path.is_dir() else path.unlink(missing_ok=True)
        _forget_plugin_modules()
        BOUNDS[bound](home, over)
        found = ways(root)
        assert set(found.values()) == {verdict}, (bound, over, found)


# ── what a home can cost (T6 to T8) ──────────────────────────────────────────────────────────────────

_CHAIN = {"plain": ("A", "${A}"), "a space before": ("' A'", "${ A}"), "a space after": ("'A '", "${A }"),
          "spaces on both sides": ("' A '", "${ A }"), "a tabulator": ("'\tA'", "${\tA}"), "a value of two lines": ("A", "${A}")}


def _env_chain(how: str) -> bytes:
    """``.env``: a name that grows from its own value in each line, eightfold; NAME stands for one the operator allows."""
    key, ref = _CHAIN.get(how, _CHAIN["plain"])
    value = f"\"{ref * 4}\n{ref * 4}\"" if how == "a value of two lines" else ref * 8
    text = f"{key}={'x' * 100_000}\n" + f"{key}={value}\n" * 7
    text = text.replace("A", "MY_NAME")
    if how == "CR line ends":
        return text.replace("\n", "\r").encode()
    if how == "CRLF line ends":
        return text.replace("\n", "\r\n").encode()
    if how == "UTF-16":
        return text.encode("utf-16")
    if how == "a NUL":
        return text.replace("=x", "=\0x", 1).encode()
    return text.encode()


ENV = {f"grows, {how}": (lambda how=how: _env_chain(how))
       for how in (*_CHAIN, "CR line ends", "CRLF line ends", "UTF-16", "a NUL")}
ENV |= {"many names": lambda: "".join(f"MY_NAME{i}=\n" for i in range(60_000)).encode(),
        "one name many times": lambda: b"MY_NAME=\n" * 60_000,
        "one long line": lambda: b"MY_NAME=" + b" " * 80_000 + b"${" * 20 + b"\n",
        "names without a value, CR": lambda: b"MY_NAME\r" * 200_000}
YAML = {"a base-60 number": "status:\n- " + ":".join(["1"] * 260_000) + "\n",
        "a base-60 number with a sign and a fraction": "status:\n- -" + ":".join(["59"] * 170_000) + ".5\n",
        "keys of one hash": "a: {" + ", ".join(f"{i * (2 ** 61 - 1)}: 0" for i in range(9_000)) + "}\n",
        "aliases": "a0: &a0 [x, x, x, x, x, x, x, x, x, x]\n" + "".join(
            f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * 10) + "]\n" for i in range(1, 9)),
        "an alias of a long text": f"a: &a {'x' * 500_000}\nb: [" + "*a, " * 5_000 + "*a]\n",
        "values": "status: [" + "a, " * 250_000 + "a]\n",
        "nesting": "a: " + "[" * 100_000 + "]" * 100_000 + "\n"}


def rss() -> int:
    for line in Path("/proc/self/status").read_text(encoding="ascii", errors="replace").splitlines():
        if line.startswith("VmRSS:"):
            return int(line.split()[1]) >> 10
    return 0


@pytest.mark.checker_process
@pytest.mark.parametrize("kind", ["env", "yaml"])
def test_a_home_that_costs_its_reader_fails_in_the_checkers_process(root, monkeypatch, kind):
    """T6, T7, T8: each form in a profile of its own, all in one run. None passes, each is named, and the process that asks
    grows by nothing."""
    from dsp import hermes_api, manage
    from dsp.managed import checker

    forms = ENV if kind == "env" else YAML
    monkeypatch.setattr(checker, "limits", lambda _root: checker.Limits(60, 512))
    template = root / "profiles" / "members"
    names = {}
    for i, (form, content) in enumerate({"nothing costly": None, **forms}.items()):
        names[form] = f"costly{i:02}"
        home = root / "profiles" / names[form]
        shutil.copytree(template, home, symlinks=True)
        config = home / "config.yaml"
        config.write_text(config.read_text(encoding="utf-8").replace(str(template), str(home)), encoding="utf-8")
        if content is None:
            continue
        if kind == "env":
            (home / ".env").write_bytes(content())
        else:
            (home / "status_phrases.yaml").write_text(content, encoding="utf-8")
    checker.ask([manage._question("members", root)])                      # Hermes' modules and the code are loaded
    before = rss()
    found = checker.ask([checker.question(name, root, ("env:MY_NAME",)) for name in names.values()])
    assert rss() - before < 64
    assert found[0].check.problems == ()                                 # the copy itself is a profile that passes
    for form, answer in list(zip(names, found))[1:]:
        assert not answer.check.ok, f"{form} passes"
        text = answer.check.problems[0]
        assert ".env" in text or "status_phrases.yaml" in text or answer.unfinished, f"{form}: {text}"
    assert hermes_api.home_unreadable(template) == []


@pytest.mark.checker_process
def test_a_tagged_text_with_many_colons_passes(root):
    """T8's other half (W4-NERF, small): ``!!str`` makes a number of a text no number."""
    home = root / "profiles" / "members"
    (home / "status_phrases.yaml").write_text("status:\n- !!str " + ":".join(["1"] * 64) + "\n", encoding="utf-8")
    from dsp import manage

    assert manage.check_member_profile("members", root).problems == ()


# ── the limits, and one at a time (T9) ───────────────────────────────────────────────────────────────

@pytest.mark.parametrize("setting, value, words", [("member_check_seconds", 1, "it took longer than 1 seconds and was ended"),
                                                   ("member_check_megabytes", 40, "it needed more than 40 MiB of memory")])
def test_at_a_limit_the_profile_fails_with_the_cause_and_the_gateway_goes_on(loaded, monkeypatch, setting, value, words):  # noqa: F811
    """The operator's setting, the copy of the plugin Hermes loaded, a member's message through Hermes' own dispatch: it is
    dropped, the loop never stands, and the next message starts no further process."""
    from fakes.hermes_homes import edit_config
    from hermes_cli import lifecycle
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    _store_activate(loaded)
    edit_config(loaded.root, lambda c: c["plugins"]["entries"]["ctx_discord_policy"].setdefault("settings", {}).update(
        {setting: value}))
    hook = next(cb for cb in loaded.member_manager._hooks["pre_gateway_dispatch"] if "member_profile_ok" in cb.__globals__)
    checker = hook.__globals__["checker"]
    started, answers = [], []
    real = checker.start

    def start(bound, base):
        started.append(bound)
        process = real(bound, base)
        ask = process.ask
        process.ask = lambda asked: answers.append(ask(asked)) or answers[-1]
        return process
    monkeypatch.setattr(checker, "start", start)
    event = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 295, "hello"))
    before = rss()

    async def run():
        worst = 0.0

        async def ticker():
            nonlocal worst
            while True:
                began = time.monotonic()
                await asyncio.sleep(0.01)
                worst = max(worst, time.monotonic() - began)

        task = asyncio.ensure_future(ticker())
        token = set_hermes_home_override(str(loaded.member_home))
        try:
            first = await lifecycle.ainvoke_hook("pre_gateway_dispatch", event=event, gateway=loaded.runner)
            second = await lifecycle.ainvoke_hook("pre_gateway_dispatch", event=event, gateway=loaded.runner)
        finally:
            reset_hermes_home_override(token)
        task.cancel()
        return worst, first, second

    worst, first, second = asyncio.run(run())
    for results in (first, second):
        assert any(isinstance(r, dict) and r.get("action") == "skip" for r in results), results
    assert len(started) == 1 and words in answers[0].check.problems[0], answers[0].check.problems
    assert f"setting {setting}" in answers[0].check.problems[0]
    assert worst < 0.5 and rss() - before < 64, (worst, rss() - before)


@pytest.mark.checker_process
def test_ten_messages_and_a_hundred_changes_at_once_start_one_process_at_a_time(root, monkeypatch):
    from dsp.managed import checker
    from dsp.policy import hooks

    running, most, runs, lock = [0], [0], [0], threading.Lock()
    real = checker.start

    def start(bound, base):
        with lock:
            running[0] += 1
            runs[0] += 1
            most[0] = max(most[0], running[0])
        process = real(bound, base)
        end = process.end

        def ended():
            end()
            with lock:
                running[0] -= 1
        process.end = ended
        return process
    monkeypatch.setattr(checker, "start", start)
    soul = root / "profiles" / "members" / "SOUL.md"

    def change():
        for i in range(100):
            soul.write_text(f"soul {i}\n", encoding="utf-8")
            time.sleep(0.01)
    results = []
    threads = [threading.Thread(target=change)] + [threading.Thread(
        target=lambda: results.append(hooks.member_profile_ok("members", root))) for _ in range(10)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    assert results == [True] * 10
    assert most[0] == 1 and runs[0] <= 3, (most, runs)


def test_a_hook_waits_half_of_what_hermes_gives_it(root):
    """``hermes_api.hook_wait`` reads Hermes' own answer; without it a turn would never wait, and one Hermes takes from its
    queue after a restart would always be ended."""
    from dsp import hermes_api
    from fakes.hermes_homes import edit_config

    assert hermes_api.hook_wait() == 15.0
    edit_config(root, lambda c: c.setdefault("plugins", {}).update(hook_callback_timeout=4))
    assert hermes_api.hook_wait() == 2.0
    edit_config(root, lambda c: c["plugins"].update(hook_callback_timeout=0))
    assert hermes_api.hook_wait() is None
