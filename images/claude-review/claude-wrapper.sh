#!/bin/sh
set -eu

if [ "$#" -eq 1 ] && [ "$1" = --version ]; then
  exec /usr/local/bin/claude --version
fi

invalid_args() {
  echo 'unsupported Claude review harness arguments' >&2
  exit 2
}

# kagent v1.1.0 driver.ProcessDriver.Args builds this streaming prefix. Retain
# only protocol, routing, and prompt arguments from that pinned driver.
[ "$#" -ge 8 ] &&
  [ "$1" = -p ] &&
  [ "$2" = --input-format ] && [ "$3" = stream-json ] &&
  [ "$4" = --output-format ] && [ "$5" = stream-json ] &&
  [ "$6" = --verbose ] && [ "$7" = --include-partial-messages ] &&
  [ "$8" = --strict-mcp-config ] || invalid_args
shift 8

model=
prompt_file=
resume=
while [ "$#" -gt 0 ]; do
  if [ "$1" = --dangerously-skip-permissions ]; then
    shift
    continue
  fi
  [ "$#" -ge 2 ] || invalid_args
  case "$1" in
    --settings | --setting-sources | --permission-prompt-tool | --agents | --mcp-config | --plugin-dir)
      ;;
    # The driver always passes snapshot off, so a resumed session does not replay its first system
    # prompt; the final command line passes exactly that. It also passes the fixed workspace (the
    # harness's /data plus /workspace) to --add-dir, which is dropped because tools are off. Any other
    # value of either flag is refused.
    --system-prompt-snapshot)
      [ "$2" = off ] || invalid_args
      ;;
    --add-dir)
      [ "$2" = /data/workspace ] || invalid_args
      ;;
    --model)
      model="$2"
      ;;
    --append-system-prompt-file)
      prompt_file="$2"
      ;;
    --resume)
      resume="$2"
      ;;
    *)
      invalid_args
      ;;
  esac
  shift 2
done

[ "$model" = claude-opus-5-6 ] && [ -n "${CLAUDE_CODE_OAUTH_TOKEN:-}" ] || invalid_args
unset ANTHROPIC_API_KEY
# Keep OAuth available and disable discovery explicitly. Bare mode can disable OAuth.
set -- -p --input-format stream-json --output-format stream-json --verbose --include-partial-messages \
  --tools '' --setting-sources '' --disable-slash-commands --no-chrome \
  --strict-mcp-config --mcp-config '{"mcpServers":{}}' --disallowedTools 'mcp__*' \
  --system-prompt-snapshot off --model "$model"
if [ -n "$prompt_file" ]; then
  set -- "$@" --append-system-prompt-file "$prompt_file"
fi
if [ -n "$resume" ]; then
  set -- "$@" --resume "$resume"
fi
exec /usr/local/bin/claude "$@"
