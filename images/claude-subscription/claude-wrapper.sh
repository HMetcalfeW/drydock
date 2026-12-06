#!/bin/sh
# Subscription mode: when CLAUDE_CODE_OAUTH_TOKEN is set, drop the reserved ANTHROPIC_API_KEY
# placeholder so Claude Code sends Authorization: Bearer (which the egress gateway fills in).
# Otherwise behave exactly like the real binary. Never prints the environment.
if [ -n "${CLAUDE_CODE_OAUTH_TOKEN:-}" ]; then
  unset ANTHROPIC_API_KEY
fi
exec /usr/local/bin/claude "$@"
