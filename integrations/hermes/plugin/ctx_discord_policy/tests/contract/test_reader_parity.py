"""4.2.5 against Hermes' own readers: the look at a member profile's home sees each file as Hermes reads it, or
refuses it (#731 point 1, as a class).

Hermes reads every YAML file of a home with ``hermes_yaml.safe_load`` (0.23.2, 1.0.4 to 1.0.7 and main): ruamel's C
parser first, its pure parser where C raises a YAML error, both as YAML 1.1; config.yaml and the manifests as UTF-8 with
one byte order mark dropped (``config_backend.read_path``, ``plugins_manifest.parse_manifest_file``), config.yaml also
as plain UTF-8 (``utils.load_yaml_file_readonly``), a skill's frontmatter with one more mark dropped
(``agent/skill_utils.py:parse_frontmatter``); a profile's ``.env`` with the secret scope's reader and with the loader of
a process's environment (two tokenizers on 0.23.2, one from 1.0.4 on). Each red case below is a document Hermes'
reader loads (and expands beyond the look's bound, or reads otherwise than the check), which 4.2.4's look passed; the
other cases hold that both read the same where nothing differs. ``tests/unit/test_reader_parity.py`` has the plugin's
side without Hermes.
"""

from __future__ import annotations

import os
import random
from pathlib import Path

import pytest

from contract.test_without_plugin import _forget_plugin_modules

TAB_BOMB = "a0:\t&a0 [x, x, x, x, x, x, x, x, x, x]\n" + "".join(
    f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * 10) + "]\n" for i in range(1, 8))


@pytest.fixture
def api(hermes):
    from dsp import hermes_api

    yield hermes_api
    _forget_plugin_modules()


def _beyond(api, data) -> bool:
    """Whether Hermes' loaded ``data`` holds more values than the look's bound once its aliases are expanded, or is
    nested deeper (each mapping, list and item counted, as :func:`hermes_api.to_plain` counts)."""
    try:
        api.to_plain(data, limit=api.HOME_VALUES)
    except ValueError:
        return True
    depth, stack = 0, [(data, 1)]
    while stack:
        value, level = stack.pop()
        if isinstance(value, (dict, list)):
            depth = max(depth, level)
            stack.extend((v, level + 1) for v in (value.values() if isinstance(value, dict) else value))
    return depth > api.HOME_YAML_DEPTH


def _pure(text):
    from ruamel.yaml import YAML

    parser = YAML(typ="safe", pure=True)
    parser.version = (1, 1)
    return parser.load(text)


@pytest.mark.parametrize("where", ["config.yaml", "manifest", "SKILL.md"])
def test_red_aliases_only_hermes_c_parser_reads_are_named(api, tmp_path, where):
    """#731 point 1 (the review bot at 398d4d50, executed on main at 6e1207a8890): a tab after the first key's colon
    stops ruamel's pure parser, which 4.2.4's look took the events from; Hermes' loader reads the document with the C
    parser and gets the eight keys, 10**8 values once expanded. Red on 4.2.4: no finding."""
    from hermes_yaml import safe_load

    with pytest.raises(Exception):
        _pure(TAB_BOMB)                                    # what 4.2.4's look read
    home = tmp_path / "members"
    if where == "config.yaml":
        path, text = home / "config.yaml", TAB_BOMB
        loaded = safe_load(text)
    elif where == "manifest":
        path, text = home / "plugins" / "other" / "plugin.yaml", "name: other\n" + TAB_BOMB
        loaded = safe_load(text)
    else:
        from agent.skill_utils import parse_frontmatter

        path, text = home / "skills" / "notes" / "SKILL.md", "---\nname: notes\n" + TAB_BOMB + "---\nbody\n"
        loaded = parse_frontmatter(text)[0]
    assert {f"a{i}" for i in range(8)} <= set(loaded) and _beyond(api, loaded)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    assert api.home_unreadable(home) == [(path, api.TOO_MANY_VALUES)]


