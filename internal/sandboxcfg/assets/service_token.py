# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Write or remove a controller token from the managed Docker exec session."""

import os
import secrets
import signal
import stat
import sys
import time


def on_memory_mount(directory):
    """Check the mount of the open directory instead of trusting its path."""
    with open(f"/proc/self/fdinfo/{directory}") as info:
        mount_id = next(line.split()[1] for line in info if line.startswith("mnt_id:"))
    with open("/proc/self/mountinfo") as mounts:
        return any(line.split()[0] == mount_id
                   and line.split(" - ", 1)[1].split()[0] in ("tmpfs", "ramfs")
                   for line in mounts)


def remove(directory, name):
    """Remove a directory entry without following it."""
    try:
        os.unlink(name, dir_fd=directory)
    except FileNotFoundError:
        pass


def deliver(token):
    """Use a private directory and replace the token atomically."""
    uid = os.getuid()
    flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    os.umask(0o077)
    shm = os.open("/dev/shm", flags)
    dirname = f"noca-credentials-{uid}"
    if token:
        try:
            os.mkdir(dirname, 0o700, dir_fd=shm)
        except FileExistsError:
            pass
    try:
        directory = os.open(dirname, flags, dir_fd=shm)
    except FileNotFoundError:
        if not token:
            return
        raise
    info = os.fstat(directory)
    if info.st_uid != uid or stat.S_IMODE(info.st_mode) != 0o700 or not on_memory_mount(directory):
        raise ValueError("invalid runtime credential directory")

    expiry = process_start() + 5
    if not token:
        if time.clock_gettime(time.CLOCK_BOOTTIME) >= expiry:
            raise ValueError("credential delivery expired")
        remove(directory, "service-token")
        return
    pending = ".service-token-" + secrets.token_hex(16)
    fd = os.open(pending, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600, dir_fd=directory)
    try:
        with os.fdopen(fd, "wb") as out:
            out.write(token)
        if time.clock_gettime(time.CLOCK_BOOTTIME) >= expiry:
            raise ValueError("credential delivery expired")
        os.replace(pending, "service-token", src_dir_fd=directory, dst_dir_fd=directory)
    finally:
        remove(directory, pending)


def process_start():
    """Read the process start time on the same Linux clock as CLOCK_BOOTTIME."""
    with open("/proc/self/stat") as info:
        ticks = int(info.read().rsplit(")", 1)[1].split()[19])
    return ticks / os.sysconf("SC_CLK_TCK")


def expire(_signal, _frame):
    """Fail through the cleanup handler when a delivery expires."""
    raise TimeoutError("credential delivery expired")


# Bound the writer's lifetime if Docker loses its connection. Also reject a
# writer that was stopped before Python could set its alarm.
signal.signal(signal.SIGALRM, expire)
signal.alarm(6)
limit = 1048576
token = sys.stdin.buffer.read(limit + 1)
if len(token) != int(sys.argv[1]) or len(token) > limit:
    raise SystemExit("credential input incomplete")
deliver(token)
print("NOCA_TOKEN_PLACED")
