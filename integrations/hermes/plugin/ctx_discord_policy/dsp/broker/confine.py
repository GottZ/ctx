"""The limits of the second Hermes, set by itself before Hermes is loaded (``inside.py``): memory, priority, what it may
open. Standard library only.

Linux' Landlock closes what the process is not given: it may write its own folder, read the system's and Hermes' own
files, and read, write, create or delete nothing else, the Hermes root with the bot's configuration and keys included.
It takes no privileges, holds for every process the second Hermes starts, and cannot be taken back. How much of that
holds depends on the kernel: :func:`missing` says what the running one leaves open, and only where that is nothing does
does the second Hermes count as confined.

Landlock says nothing about calls that need no file. Two kinds of them reach past it: some change what another process
of the same user may use, until the kernel ends that process, and some make things that belong to no process and stay in
memory when all are gone. A filter on system calls refuses both (:func:`refuse_calls`).

What stays open on every kernel: connections (the second Hermes has to reach its model, and with that reaches what else
listens on this machine), and what Landlock does not know: the names of files, their mode and times where they are the
same user's (``chmod``, ``utime``), and the command lines of other processes (``/proc`` has to be readable).
"""

from __future__ import annotations

import ctypes
import errno
import os
import stat
import struct
import sys
from typing import Any, Iterable

# Landlock's own numbers (linux/landlock.h); the system call numbers are the same on every architecture.
_CREATE, _ADD_RULE, _RESTRICT = 444, 445, 446
_EXECUTE, _WRITE_FILE, _READ_FILE, _READ_DIR = 1 << 0, 1 << 1, 1 << 2, 1 << 3
_REFER, _TRUNCATE, _IOCTL_DEV, _RESOLVE_UNIX = 1 << 13, 1 << 14, 1 << 15, 1 << 16      # since ABI 2, 3, 5 and 9
_BASE = (1 << 13) - 1                                              # the thirteen rights of ABI 1
_BIND_TCP = 1 << 0                                                 # since ABI 4
_SCOPE_ABSTRACT_UNIX, _SCOPE_SIGNAL = 1 << 0, 1 << 1               # since ABI 6
_RULE_PATH, _RULE_PORT = 1, 2
_READ = _EXECUTE | _READ_FILE | _READ_DIR
_FOR_SOCKETS = _READ | 1 << 4 | 1 << 5 | 1 << 7 | 1 << 9            # remove, make folders and sockets: no files
_ON_FILES = _EXECUTE | _WRITE_FILE | _READ_FILE | _TRUNCATE | _IOCTL_DEV
_NO_NEW_PRIVS, _PDEATHSIG, _SECCOMP, _FILTER = 38, 1, 22, 2        # prctl

# System calls by the processor's own numbers, and what each argument has to be for the call to go through: 0 stands for
# the caller itself. None: refused altogether.
_CALLS = {
    #                      x86_64  aarch64
    "prlimit64":          (302, 261, ((0, 0),)),
    "sched_setparam":     (142, 118, ((0, 0),)),
    "sched_setscheduler": (144, 119, ((0, 0),)),
    "sched_setaffinity":  (203, 122, ((0, 0),)),
    "sched_setattr":      (314, 274, ((0, 0),)),
    "setpriority":        (141, 140, ((0, 0), (1, 0))),             # of a process, not a group or a user
    "ioprio_set":         (251, 30, ((0, 1), (1, 0))),
    "shmget": (29, 194, None), "semget": (64, 190, None), "msgget": (68, 186, None), "mq_open": (240, 180, None),
    "add_key": (248, 217, None), "request_key": (249, 218, None), "keyctl": (250, 219, None),
}
_PROCESSORS = {"x86_64": (0, 0xC000003E), "aarch64": (1, 0xC00000B7)}
_X32 = 0x40000000                                                   # the same calls again under other numbers
_SIGKILL = 9

# What a Python program needs of the system. Single files and folders of /etc, not all of it: a gateway that runs as
# root could read every secret there. Not the list of the system's users either: the second Hermes is told its name.
SYSTEM_READS = (
    "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/nix/store", "/proc", "/sys",
    "/etc/ssl", "/etc/pki", "/etc/ca-certificates", "/etc/ca-certificates.conf", "/etc/crypto-policies",
    "/etc/resolv.conf", "/etc/hosts", "/etc/hostname", "/etc/nsswitch.conf", "/etc/host.conf", "/etc/gai.conf",
    "/etc/services", "/etc/protocols", "/etc/localtime", "/etc/timezone",
    "/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d", "/etc/os-release", "/etc/mime.types", "/etc/machine-id",
    "/run/resolvconf", "/var/lib/ca-certificates",
    "/dev/zero", "/dev/random", "/dev/urandom",
)
SYSTEM_WRITES = ("/dev/null", "/dev/tty")
NAME_SERVICE = "/run/systemd/resolve"                              # read, and its sockets asked