# Pieces of documents where ruamel's two parsers part (a differential run over generated documents: a tab after a key,
# a value or an indicator; characters outside YAML 1.1's printable set; byte order marks and line breaks inside;
# block scalars before a document marker; an alias directly followed by a colon).
_NOISE = ["\t", " \t", ":\t", "-\t", "?\t", "\xa0", "\u2028", "\u2029", "\x85", "\ufeff", "\x7f", "# c\t", "|\n", ">\n",
          "...\n", "---\n", "*a0:", "&q ", "!!str ", "{u: http://h}", "[a: b]", "\r", "  "]


def _document(rng: random.Random) -> str:
    """A document of aliases ten wide over eight levels (or nested 150 deep), its separators and the text around it
    drawn from :data:`_NOISE`, so that one parser reads what the other stops on."""
    sep = rng.choice([": ", ":\t", " :\t", ":  \t"])
    if rng.random() < 0.2:
        body = "x" + sep + "[" * 150 + "]" * 150 + "\n"
    else:
        body = f"a0{sep}&a0 [x, x, x, x, x, x, x, x, x, x]\n" + "".join(
            f"a{i}{rng.choice([sep, ': '])}&a{i} [" + ", ".join([f"*a{i - 1}"] * 10) + "]\n" for i in range(1, 8))
    lines = body.split("\n")
    for _ in range(rng.randint(0, 3)):
        spot = rng.randrange(len(lines))
        lines[spot] = rng.choice(["", lines[spot]]) + rng.choice(_NOISE) + rng.choice(["", lines[spot]])
    return "\n".join(lines)


def test_red_every_document_hermes_loader_expands_beyond_the_bound_is_named(api, hermes):
    """The class of #731 point 1, as the issue asks for it: a differential run of Hermes' loader and the look over
    generated documents. Wherever ``hermes_yaml.safe_load`` (C first, pure where C raises) loads a document that
    expands beyond the look's bound or nests deeper, the look names it; among them documents only the C parser
    reads. Red on 4.2.4: the documents with a tab after a key passed."""
    from hermes_yaml import safe_load

    rng = random.Random(731)
    loaded = only_c = missed = 0
    examples = []
    for _ in range(1500):
        text = _document(rng)
        try:
            data = safe_load(text)
        except Exception:
            continue
        if not _beyond(api, data):
            continue
        loaded += 1
        try:
            _pure(text)
        except Exception:
            only_c += 1
        if api._yaml_shape(text) is None:
            missed += 1
            examples.append(text[:120])
    hermes.write_report("reader-parity", {"documents": 1500, "loaded_beyond": loaded, "only_c": only_c,
                                          "missed": missed})
    assert loaded > 200 and only_c > 20, (loaded, only_c)            # the run reaches the differential
    assert missed == 0, f"{missed} of {loaded} documents passed the look: {examples[:3]}"


def test_red_a_yaml_file_with_two_byte_order_marks_is_read_two_ways_by_hermes_and_named(api, tmp_path):
    """Hermes' readers and parsers drop different numbers of byte order marks (executed: ruamel's C parser reads
    ``\\ufeff\\ufeffa: 1`` as ``{a: 1}``, its pure one as ``{"\\ufeffa": 1}``; ``read_config_doc`` and
    ``read_config_doc_readonly`` of main read the first key of such a config.yaml differently). A SKILL.md with two hid
    its frontmatter from 4.2.4's look, which dropped one, while Hermes' frontmatter reader drops two and loads it. Such
    a file is a finding of its own. Red on 4.2.4: no finding."""
    from ruamel.yaml import YAML

    from agent.skill_utils import parse_frontmatter

    c = YAML(typ="safe", pure=False)
    c.version = (1, 1)
    assert c.load("\ufeff\ufeffa: 1") != _pure("\ufeff\ufeffa: 1")
    home = tmp_path / "members"
    path = home / "skills" / "notes" / "SKILL.md"
    path.parent.mkdir(parents=True)
    text = "---\nname: notes\n" + TAB_BOMB.replace(":\t", ": ") + "---\nbody\n"
    path.write_bytes(b"\xef\xbb\xbf\xef\xbb\xbf" + text.encode("utf-8"))
    front = parse_frontmatter(path.read_text(encoding="utf-8-sig"))[0]
    assert "a7" in front and _beyond(api, front)                     # Hermes' skill finder reads it
    found = api.home_unreadable(home)
    assert found and found[0][0] == path, found
    assert found == [(path, api.TWO_WAYS)]


