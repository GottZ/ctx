"""The limits of the second Hermes, set by itself before Hermes is loaded (``inside.py``): memory, priority, what it may
open. Standard library only.

Linux' Landlock closes what the process is not given: it may write its own folder, read the system's and Hermes' own
files, and read, write, create or delete nothing else, the Hermes root with the bot's configuration and keys included.
It takes no privileges, holds for every process the second Hermes starts, and cannot be taken back. How much of that
holds depends on the kernel: :func:`missing` says what the running one leaves open, and only where that is nothing does
does the second Hermes count as confined.

Landlock says nothing about the calls below, so a filter on system calls sees to them (:func:`refuse_calls`): those that
change what another process of the same user may use, until the kernel ends that process; those that make things which
belong to no process and stay in memory when all are gone; ``chmod`` and what else could close a file of the same user to
that user or make it wait for it, the plugin's own, Hermes' code and the Hermes root among them; and those by which a
process has files open that are not in the list the keeper counts by. (One way stays: a connection or a pipe that a
program waits on, or has mapped into its memory, is not gone when it is closed, and in no list. So nobody counts the ports
those have. They are out of a part of all there are: the second Hermes makes no socket for the internet's protocols
itself, its keeper does, and gives it that part to have ports from, :func:`ask_for_sockets`.)

A gateway that runs as root hands none of root's rights on (:func:`give_up_privileges`), and no device can be made in the
second Hermes' folder: one would lead past all of this.

What stays open on every kernel: connections, but those to the plugin's own processes (the second Hermes has to reach its
model, and with that reaches what else listens on this machine), and what neither of the two knows: the names of files,
their times where they are the same user's (``utime``), and the command lines of other processes (``/proc`` has to be
readable).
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
_BIND_TCP, _CONNECT_TCP, _BIND_UDP = 1 << 0, 1 << 1, 1 << 2          # since ABI 4, the last since ABI 10
_SCOPE_ABSTRACT_UNIX, _SCOPE_SIGNAL = 1 << 0, 1 << 1               # since ABI 6
_RULE_PATH, _RULE_PORT = 1, 2
_READ = _EXECUTE | _READ_FILE | _READ_DIR
_FOR_SOCKETS = _READ | 1 << 4 | 1 << 5 | 1 << 7 | 1 << 9            # remove, make folders and sockets: no files
_DEVICES = 1 << 6 | 1 << 11                                         # make devices
_ON_FILES = _EXECUTE | _WRITE_FILE | _READ_FILE | _TRUNCATE | _IOCTL_DEV
_NO_NEW_PRIVS, _PDEATHSIG, _SECCOMP, _FILTER, _BOUNDS_DROP = 38, 1, 22, 2, 24          # prctl
_IP4, _IP6, _STREAM, _DATAGRAM, _RAW, _KIND = 2, 10, 1, 2, 3, 0xF    # sockets: families, types, and where the type stands
_PORT_RANGE = 51                                                    # an option of a socket: IP_LOCAL_PORT_RANGE

# The filter's own steps (linux/filter.h, linux/seccomp.h): each ends the look at a call, or goes on to the next.
_ALLOW, _ASK = (0x06, 0, 0, 0x7FFF0000), (0x06, 0, 0, 0x7FC00000)


def _end(number: int) -> "tuple[int, int, int, int]":
    """The call is not made, and whoever made it hears of this error; of none for 0."""
    return 0x06, 0, 0, 0x00050000 | number


def _load(offset: int) -> "tuple[int, int, int, int]":
    return 0x20, 0, 0, offset


def _only(*wanted: "tuple[int, int]") -> list:
    """The call goes through where each of these arguments, by its place, has this value."""
    steps = []
    for place, value in wanted:
        steps += [_load(16 + 8 * place), (0x15, 1, 0, value), _end(errno.EPERM)]
    return [*steps, _ALLOW]


def _not(*cases: tuple, error: int = errno.EPERM) -> list:
    """It goes through but in these cases. Each is a list of ``(place, bits, value)``: those bits of that argument have
    that value, or for None, one of them is set."""
    steps = []
    for case in cases:
        for number, (place, bits, value) in enumerate(case):
            away = 3 * (len(case) - number - 1) + 1
            steps += [_load(16 + 8 * place), (0x54, 0, 0, bits),
                      (0x15, away, 0, 0) if value is None else (0x15, 0, away, value)]
        steps.append(_end(error))
    return [*steps, _ALLOW]


def _one_of(*values: int) -> list:
    """Goes on at the step after the next where what was loaded is one of them, and at the next where not."""
    return [(0x15, len(values) - place, 0, value) for place, value in enumerate(values)]


def _plain_sockets() -> list:
    """Local ones, those to the kernel (a program asks it for the machine's addresses), and for IP nothing but TCP, UDP and
    ping. The limits on ports are for these and for nothing that is like them: over MPTCP or SMC a process opens the port
    of its choice all the same, and whoever connects with TCP reaches it, and other families have the kernel open one."""
    local, kernel, tcp, udp, ping, ping6 = 1, 16, 6, 17, 1, 58
    plain = [_load(16 + 8 * 2), *_one_of(0, ping, tcp, udp, ping6), _end(errno.EPROTONOSUPPORT),
             _load(16 + 8), (0x54, 0, 0, _KIND), *_one_of(_STREAM, _DATAGRAM, _RAW), _end(errno.EPROTONOSUPPORT)]      # else SCTP
    return [_load(16), *_one_of(_IP4, _IP6, local, kernel), _end(errno.EAFNOSUPPORT),
            (0x15, 0, 1, local), _ALLOW, (0x15, 0, 1, kernel), _ALLOW, *plain, _ALLOW]


_ALL, _OWN_NAMESPACE, _THREAD, _SHARED_FILES = 0xFFFFFFFF, 0x7E020000, 0x10000, 0x400      # arguments, clone's flags
_FAST_OPEN = 0x20000000                                             # sendmsg's
_REFUSED = [_end(errno.EPERM)]
# As if it had been done. A copy of a file with its mode, or a program that makes sure that a file is closed to others,
# goes on; what the second Hermes makes is closed to others from the start (``inside.py`` sets the umask).
_SAID_TO_BE_DONE = [_end(0)]

# System calls by the processor's own numbers (None: it has no such call), and what becomes of them.
_CALLS = {
    #                      x86_64  aarch64
    "prlimit64":          (302, 261, _only((0, 0))),                # 0: the caller itself
    "sched_setparam":     (142, 118, _only((0, 0))),
    "sched_setscheduler": (144, 119, _only((0, 0))),
    "sched_setaffinity":  (203, 122, _only((0, 0))),
    "sched_setattr":      (314, 274, _only((0, 0))),
    "setpriority":        (141, 140, _only((0, 0), (1, 0))),        # of a process, not a group or a user
    "ioprio_set":         (251, 30, _only((0, 1), (1, 0))),
    "shmget": (29, 194, _REFUSED), "semget": (64, 190, _REFUSED), "msgget": (68, 186, _REFUSED),
    "mq_open": (240, 180, _REFUSED), "add_key": (248, 217, _REFUSED), "request_key": (249, 218, _REFUSED),
    "keyctl": (250, 219, _REFUSED),
    # An access list does what a mode does, and a group is half of one.
    "chmod": (90, None, _SAID_TO_BE_DONE), "fchmod": (91, 52, _SAID_TO_BE_DONE), "fchmodat": (268, 53, _SAID_TO_BE_DONE),
    "fchmodat2": (452, 452, _SAID_TO_BE_DONE),
    "setxattr": (188, 5, [_end(errno.EOPNOTSUPP)]), "lsetxattr": (189, 6, [_end(errno.EOPNOTSUPP)]),
    "fsetxattr": (190, 7, [_end(errno.EOPNOTSUPP)]), "setxattrat": (463, 463, [_end(errno.EOPNOTSUPP)]),
    "removexattr": (197, 14, [_end(errno.EOPNOTSUPP)]), "lremovexattr": (198, 15, [_end(errno.EOPNOTSUPP)]),
    "fremovexattr": (199, 16, [_end(errno.EOPNOTSUPP)]), "removexattrat": (466, 466, [_end(errno.EOPNOTSUPP)]),
    "chown": (92, None, _SAID_TO_BE_DONE), "fchown": (93, 55, _SAID_TO_BE_DONE), "lchown": (94, None, _SAID_TO_BE_DONE),
    "fchownat": (260, 54, _SAID_TO_BE_DONE),
    # A lease on a file it may read makes everybody who opens it wait for 45 seconds, Hermes' code for all of them.
    "fcntl":              (72, 25, _not([(1, _ALL, 1024)], [(1, _ALL, 1040)])),     # F_SETLEASE, F_SETDELEG
    # Room taken without writing would not show in what a process has written (keeper.written); as some disks have it.
    "fallocate": (285, 47, [_end(errno.EOPNOTSUPP)]),
    "ioctl":              (16, 29, _not(*([(1, _ALL, number)] for number in (0x40305828, 0x4030582A, 0x40305839)))),
    # What the keeper counts is what the kernel lists of a process. Not to be read (PR_SET_DUMPABLE, 0), a thread with
    # open files of its own, which are not in the process' list, and files that a ring holds, which are in none.
    "prctl":              (157, 167, _not([(0, _ALL, 4), (1, _ALL, 0)])),
    "unshare":            (272, 97, _REFUSED),
    "clone":              (56, 220, _not([(0, _OWN_NAMESPACE, None)], [(0, _THREAD | _SHARED_FILES, _THREAD)])),
    "clone3":             (435, 435, [_end(errno.ENOSYS)]),         # its flags are out of sight; clone is asked then
    "close_range":        (436, 436, _not([(2, 2, None)])),         # 2: with a list of its own from here on
    "io_uring_setup":     (425, 425, _REFUSED), "io_setup": (206, 0, _REFUSED),
    # From which port a connection goes out is for the system to pick, out of what the keeper gave the socket: a program
    # that opens the port of its own then finds it taken, and all of them together have no more ports than that.
    "socket":             (41, 198, _plain_sockets()),
    "socketpair":         (53, 199, [_load(16), *_one_of(1), _end(errno.EAFNOSUPPORT), _ALLOW]),       # local ones
    # TCP_FASTOPEN_CONNECT and, below, MSG_FASTOPEN: a first message that opens the connection. Landlock looks at the
    # second since Linux 7.2 (and in the later ones of 6.12 and 6.18): before that the ports that are shut were open. The
    # answers are those of a kernel that cannot do it, and a program connects the usual way then. The flags are the
    # call's own: those in a message (``msg_flags``) are not taken from there. And TCP_ULP (31): before Linux 7.0 it makes
    # SMC of a TCP socket, for which no limit on ports holds.
    "setsockopt":         (54, 208, [*_not([(1, _ALL, 0), (2, _ALL, _PORT_RANGE)])[:-1],
                                     *_not([(1, _ALL, 6), (2, _ALL, 30)], [(1, _ALL, 6), (2, _ALL, 31)],
                                           error=errno.ENOPROTOOPT)]),
    "sendto":             (44, 206, _not([(3, _FAST_OPEN, None)], error=errno.EOPNOTSUPP)),
    "sendmsg":            (46, 211, _not([(2, _FAST_OPEN, None)], error=errno.EOPNOTSUPP)),
    "sendmmsg":           (307, 269, _not([(3, _FAST_OPEN, None)], error=errno.EOPNOTSUPP)),
    # A user has a fixed number of these, all processes together: 1 000 open here, and the gateway gets none any more.
    "inotify_init": (253, None, [_end(errno.EMFILE)]), "inotify_init1": (294, 26, [_end(errno.EMFILE)]),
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
OTHERS_CONNECTIONS = "take up the connections other member profiles need"
ALL_PORTS = "take up all ports this machine gives out, so that no other program gets a connection"
SINCE = (
    (1, "read, change and delete any file of the gateway's user (no Landlock: Linux 5.13, and turned on)"),
    (3, "empty files of the gateway's user, its settings and conversations among them (Linux 6.2)"),
    (4, f"open any free port of this machine that it knows of and answer there, {ALL_PORTS}, and {OTHERS_CONNECTIONS} "
        "(Linux 6.7)"),
    (6, "end processes of the gateway's user, the gateway among them (Linux 6.12)"),
    (9, "use local sockets of other programs of the gateway's user (Linux 7.1)"),
    (10, "answer at any port for UDP that nobody has, or take up all of them, so that no program can look up a name "
         "(Linux 7.2)"),
)


def missing(abi: int, filtered: bool, unprivileged: bool) -> list[str]:
    """What a process confined with this version of Landlock can still do that it should not, in words. ``filtered`` and
    ``unprivileged``: whether :func:`refuse_calls` and :func:`give_up_privileges` did their part."""
    return [what for since, what in SINCE if abi < since] + ([] if filtered else [UNFILTERED]) + (
        [] if unprivileged else [PRIVILEGED])


UNFILTERED = ("limit other processes of the gateway's user until they end, close files to that user, fill memory "
              "with what outlives it, have more files open than are counted, open any free port of this machine that it "
              f"knows of, {ALL_PORTS}, and {OTHERS_CONNECTIONS} (no filter on system calls for this processor or system)")
PRIVILEGED = "do what only root may: the gateway has rights of root, and they could not be given up"


def left_open(reads: Iterable[str], keep_out: Iterable[str]) -> list[str]:
    """Which of ``keep_out`` a rule for ``reads`` leaves readable: Landlock gives a folder with all that is below it, so
    a Hermes root below Hermes' own code or below ``/usr`` stays open."""
    given = [os.path.realpath(p) for p in reads]
    return sorted({p for p in keep_out if any(_inside(os.path.realpath(p), g) for g in given)})


def landlock(reads: Iterable[str], writes: Iterable[str], port: int, for_sockets: Iterable[str] = (),
             shut: Iterable[int] = ()) -> int:
    """Close everything but ``reads`` (read and execute), ``writes`` (everything but to make devices) and ``for_sockets``
    (sockets and folders for them, no files) for this process and its children, and every TCP port to being opened but
    ``port`` and those the system picks: it cannot take the place of a program whose port it knows. (Hermes needs the
    others: a library it uses looks for IPv6 that way.) The same for UDP, but for ``port``. Nor does it connect to the ports
    ``shut``, on whatever machine: those of the broker and of the other second Hermes, which many connections would leave
    without an answer for their own.
    Returns the ABI used; raises ``OSError`` where the kernel refuses. Paths that do not exist are left out."""
    abi, shut = landlock_abi(), frozenset(shut)
    if not abi:
        raise OSError("this kernel has no Landlock")
    sockets = _RESOLVE_UNIX if abi >= 9 else 0
    every = _BASE | (_REFER if abi >= 2 else 0) | (_TRUNCATE if abi >= 3 else 0) | (_IOCTL_DEV if abi >= 5 else 0) \
        | sockets
    attr = struct.pack("=Q", every)
    if abi >= 4:
        attr += struct.pack("=Q", _BIND_TCP | (_CONNECT_TCP if shut else 0) | (_BIND_UDP if abi >= 10 else 0))
    if abi >= 6:
        attr += struct.pack("=Q", _SCOPE_ABSTRACT_UNIX | _SCOPE_SIGNAL)
    ruleset = _syscall(_CREATE, attr, len(attr), 0)
    if ruleset < 0:
        raise OSError(ctypes.get_errno(), "landlock_create_ruleset")
    try:
        for paths, access in ((reads, _READ), ([NAME_SERVICE], _READ | sockets), (writes, every & ~_DEVICES),
                              (for_sockets, _FOR_SOCKETS | sockets)):
            for path in paths:
                _allow(ruleset, path, access)
        for number, access in ((port, _BIND_TCP), (0, _BIND_TCP | (_BIND_UDP if abi >= 10 else 0))) if abi >= 4 else ():
            if _syscall(_ADD_RULE, ruleset, _RULE_PORT, struct.pack("=QQ", access, number), 0):
                raise OSError(ctypes.get_errno(), f"landlock_add_rule port {number}")
        if abi >= 4 and shut:
            _connect_but(ruleset, shut)
        if _libc().prctl(_NO_NEW_PRIVS, 1, 0, 0, 0):
            raise OSError(ctypes.get_errno(), "prctl(PR_SET_NO_NEW_PRIVS)")
        if _syscall(_RESTRICT, ruleset, 0):
            raise OSError(ctypes.get_errno(), "landlock_restrict_self")
    finally:
        os.close(ruleset)
    return abi


def _connect_but(ruleset: int, shut: "frozenset[int]") -> None:
    """The kernel has no rule for what is not allowed, and none for many ports at a time: one for each that is. Measured:
    0.2 s, and 5 MB of its memory."""
    rule, call = (ctypes.c_uint64 * 2)(_CONNECT_TCP, 0), _libc().syscall
    what = (*map(ctypes.c_long, (_ADD_RULE, ruleset, _RULE_PORT)), ctypes.byref(rule), ctypes.c_long(0))
    for number in range(1 << 16):
        rule[1] = number
        if number not in shut and call(*what):
            raise OSError(ctypes.get_errno(), f"landlock_add_rule connections to {number}")


def refuse_calls() -> bool:
    """Have the kernel do with the calls of ``_CALLS`` what stands there, for this process and all it starts. False where
    there is no table for the processor, or no such filter."""
    machine = os.uname().machine if sys.platform.startswith("linux") else ""
    if machine not in _PROCESSORS or struct.calcsize("P") != 8:
        return False
    column, processor = _PROCESSORS[machine]
    refuse = _end(errno.EPERM)
    program = [_load(4), (0x15, 1, 0, processor), refuse, _load(0)]     # calls in the way of another processor: none
    if machine == "x86_64":
        program += [(0x35, 0, 1, _X32), refuse]
    for call in _CALLS.values():
        if call[column] is not None:
            program += [(0x15, 0, len(call[2]), call[column]), *call[2]]
    program.append(_ALLOW)
    whole, _steps = _program(program)
    libc = _libc()
    return libc.prctl(_NO_NEW_PRIVS, 1, 0, 0, 0) == 0 and libc.prctl(_SECCOMP, _FILTER, whole, 0, 0) == 0


def _program(steps: list) -> tuple:
    """As the kernel takes it, and what has to stay in memory until it did."""
    all_of_them = ctypes.create_string_buffer(b"".join(struct.pack("=HBBI", *step) for step in steps))
    return struct.pack("@HP", len(steps), ctypes.addressof(all_of_them)), all_of_them


# ── the internet's sockets, made by the keeper ────────────────────────────────────────────────────
#
# Nobody can count the ports the second Hermes has: one stays with a socket that is closed and mapped into memory, or that
# a thread waits on, and for a minute with a connection that is over, which is in no process. Measured: with twelve open
# files all 28 000 a machine gives out were gone in 25 seconds, and the gateway had no connection any more. What the
# kernel does know is from which ports it may pick one for a socket (``IP_LOCAL_PORT_RANGE``): that is said when the
# socket is made, goes on to those accepted from it, and the filter keeps it from being said anew. So the kernel asks
# the keeper for each, with the call's numbers alone: nothing in the memory of who asks is read, or could be changed.
# One thing is new to a program: a signal in the moment before the keeper has the question ends the call (EINTR), if the
# program does not have such calls go on (SA_RESTART, as asyncio does). Measured: 50 of 238 000 at 100 signals a second.

_NEW_LISTENER, _KILLABLE = 1 << 3, 1 << 5                           # of seccomp(2): SECCOMP_FILTER_FLAG_…
_RECEIVE, _ANSWER, _HAND_OVER = 0xC0502100, 0xC0182101, 0x40182103  # ioctl: SECCOMP_IOCTL_NOTIF_…


def _port_range(ports: "tuple[int, int]") -> bytes:
    return struct.pack("=I", ports[0] | ports[1] << 16)


def ask_for_sockets(ports: "tuple[int, int]") -> int:
    """From here on this process and all it starts make no socket for TCP, UDP or ping: the kernel asks whoever has the
    open file returned here (:func:`make_sockets`), which is for the keeper and not to be kept. Before
    :func:`refuse_calls`, which keeps the ports of a socket as they are. Raises ``OSError`` where the kernel cannot (before
    Linux 6.3)."""
    import socket

    machine = os.uname().machine if sys.platform.startswith("linux") else ""
    if machine not in _PROCESSORS or struct.calcsize("P") != 8:
        raise OSError(errno.ENOSYS, "not on this processor or system")
    with socket.socket() as some:
        some.setsockopt(socket.IPPROTO_IP, _PORT_RANGE, _port_range(ports))
    column, processor = _PROCESSORS[machine]
    program, _steps = _program([
        _load(4), (0x15, 1, 0, processor), _ALLOW, _load(0), (0x15, 1, 0, _CALLS["socket"][column]), _ALLOW,
        _load(16), *_one_of(_IP4, _IP6), _ALLOW,
        _load(16 + 8), (0x54, 0, 0, _KIND), *_one_of(_STREAM, _DATAGRAM), _ALLOW, _ASK])
    if _libc().prctl(_NO_NEW_PRIVS, 1, 0, 0, 0):
        raise OSError(ctypes.get_errno(), "prctl(PR_SET_NO_NEW_PRIVS)")
    asked = _syscall({"x86_64": 317, "aarch64": 277}[machine], 1, _NEW_LISTENER | _KILLABLE, program)
    if asked < 0:
        raise OSError(ctypes.get_errno(), "seccomp")
    return asked


def make_sockets(asked: int, ports: "tuple[int, int]") -> None:
    """Make each socket that is asked for, with a port out of ``ports`` whenever it gets one, until nobody is left who could
    ask. What the kernel says against it is the answer. This process may be root: so none but those of
    :func:`ask_for_sockets`, whoever asks."""
    import select
    import socket
    from fcntl import ioctl

    waiting = select.poll()
    waiting.register(asked, select.POLLIN)
    while not waiting.poll()[0][1] & (select.POLLHUP | select.POLLNVAL):      # an error (POLLERR) is one of the moment
        call = bytearray(80)
        try:
            ioctl(asked, _RECEIVE, call)
        except OSError:                                             # who asked is gone
            continue
        number, family, kind, protocol = struct.unpack_from("=Q24xi4xi4xi", call)        # a C int each, as there
        try:
            if family not in (_IP4, _IP6) or kind & _KIND not in (_STREAM, _DATAGRAM):
                raise OSError(errno.EPERM, "not asked for")
            with socket.socket(family, kind, protocol) as made:
                made.setsockopt(socket.IPPROTO_IP, _PORT_RANGE, _port_range(ports))
                ioctl(asked, _HAND_OVER, struct.pack("=QIIII", number, 2, made.fileno(), 0, kind & os.O_CLOEXEC))
        except OSError as exc:                                      # one for who is gone goes nowhere
            try:
                ioctl(asked, _ANSWER, struct.pack("=QqiI", number, 0, -(exc.errno or errno.EPERM), 0))
            except OSError:
                pass


def give_up_privileges() -> bool:
    """This process and all it starts have none of root's rights from here on, whoever runs it (Linux' capabilities; a
    gateway in a container often is root and has some of them). A program started later gets none back, root or not: no
    new privileges. What stays is that root's files are its own, which is Landlock's part. Returns whether the kernel
    says that there is none left."""
    if not sys.platform.startswith("linux"):
        return not hasattr(os, "geteuid") or os.geteuid() != 0      # none there to give up
    libc, header = _libc(), struct.pack("=Ii", 0x20080522, 0)
    sealed = libc.prctl(_NO_NEW_PRIVS, 1, 0, 0, 0) == 0
    for number in range(64):                                        # more than there are; refused to who has none
        libc.prctl(_BOUNDS_DROP, number, 0, 0, 0)
    libc.capset(header, bytes(24))
    left = ctypes.create_string_buffer(b"?" * 24, 24)
    return sealed and libc.capget(header, left) == 0 and left.raw == bytes(24)


def signals_stay_below() -> None:
    """From here on this process and all it starts can signal each other and nobody else, and nothing else changes: that
    files move from one folder to another has to be allowed for it, or Landlock refuses it. Raises ``OSError`` where the
    kernel has no such limit (before ABI 6)."""
    ruleset = _syscall(_CREATE, struct.pack("=QQQ", _REFER, 0, _SCOPE_SIGNAL), 24, 0) if landlock_abi() >= 6 else -1
    if ruleset < 0:
        raise OSError("no such limit here")
    try:
        _allow(ruleset, "/", _REFER)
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


def limits(memory_bytes: int, nice: int, open_files: int) -> dict[str, Any]:
    """Memory, priority and open files of this process and its children: what was set, by name.

    ``memory_bytes`` bounds the address space of each process. Where the memory of the machine or container runs out
    before that, the kernel ends a process: the keeper has seen to it that it is this one, not the gateway.
    ``open_files`` is the most each of them may have open. All of them together are counted by the keeper; this is for
    those it cannot count, sent through a socket and not taken out at the other end: the kernel lets a user have no more
    of them than that."""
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
        now, hard = resource.getrlimit(resource.RLIMIT_NOFILE)
        most = open_files if hard == resource.RLIM_INFINITY else min(open_files, hard)
        resource.setrlimit(resource.RLIMIT_NOFILE, (most if now == resource.RLIM_INFINITY else min(now, most), most))
        done["open_files"] = most
    except (OSError, ValueError):
        pass
    try:
        done["nice"] = os.nice(nice)
    except OSError:
        pass
    return done