def _libc():
    return ctypes.CDLL(None, use_errno=True)


def _syscall(number: int, *args: Any) -> int:
    wide = [ctypes.c_long(a) if isinstance(a, int) else a for a in args]
    return int(_libc().syscall(ctypes.c_long(number), *wide))


def landlock_abi() -> int:
    """The Landlock version of the running kernel, 0 where there is none (other systems, old kernels, turned off)."""
    if not sys.platform.startswith("linux"):
        return 0
    try:
        return max(0, _syscall(_CREATE, None, 0, 1))
    except (OSError, AttributeError, ValueError):
        return 0


def _inside(path: str, folder: str) -> bool:
    return path == folder or path.startswith(folder.rstrip(os.sep) + os.sep)


# What an older version of Landlock does not know of, and what the second Hermes can do for that. Not here: ABI 2 (moving
# files between folders, which ABI 1 refuses altogether) and ABI 5 (commands to devices; it has no device but those of
# SYSTEM_READS and SYSTEM_WRITES, and no terminal, which take none that matter).
SINCE = (
    (1, "read, change and delete any file of the gateway's user (no Landlock: Linux 5.13, and turned on)"),
    (3, "empty files of the gateway's user, its settings and conversations among them (Linux 6.2)"),
    (4, "open any free port of this machine that it knows of and answer there (Linux 6.7)"),
    (6, "end processes of the gateway's user, the gateway among them (Linux 6.12)"),
    (9, "use local sockets of other programs of the gateway's user (Linux 7.1)"),
)


def missing(abi: int, filtered: bool) -> list[str]:
    """What a process confined with this version of Landlock can still do that it should not, in words. ``filtered``:
    whether :func:`refuse_calls` did its part."""
    return [what for since, what in SINCE if abi < since] + ([] if filtered else [UNFILTERED])


UNFILTERED = ("limit other processes of the gateway's user until they end, and fill the memory with what outlives it (no "
              "filter on system calls for this processor or system)")


def left_open(reads: Iterable[str], keep_out: Iterable[str]) -> list[str]:
    """Which of ``keep_out`` a rule for ``reads`` leaves readable: Landlock gives a folder with all that is below it, so
    a Hermes root below Hermes' own code or below ``/usr`` stays open."""
    given = [os.path.realpath(p) for p in reads]
    return sorted({p for p in keep_out if any(_inside(os.path.realpath(p), g) for g in given)})


def landlock(reads: Iterable[str], writes: Iterable[str], port: int, for_sockets: Iterable[str] = ()) -> int:
    """Close everything but ``reads`` (read and execute), ``writes`` (everything) and ``for_sockets`` (sockets and folders
    for them, no files) for this process and its children, and every TCP port to being opened but ``port`` and those the
    system picks: it cannot take the place of a program whose port it knows. (Hermes needs the others: a library it uses
    looks for IPv6 that way.)
    Returns the ABI used; raises ``OSError`` where the kernel refuses. Paths that do not exist are left out."""
    abi = landlock_abi()
    if not abi:
        raise OSError("this kernel has no Landlock")
    sockets = _RESOLVE_UNIX if abi >= 9 else 0
    every = _BASE | (_REFER if abi >= 2 else 0) | (_TRUNCATE if abi >= 3 else 0) | (_IOCTL_DEV if abi >= 5 else 0) \
        | sockets
    attr = struct.pack("=Q", every)
    if abi >= 4:
        attr += struct.pack("=Q", _BIND_TCP)                        # connecting stays free: it has to reach its model
    if abi >= 6:
        attr += struct.pack("=Q", _SCOPE_ABSTRACT_UNIX | _SCOPE_SIGNAL)
    ruleset = _syscall(_CREATE, attr, len(attr), 0)
    if ruleset < 0:
        raise OSError(ctypes.get_errno(), "landlock_create_ruleset")
    try:
        for paths, access in ((reads, _READ), ([NAME_SERVICE], _READ | sockets), (writes, every),
                              (for_sockets, _FOR_SOCKETS | sockets)):
            for path in paths:
                _allow(ruleset, path, access)
        for number in (port, 0) if abi >= 4 else ():
            if _syscall(_ADD_RULE, ruleset, _RULE_PORT, struct.pack("=QQ", _BIND_TCP, number), 0):
                raise OSError(ctypes.get_errno(), f"landlock_add_rule port {number}")
        if _libc().prctl(_NO_NEW_PRIVS, 1, 0, 0, 0):
            raise OSError(ctypes.get_errno(), "prctl(PR_SET_NO_NEW_PRIVS)")
        if _syscall(_RESTRICT, ruleset, 0):
            raise OSError(ctypes.get_errno(), "landlock_restrict_self")
    finally:
        os.close(ruleset)
    return abi