def test_red_two_keys_hermes_keeps_apart_fail_the_copy_the_check_compares(api, tmp_path, monkeypatch):
    """Hermes' reader keeps ``1`` and ``"1"`` apart; the plain copy the check compares made both one key and saw one
    value. ``read_config_plain`` now answers None for such a file (the check: cannot be read). Red on 4.2.4: a copy
    with one of the two values."""
    from hermes_cli.config import require_readable_config_before_write

    home = tmp_path / "members"
    home.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(home))
    (home / "config.yaml").write_text("discord:\n  channel_prompts:\n    1: a\n    '1': b\n", encoding="utf-8")
    assert len(require_readable_config_before_write(home / "config.yaml")["discord"]["channel_prompts"]) == 2
    assert api.read_config_plain(home) is None


# A member profile's .env that names the platform's credential in ways Hermes' readers of the file may take apart: on
# 0.23.2 the secret scope splits lines itself and the loader of a process's environment is python-dotenv, so each of
# these but the first is the credential to one of them only (executed); from 1.0.4 on both go through
# ``hermes_cli.dotenv_parser`` (``env_loader._parse_dotenv_file``, ``profile_env.load_env_file``) and read them alike.
ENV_DOCUMENTS = {
    "as Hermes writes it": "DISCORD_BOT_TOKEN=x\n",
    "a quoted name": "'DISCORD_BOT_TOKEN'=x\n",
    "a tab after export": "export\tDISCORD_BOT_TOKEN=x\n",
    "two byte order marks": "\ufeff\ufeffDISCORD_BOT_TOKEN=x\n",
    "a line inside another name's value": 'NOTE="a\nDISCORD_BOT_TOKEN=x\n"\n',
}


def test_red_a_credential_hermes_takes_from_a_members_env_is_a_finding_however_it_reads_the_file(
        api, hermes, tmp_path, monkeypatch):
    """What Hermes makes of the profile's ``.env``, asked where it uses the file, not how it splits it: the secret
    scope of a routed member's turn (``build_profile_secret_scope``) and the environment of a process that runs in the
    profile (``resolve_home_dotenv``, what ``load_hermes_dotenv`` publishes). A platform's credential in either is a
    locked finding with every name of the file allowed by the operator, and one Hermes takes from neither is none.
    So this holds, and is checked, on a Hermes whose two readers part (0.23.2) and on one with a single tokenizer (from
    1.0.4 on), and also for a later Hermes that parts them again; through 4.2.6 it skipped where they read alike, which
    the daily run counts as a protection not checked (#765). Red on 4.2.4 where they part: the check read the file as
    the secret scope does."""
    from agent.secret_scope import build_profile_secret_scope
    from hermes_cli.env_loader import resolve_home_dotenv

    from dsp.managed import allowed, restricted

    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "root"))
    monkeypatch.delenv("HERMES_MANAGED_DIR", raising=False)
    credential = "DISCORD_BOT_TOKEN"
    seen, wrong = {}, {}
    for number, (name, text) in enumerate(ENV_DOCUMENTS.items()):
        home = tmp_path / f"members-{number}"
        home.mkdir()
        (home / ".env").write_text(text, encoding="utf-8")
        turn, process = set(build_profile_secret_scope(home)), set(resolve_home_dotenv(home))
        entries = tuple(f"env:{n}" for n in sorted(turn | process | {credential}))
        found = {(f.path, f.kind) for f in restricted.env_check(home, unlocked=entries)}
        seen[name] = {"turn": credential in turn, "process": credential in process}
        if found != ({(f"env:{credential}", allowed.LOCKED)} if credential in turn | process else set()):
            wrong[name] = (sorted(turn), sorted(process), sorted(found))
    hermes.write_report("env-readers", {"credential_read_by": seen})
    assert seen["as Hermes writes it"] == {"turn": True, "process": True}, seen      # the case shows something
    assert not wrong, wrong


