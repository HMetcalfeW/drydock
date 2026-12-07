#!/bin/bash -p
# The shell make runs every recipe with (SHELL in the Makefile). make would look a relative `bash` up on
# the PATH it exports, where .bin comes first, so a planted .bin/bash would run every recipe with the
# secrets of `make profile` in its environment; and GNU make 3.81 runs simple recipe lines itself, with
# its own PATH instead of the exported one, when SHELL names bash directly, so the pinned tools in
# .bin would lose to the host's. This wrapper is neither: it is an absolute path make runs as a shell,
# and it starts the system bash.
exec /bin/bash "$@"
