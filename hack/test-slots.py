#!/usr/bin/python3 -I
"""Runs a command while holding one of N slots, so at most N full test suites run at once on a
workstation, across every worktree (make test, make test-unit and make test-hack wrap their Go test runs in it).

  hack/test-slots.py COMMAND [ARG...]

A slot is an flock on ${XDG_CACHE_HOME:-$HOME/.cache}/drydock/test-slots/slot.N. The command replaces this
process with the lock descriptor inherited, so the kernel holds the slot until the command and everything it
started with that descriptor have exited, SIGKILL included. When all slots are taken it says so and waits.
CI (CI=true) runs one job per machine and takes no slot.

DRYDOCK_TEST_SLOTS       number of slots, default 4
DRYDOCK_TEST_SLOTS_POLL  seconds between tries while all are taken, default 2
"""
import fcntl
import os
import sys
import time


def die(message):
    sys.exit("test-slots: error: " + message)


def main(command):
    if not command:
        die("usage: hack/test-slots.py COMMAND [ARG...]")
    if os.environ.get("CI") == "true":
        os.execvp(command[0], command)
    slots = os.environ.get("DRYDOCK_TEST_SLOTS", "4")
    if not slots.isascii() or not slots.isdigit() or int(slots) < 1:
        die("DRYDOCK_TEST_SLOTS must be a positive integer, not %r" % slots)
    try:
        poll = float(os.environ.get("DRYDOCK_TEST_SLOTS_POLL", "2"))
    except ValueError:
        die("DRYDOCK_TEST_SLOTS_POLL must be a number of seconds")
    base = os.environ.get("XDG_CACHE_HOME") or os.path.join(os.environ.get("HOME") or die("HOME is not set"), ".cache")
    directory = os.path.join(base, "drydock", "test-slots")
    os.makedirs(directory, mode=0o700, exist_ok=True)
    announced = False
    while True:
        for n in range(1, int(slots) + 1):
            fd = os.open(os.path.join(directory, "slot.%d" % n), os.O_RDWR | os.O_CREAT, 0o600)
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                os.close(fd)
                continue
            os.set_inheritable(fd, True)
            os.execvp(command[0], command)
        if not announced:
            print("test-slots: all %s slots in %s are taken by other test runs; waiting for one "
                  "(DRYDOCK_TEST_SLOTS changes the limit)" % (slots, directory), file=sys.stderr, flush=True)
            announced = True
        time.sleep(poll)


main(sys.argv[1:])