# Constructs both read alike: the look and the check see what Hermes' reader sees (no finding where Hermes loads the
# file within the bounds, the same data where the check reads content). Green on 4.2.4 and 4.2.5.
GATE = "DISCORD_ALLOW_ALL_USERS"
_NAMES = [GATE, GATE, GATE, "A", "B", "B", "XV", "exportA", "export", f"'{GATE}'", f'"{GATE}"', "'A'", "DISCORD_ALLOW_ANY", "DISCORD_ALLOWED_USERS"]
_BEFORE = ["", "", "", "export ", "export\t", "  ", "\t", "\u00a0", "\x0c", "\u2028", "export\u00a0", "export export ", "# "]
_EQUALS = ["=", "=", "=", " = ", "\t=", "=\u00a0", "", ":", "\u00a0="]
_VALUES = ["${XV}", "${XV}", "${A}", "${B}", "${XV:-no}", "${A:-no}", "${A:-${XV}}", "$XV", "${ XV }", "${exportA}", "true", "", "${env:XV}",
           "${DISCORD_ALLOW_ANY}", "${export}", "J\u00fcrgen"]
_AROUND = ["%s", "%s", '"%s"', "'%s'", '"%s', "'%s", '"\n%s"', "'a\n%s'", '"\\"%s"', "%s # c", '"a=\n%s"', '"\nB=%s"', "x\\\n%s", "\x0c%s", "a\u2028%s",
           "\x00%s", "a\x85%s", '"%s"tail', "%s\x0b", '"%s \n B=1"']
_ENDS = ["\n", "\n", "\n", "\r\n", "\r", "\n\n", "\u2028", "\x0b", "\x85", " \n", ""]
_CODES = {"plain": str.encode, "a mark": lambda text: b"\xef\xbb\xbf" + text.encode(), "two marks": lambda text: b"\xef\xbb\xbf" * 2 + text.encode(),
          "UTF-16": lambda text: text.encode("utf-16"), "UTF-16, the other way": lambda text: b"\xfe\xff" + text.encode("utf-16-be"),
          "UTF-32": lambda text: text.encode("utf-32"), "Latin-1": lambda text: text.encode("latin-1", "replace"),
          "UTF-8 and Latin-1": lambda text: text.encode() + b"# \xfc", "a NUL": lambda text: b"\0" + text.encode()}


ORDINARY = [line.replace("GATE", "DISCORD_ALLOWED_USERS") for line in (
    "GATE=1,2", 'GATE="1, 2"', "GATE='1'", "GATE=1 # me", 'GATE="1" # me', "GATE=", "GATE=''", "# GATE=1", "export GATE=1", "GATE = 1", "  GATE=1",
    "GATE=1\r", "GATE=J\u00fcrgen", "B=1\nGATE=${B}", "GATE=${NOT_SET}", 'A="x\ny"\nGATE=1')]


def _dotenvs(rng: random.Random, count: int):
    """``.env`` files a person could write or a program could save, and many no one would: what they set, and how it is written."""
    for code in _CODES.values():
        for text in (f"{GATE}=${{XV}}\n", f"\u00a0{GATE}=${{XV}}\n", f"XV=${{XV:-no}}\n{GATE}=${{XV}}\n", f"{GATE}=${{XV}}\nXV=no\n", f"{GATE}=true"):
            yield code(text)
    for _ in range(count):
        yield rng.choice([str.encode] * 6 + list(_CODES.values()))("".join(
            rng.choice(_BEFORE) + rng.choice(_NAMES) + rng.choice(_EQUALS) + rng.choice(_AROUND) % rng.choice(_VALUES) + rng.choice(_ENDS)
            for _ in range(rng.randint(1, 4))))