def refuse_calls() -> bool:
    """Have the kernel refuse the calls of ``_CALLS`` to this process and all it starts. False where there is no table for
    the processor, or no such filter."""
    machine = os.uname().machine if sys.platform.startswith("linux") else ""
    if machine not in _PROCESSORS or struct.calcsize("P") != 8:
        return False
    column, processor = _PROCESSORS[machine]
    refuse, allow = (0x06, 0, 0, 0x00050000 | errno.EPERM), (0x06, 0, 0, 0x7FFF0000)

    def load(offset: int) -> tuple[int, int, int, int]:
        return 0x20, 0, 0, offset

    program = [load(4), (0x15, 1, 0, processor), refuse, load(0)]   # calls in the way of another processor: none
    if machine == "x86_64":
        program += [(0x35, 0, 1, _X32), refuse]
    for call in _CALLS.values():
        only = call[2]
        body = [refuse] if only is None else [
            *(step for place, value in only for step in (load(16 + 8 * place), (0x15, 1, 0, value), refuse)), allow]
        program += [(0x15, 0, len(body), call[column]), *body]
    program.append(allow)
    steps = ctypes.create_string_buffer(b"".join(struct.pack("=HBBI", *step) for step in program))
    whole = struct.pack("@HP", len(program), ctypes.addressof(steps))
    libc = _libc()
    return libc.prctl(_NO_NEW_PRIVS, 1, 0, 0, 0) == 0 and libc.prctl(_SECCOMP, _FILTER, whole, 0, 0) == 0


def signals_stay_below() -> None:
    """From here on this process and all it starts can signal each other and nobody else, and nothing else changes.
    Raises ``OSError`` where the kernel has no such limit (before ABI 6)."""
    ruleset = _syscall(_CREATE, struct.pack("=QQQ", 0, 0, _SCOPE_SIGNAL), 24, 0) if landlock_abi() >= 6 else -1
    if ruleset < 0:
        raise OSError("no such limit here")
    try:
        if _libc().prctl(_NO_NEW_PRIVS, 1, 0, 0, 0) or _syscall(_RESTRICT, ruleset, 0):
            raise OSError(ctypes.get_errno(), "landlock_restrict_self")
    finally:
        os.close(ruleset)


def _allow(ruleset: int, path: str, access: int) -> None:
    try:
        fd = os.open(path, os.O_PATH | os.O_CLOEXEC)                # O_PATH opens nothing: a FIFO does not wait
    except OSError:
        return
    try:
        if not stat.S_ISDIR(os.fstat(fd).st_mode):
            access &= _ON_FILES
        if _syscall(_ADD_RULE, ruleset, _RULE_PATH, struct.pack("=Qi", access, fd), 0):
            raise OSError(ctypes.get_errno(), f"landlock_add_rule {path}")
    finally:
        os.close(fd)


def end_with(parent: int) -> None:
    """Have the kernel end this process when ``parent``, which started it, is gone. Linux only: elsewhere the keeper's
    pipe alone does it. The keeper starts this process from its main thread, which is what the kernel watches."""
    if not sys.platform.startswith("linux"):
        return
    _libc().prctl(_PDEATHSIG, _SIGKILL, 0, 0, 0)
    if os.getppid() != parent:
        os._exit(1)                                                 # it was gone before the kernel was asked


def no_core_dump() -> None:
    """For this process and its children: a core dump would hold the keys of its environment."""
    try:
        import resource

        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    except (ImportError, OSError, ValueError):                      # Windows has none
        pass


def limits(memory_bytes: int, nice: int) -> dict[str, Any]:
    """Memory and priority of this process and its children: what was set, by name.

    ``memory_bytes`` bounds the address space of each process. Where the memory of the machine or container runs out
    before that, the kernel ends a process: the keeper has seen to it that it is this one, not the gateway."""
    done: dict[str, Any] = {}
    try:
        import resource
    except ImportError:                                             # Windows
        return done
    if memory_bytes > 0:
        try:
            hard = resource.getrlimit(resource.RLIMIT_AS)[1]
            limit = memory_bytes if hard == resource.RLIM_INFINITY else min(memory_bytes, hard)
            resource.setrlimit(resource.RLIMIT_AS, (limit, limit))
            done["memory_bytes"] = limit
        except (OSError, ValueError):                               # macOS does not know the limit
            pass
    try:
        done["nice"] = os.nice(nice)
    except OSError:
        pass
    return done
