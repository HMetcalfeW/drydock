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
# as a secret path (DRYDOCK_SECRET_RECIPE=1, a target-specific variable of profile and
# bedrock-credentials, each one path-qualified script). The names are the ones the secret-path scripts keep
# (the ! and @ names of their clean_env calls); a test compares the two lists. The gateway bearers the
# acceptance tests in test/gatewayreview read are removed in every recipe: no script takes them from the
# environment (hack/orchestration-kind.sh mints them for the CI run), so a value a caller exported from
# older instructions never reaches make test or make e2e.
[ "${DRYDOCK_SECRET_RECIPE-}" = 1 ] ||
  unset ANTHROPIC_API_KEY OPENROUTER_API_KEY AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_CREDENTIAL_EXPIRATION AWS_BEARER_TOKEN_BEDROCK
[ "${DRYDOCK_EXISTING_ADMIN_RECIPE-}" = 1 ] ||
  unset DRYDOCK_KUBECONFIG DRYDOCK_KAGENT_CONFIG
[ "${DRYDOCK_DISPOSABLE_TRUST_RECIPE-}" = 1 ] ||
  unset DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256
unset DRYDOCK_GATEWAY_TOKEN DRYDOCK_GATEWAY_OTHER_TOKEN
exec /bin/bash -p "$@"