@pytest.mark.parametrize("folder", ["the profile's", "Hermes' own"])
def test_red_a_dotenv_says_to_the_plugin_what_it_says_to_a_gateway_that_starts(
        api, hermes, tmp_path, monkeypatch, folder, seed=917, count=1500):
    """A gateway writes ``.env`` anew where it has to, reads it, and fills ``${NAME}`` in from the lines above or from what its
    service gives it. Each variable by which that lets somebody in is one the plugin knows of, and what it takes for set is what
    the gateway will have; or the plugin says that it cannot tell. Red before: a byte order mark, UTF-16, a NUL, a line of a value over
    several, a name the file sets itself below or by the same line, and one that begins like a gate's. The one in Hermes' own folder
    fills in what is not set: the environment goes before its lines, and Hermes itself reads its values where it is asked."""
    from hermes_cli.env_loader import _parse_dotenv_file, _resolve_dotenv_assignments, _sanitize_env_file_if_needed

    varied = ("XV", "A", "B", "exportA", "DISCORD_ALLOW_ANY")
    for name in (*varied, GATE, "DISCORD_ALLOWED_USERS"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path))
    (tmp_path / "config.yaml").write_text("discord: {allow_from: '${B}'}\n", encoding="utf-8")
    started, own = tmp_path / "started", folder == "Hermes' own"
    monkeypatch.setattr(api, "project_root", lambda: tmp_path / "hermes")
    if own:
        (tmp_path / ".env").write_text("TOKEN=x\n", encoding="utf-8")
    tally, missed = {"files": 0, "by the environment": 0, "not known": 0}, []
    for data in _dotenvs(random.Random(seed), count):
        tally["files"] += 1
        if not own:
            (tmp_path / ".env").write_bytes(data)
        started.write_bytes(data)
        _sanitize_env_file_if_needed(started)
        lines = _parse_dotenv_file(started)

        def counts(environment, lines=lines):
            values = _resolve_dotenv_assignments(lines, environment, override=not own)
            return {name: " ".join(value.split()) for name, value in values.items() if value and value.strip() and (name == "B" or api.is_gate(name))}

        takes = {name for name in varied if any(counts({name: value}) != counts({}) for value in ("true", "", "x"))}
        tally["by the environment"] += bool(takes)
        try:
            way = api.named_on_the_way(tmp_path, ("B",), [(str(tmp_path / "hermes" / ".env"), data)] if own else [])
            view = api.views(tmp_path, None, (), False, ("B",), None, way)[-1]
        except api.HermesUnavailable:
            tally["not known"] += 1
            continue
        found = {name: " ".join(value.split()) for name, value in {**view.counts(("B",)), **(view.dotenv or {})}.items() if value.strip()}
        if {name for name in takes if not way.get(name) and not (own and name == "B")} or not own and found != counts({}):
            missed.append((data, sorted(takes), way, found, counts({})))
    hermes.write_report(f"dotenv-parity-{'hermes' if own else 'profile'}", {**tally, "missed": len(missed)})
    assert not missed, f"{len(missed)} of {tally}: {missed[:4]}"
    assert tally["by the environment"] > tally["files"] / 10 and tally["not known"] < tally["files"] * 0.6, tally
    for text in ORDINARY:                                   # what people write is known: the plugin does not call for help over nothing
        (tmp_path / ".env").write_text(f"# mine\n{text}\nTOKEN=a#b\n", encoding="utf-8")
        api.views(tmp_path, None, (), False, ("B",), None, api.named_on_the_way(tmp_path, ("B",), []))


