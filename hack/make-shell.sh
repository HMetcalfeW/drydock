#!/bin/bash -p
# The shell make runs every recipe with (SHELL in the Makefile). make would look a relative `bash` up on
# the PATH it exports, where .bin comes first, so a planted .bin/bash would run every recipe with the
# secrets of `make profile` in its environment; and GNU make 3.81 runs simple recipe lines itself, with
# its own PATH instead of the exported one, when SHELL names bash directly, so the pinned tools in
# .bin would lose to the host's. This wrapper is neither: it is an absolute path make runs as a shell,
# and it starts the system bash with -p, which reads neither BASH_ENV, ENV nor SHELLOPTS from the
# environment.
#
# make passes its whole environment to every recipe, and most recipes run tools by name on the
# .bin-first PATH, so the secrets the caller set are removed here unless the Makefile marked the recipe
# as a secret path (DRYDOCK_SECRET_RECIPE=1, a target-specific variable of profile, bedrock-credentials
# and the aws targets: the ones whose recipe is one path-qualified script, never `up`, which runs $(MAKE)). The names are the ones the secret-path scripts keep (the ! names of their
# clean_env calls); a test compares the two lists.
[ "${DRYDOCK_SECRET_RECIPE-}" = 1 ] ||
  unset ANTHROPIC_API_KEY AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_CREDENTIAL_EXPIRATION AWS_BEARER_TOKEN_BEDROCK
exec /bin/bash -p "$@"