def test_a_name_a_dotenv_sets_twice_is_what_it_was_at_the_line_that_takes_it(api, tmp_path, monkeypatch):
    """The random files above hold too few of these: with only the last line of each name read, all of them passed."""
    from hermes_cli.env_loader import _parse_dotenv_file, _resolve_dotenv_assignments

    for name in ("XV", "A", GATE):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path))
    (tmp_path / "config.yaml").write_text("{}\n", encoding="utf-8")
    dotenv = tmp_path / ".env"
    dotenv.write_text(f"A=${{XV}}\n{GATE}=${{A}}\nA=no\n", encoding="utf-8")
    assert _resolve_dotenv_assignments(_parse_dotenv_file(dotenv), {"XV": "true"}, override=True)[GATE] == "true"
    assert api.named_on_the_way(tmp_path, (), []) == {"XV": True}


SAME = {
    "YAML 1.1 booleans and null": "agent:\n  a: yes\n  b: no\n  c: on\n  d: off\n  e: ~\n  f: y\n",
    "octal and sexagesimal": "agent:\n  mode: 0755\n  time: 1:20\n  big: 0x1F\n",
    "merge keys": "base: &b {x: 1, y: 2}\nagent:\n  <<: *b\n  y: 3\n",
    "tags": "agent:\n  s: !!str 12\n  f: !!float 1\n",
    "anchors and aliases": "a: &a [1, 2]\nb: *a\n",
    "one byte order mark": "\ufeffagent:\n  a: 1\n",
    "CR line ends": "agent:\r  a: 1\r",
    "tabs inside a scalar": "agent:\n  a: 'x\ty'\n",
}
REFUSED = {
    "duplicate keys": "agent: {a: 1}\nagent: {a: 2}\n",
    "two documents": "agent: {a: 1}\n---\nagent: {a: 2}\n",
    "an unknown tag": "agent: !x 1\n",
    "a list": "- a\n- b\n",
    "a scalar": "just text\n",
}


@pytest.mark.parametrize("name", sorted(SAME))
def test_constructs_hermes_reads_alike_are_read_alike(api, tmp_path, monkeypatch, name):
    from hermes_cli.config import require_readable_config_before_write

    home = tmp_path / "members"
    home.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(home))
    (home / "config.yaml").write_bytes(SAME[name].encode("utf-8"))
    hermes_view = api.to_plain(require_readable_config_before_write(home / "config.yaml"))
    assert api.read_config_plain(home) == hermes_view
    assert api.read_yaml_cached(home / "config.yaml") == hermes_view
    assert api.home_unreadable(home) == []


@pytest.mark.parametrize("name", sorted(REFUSED))
def test_what_hermes_reader_refuses_the_check_cannot_read(api, tmp_path, monkeypatch, name):
    """Hermes' reader refuses each (duplicate keys, a second document, an unknown tag; a file that is no mapping):
    the check reads it as a file it cannot read, as it reads every file Hermes cannot."""
    from hermes_cli.config import require_readable_config_before_write

    home = tmp_path / "members"
    home.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(home))
    (home / "config.yaml").write_text(REFUSED[name], encoding="utf-8")
    with pytest.raises(Exception):
        require_readable_config_before_write(home / "config.yaml")
    assert api.read_config_plain(home) is None


def test_an_empty_config_reads_as_hermes_reads_it(api, tmp_path, monkeypatch):
    """An empty ``config.yaml`` is an empty mapping to Hermes' reader and to the check, which then names every value a
    member profile must hold; the look has nothing to bound."""
    from hermes_cli.config import require_readable_config_before_write

    home = tmp_path / "members"
    home.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(home))
    (home / "config.yaml").write_text("", encoding="utf-8")
    assert require_readable_config_before_write(home / "config.yaml") == {} == api.read_config_plain(home)
    assert api.home_unreadable(home) == []


@pytest.mark.parametrize("where", ["status_phrases.yaml", "status_phrases/extra.yaml"])
def test_red_status_phrases_hermes_reads_in_every_turn_are_bounded(api, tmp_path, where):
    """The fremd review of 4.2.5 (executed on main, 1.0.6 and 0.23.2): Hermes resolves the status phrases of every
    routed turn from the member profile's home (``gateway/status_phrases.py:resolve_status_phrase_catalog``, run in the
    profile's scope by ``gateway/run_turn.py``) and from files a ``display`` section names; 1 153 bytes of aliases there
    held each turn 97 s, and the look read none of it. Hermes reads both files here; with aliases beyond the bound the
    look names them, and a file a section names is a locked key. Red on 4.2.4: no finding."""
    from gateway.status_phrases import resolve_status_phrase_catalog
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    from dsp.managed import allowed

    home = tmp_path / "members"
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("status: [phrase from the home]\n", encoding="utf-8")
    (home / "named.yaml").write_text("status: [phrase a section names]\n", encoding="utf-8")
    token = set_hermes_home_override(str(home))
    try:
        catalog = resolve_status_phrase_catalog({"display": {"status_phrases": {"path": "named.yaml"}}}, "discord")
    finally:
        reset_hermes_home_override(token)
    assert {"phrase from the home", "phrase a section names"} <= set(catalog["status"]), catalog["status"]
    assert allowed.classify("display.status_phrases.path") == allowed.LOCKED
    path.write_text(TAB_BOMB.replace(":\t", ": "), encoding="utf-8")
    assert api.home_unreadable(home) == [(path, api.TOO_MANY_VALUES)]


def test_red_a_skin_hermes_loads_in_a_members_turn_is_bounded_and_named_plainly(api, tmp_path):
    """The fremd review's second round (executed on main, 1.0.6 and 0.23.2): without ``display.skin`` Hermes loads
    the default skin from ``<home>/skins/default.yaml`` at the first tool of a member's turn
    (``hermes_cli/skin_engine.py:load_skin``) and expands its ``name``; ``display.skin: ../cache/x/b`` reads
    ``<home>/cache/x/b.yaml``. The look bounds ``skins/`` and a skin must be a plain name. Red on 4.2.4: no finding."""
    from hermes_cli import skin_engine
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    from dsp.managed import allowed

    home = tmp_path / "members"
    (home / "skins").mkdir(parents=True)
    (home / "skins" / "default.yaml").write_text("name: from the home\n", encoding="utf-8")
    token = set_hermes_home_override(str(home))
    try:
        assert skin_engine.load_skin("default").name == "from the home"
    finally:
        reset_hermes_home_override(token)
    assert [f.kind for f in allowed.findings({"display": {"skin": "../cache/x/b"}}) if f.path == "display.skin"] \
        == [allowed.LOCKED]
    (home / "skins" / "default.yaml").write_text(TAB_BOMB.replace(":\t", ": ") + "name: [*a7]\n", encoding="utf-8")
    assert api.home_unreadable(home) == [(home / "skins" / "default.yaml", api.TOO_MANY_VALUES)]


# What a fresh Hermes process reads of a member profile's home while it prepares a routed Discord turn (as
# ``gateway/session_execution.py:_build_fresh_agent`` builds the turn's agent, in the profile's runtime scope): its
# configuration (the first load initializes the home), the turn's status phrases, the agent and its system prompt, and
# the skin of a tool's progress line. Every file opened for reading is recorded (an audit hook; ``open`` and
# ``os.open``). A turn's model call is not made.
_TURN_READS = r"""
import json, os, sys
from pathlib import Path
member = Path(sys.argv[1]).resolve()
opened = []
def hook(event, args):
    if event != "open" or not args or not isinstance(args[0], (str, bytes, os.PathLike)):
        return
    mode = args[1] if len(args) > 1 else None
    flags = args[2] if len(args) > 2 and isinstance(args[2], int) else 0
    reading = ("r" in mode and not any(c in mode for c in "wax+")) if isinstance(mode, str) \
        else (flags & 3) == os.O_RDONLY
    path = os.fsdecode(args[0])
    if reading and os.path.abspath(path).startswith(str(member) + os.sep):
        opened.append(os.path.abspath(path))
sys.addaudithook(hook)
from gateway.run import _profile_runtime_scope
from hermes_cli.config import load_config
with _profile_runtime_scope(member):
    config = load_config()
    try:
        from gateway.status_phrases import resolve_status_phrase_catalog
        resolve_status_phrase_catalog(config, "discord")
    except ImportError:
        pass
    from run_agent import AIAgent
    agent = AIAgent(model="test-model", base_url="http://127.0.0.1:9/v1", api_key="x", provider="custom",
                    quiet_mode=True, verbose_logging=False, enabled_toolsets=["ctx_discord_policy"],
                    platform="discord", session_id="reads", skip_context_files=True, load_soul_identity=True)
    from agent.system_prompt import build_system_prompt
    build_system_prompt(agent)
    from hermes_cli.skin_engine import get_active_skin
    get_active_skin()
print(json.dumps(sorted(set(opened))))
"""


def test_every_file_of_the_home_hermes_reads_to_prepare_a_members_turn_is_one_the_look_bounds(api, hermes, tmp_path,
                                                                                              monkeypatch):
    """The fremd review of 4.2.5 found three files of a member profile's home Hermes reads in a routed turn that the
    look did not list (``status_phrases.yaml``, ``skins/default.yaml``, ``SOUL.md``), one round after the other. This
    records what Hermes opens for reading while it prepares such a turn, with each of them and the other YAML places
    present, and fails on a file the look does not list (``hermes_api.home_paths``): a new reading of a later Hermes
    shows here first. Red on 4.2.4: those three files."""
    import json
    import subprocess
    import sys

    from contract.test_without_plugin import build_world

    w = build_world(hermes, tmp_path, monkeypatch)
    root = Path(w.root)
    member = root / "profiles" / "members"
    for name, text in (("status_phrases.yaml", "status: [one]\n"), ("status_phrases/more.yaml", "status: [two]\n"),
                       ("skins/default.yaml", "name: default\n"), ("locales/en.yaml", "x: y\n"),
                       ("SOUL.md", "You are the members' helper.\n"), ("profile.yaml", "description: members\n")):
        (member / name).parent.mkdir(parents=True, exist_ok=True)
        (member / name).write_text(text, encoding="utf-8")
    env = {**os.environ, "HERMES_HOME": str(root), "PYTHONPATH": str(hermes.src)}
    out = subprocess.run([sys.executable, "-c", _TURN_READS, str(member)], env=env, capture_output=True, text=True,
                         timeout=300, check=False)
    assert out.returncode == 0, out.stderr[-2000:]
    opened = {Path(p) for p in json.loads(out.stdout.strip().splitlines()[-1])}
    looked_at = {p.resolve() for p in api.home_paths(member)}
    hermes.write_report("turn-reads", {"opened": sorted(str(p.relative_to(member.resolve())) for p in opened)})
    assert member.resolve() / "SOUL.md" in opened, sorted(opened)          # the recording sees Hermes' reads
    home = member.resolve()
    unlooked = sorted(str(p.relative_to(home)) for p in opened - looked_at
                      if not p.is_relative_to(home / "plugins" / "ctx_discord_policy")
                      and not (any(p.is_relative_to(home / folder) for folder in _NOT_LOOKED_AT)
                               and p.suffix in (".json", ".pid")))
    assert not unlooked, unlooked


# What Hermes reads of a member home to prepare a turn that the look does not bound, and why (each named in the PR's
# "Not covered"): the plugin's own copy (its code: whoever can write the home can change it, as the check says), and
# JSON Hermes keeps for itself (``cache/``: endpoint probes, prompt-cache routes; ``bot-desktop/``: the desktop
# launcher's lease): no aliases, a JSON reader that raises on deep nesting, sizes not bounded. Only their JSON: anything
# else Hermes reads there fails the test.
_NOT_LOOKED_AT = ("cache", "bot-desktop")
