#!/bin/bash -p
# -p: bash ignores SHELLOPTS, BASHOPTS and BASH_ENV from the environment, so nothing traces the token.
# Runs the PR review client, cmd/pr-review, against the orchestration gateway (docs/pr-review.md):
#   hack/pr-review.sh submit|get|verify-mcp|cancel ...
#   hack/pr-review.sh retire-orphan-gen -receipt FILE
# DRYDOCK_GATEWAY_URL is the gateway's bare HTTPS origin; DRYDOCK_GATEWAY_CA, when set, the absolute path of
# the PEM file the client trusts for it (else the system's trust store on local kind, or the enrolled CA copy
# on remote/disposable origins); DRYDOCK_GATEWAY_ACCEPTANCE_ID an optional correlation ID for the gateway's
# access log.
# It hands a credential to a program it builds, so it is on a secret path:
#   - it re-executes itself once under env -i (clean_env), keeping only its documented variables;
#   - it builds the client from the working tree with go from fixed directories, never .bin, under an
#     explicit environment (use_go), after refusing a file git does not track in a package directory the
#     build compiles, or in go.mod and go.sum (check_build_files); tracked files are trusted;
#   - on local kind it mints a 10 minute token through verified kubectl and a kubeconfig of its own; on
#     enrolled remote or disposable origins it verifies live trust, binds receipts to generation sidecars
#     (<receipt>.gen), and mints through the enrolled token helper without invoking kubectl;
#   - it hands the token to the client on its standard input only: never in an environment, an argument list,
#     a file or a log line.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256 DRYDOCK_GATEWAY_URL DRYDOCK_GATEWAY_CA DRYDOCK_TOKEN_HELPER DRYDOCK_GATEWAY_ACCEPTANCE_ID" "$@"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

KUBECTL=""
CLIENT_PID=""
RESERVED_GEN_INODE=""
RESERVED_GEN_RECEIPT=""
RAW_RECEIPT=""
RECEIPT_ARG_IDX=-1
RECEIPT_ARG_PREFIX=""

cleanup() {
  TOKEN=""
  if [ -n "$CLIENT_PID" ]; then
    kill "$CLIENT_PID" 2>/dev/null || true
    wait "$CLIENT_PID" 2>/dev/null || true
    CLIENT_PID=""
  fi
  if [ -n "$RESERVED_GEN_INODE" ] && [ -n "$RESERVED_GEN_RECEIPT" ]; then
    /usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" pr-review-cleanup-gen \
      --receipt="$RESERVED_GEN_RECEIPT" --inode "$RESERVED_GEN_INODE" 2>/dev/null || true
    RESERVED_GEN_INODE=""
    RESERVED_GEN_RECEIPT=""
  fi
  remove_private_dirs
}

cmd_retire_orphan_gen() {
  local receipt="" have_receipt=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      -receipt | --receipt)
        [ "$#" -ge 2 ] && [ -z "$have_receipt" ] || {
          log "error: usage: pr-review.sh retire-orphan-gen -receipt FILE"
          exit 2
        }
        receipt="$2"
        have_receipt=1
        shift 2
        ;;
      -receipt=*)
        [ -z "$have_receipt" ] || {
          log "error: duplicate -receipt flag"
          exit 2
        }
        receipt="${1#-receipt=}"
        have_receipt=1
        shift
        ;;
      --receipt=*)
        [ -z "$have_receipt" ] || {
          log "error: duplicate -receipt flag"
          exit 2
        }
        receipt="${1#--receipt=}"
        have_receipt=1
        shift
        ;;
      *)
        log "error: usage: pr-review.sh retire-orphan-gen -receipt FILE"
        exit 2
        ;;
    esac
  done
  [ -n "$have_receipt" ] && [ -n "$receipt" ] || {
    log "error: usage: pr-review.sh retire-orphan-gen -receipt FILE"
    exit 2
  }
  /usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" pr-review-retire-gen --receipt="$receipt"
}

# parse_remote_receipt_arg ARGS...: parses all four Go flag forms (-receipt, --receipt, -receipt=*,
# --receipt=*) strictly before `--`, skipping sibling string-flag values on `submit`, rejecting duplicate
# `-receipt` flags, and failing closed on unknown flags or positional arguments before `--`. Populates
# RAW_RECEIPT, RECEIPT_ARG_IDX, and RECEIPT_ARG_PREFIX.
parse_remote_receipt_arg() {
  [ "$#" -ge 1 ] || {
    log "error: invalid review command or arguments"
    exit 2
  }
  local -a args=("$@")
  local subcmd="${args[0]}" i=1 arg have_receipt="" saw_dashdash=""
  RAW_RECEIPT=""
  RECEIPT_ARG_IDX=-1
  RECEIPT_ARG_PREFIX=""

  case "$subcmd" in
    submit | get | cancel | verify-mcp) ;;
    *)
      log "error: invalid review command or arguments"
      exit 2
      ;;
  esac

  while [ "$i" -lt "${#args[@]}" ]; do
    arg="${args[$i]}"
    if [ "$arg" = -- ]; then
      saw_dashdash=1
      if [ "$subcmd" = submit ]; then
        if [ $((i + 1)) -ge "${#args[@]}" ]; then
          log "error: invalid review command or arguments"
          exit 2
        fi
      elif [ $((i + 1)) -lt "${#args[@]}" ]; then
        log "error: invalid review command or arguments"
        exit 2
      fi
      break
    fi
    if [ "$subcmd" = submit ]; then
      case "$arg" in
        -repo | --repo | -base | --base | -head | --head | -criteria | --criteria)
          if [ $((i + 1)) -ge "${#args[@]}" ] || [ "${args[$((i + 1))]}" = -- ]; then
            log "error: invalid review command or arguments"
            exit 2
          fi
          i=$((i + 2))
          continue
          ;;
        -repo=* | --repo=* | -base=* | --base=* | -head=* | --head=* | -criteria=* | --criteria=*)
          i=$((i + 1))
          continue
          ;;
      esac
    fi
    case "$arg" in
      -receipt | --receipt)
        if [ -n "$have_receipt" ]; then
          log "error: duplicate -receipt flag"
          exit 2
        fi
        if [ $((i + 1)) -ge "${#args[@]}" ] || [ "${args[$((i + 1))]}" = -- ]; then
          log "error: -receipt requires a file path"
          exit 2
        fi
        have_receipt=1
        RAW_RECEIPT="${args[$((i + 1))]}"
        RECEIPT_ARG_IDX=$((i + 1))
        RECEIPT_ARG_PREFIX=""
        i=$((i + 2))
        ;;
      -receipt=*)
        if [ -n "$have_receipt" ]; then
          log "error: duplicate -receipt flag"
          exit 2
        fi
        have_receipt=1
        RAW_RECEIPT="${arg#-receipt=}"
        RECEIPT_ARG_IDX="$i"
        RECEIPT_ARG_PREFIX="-receipt="
        i=$((i + 1))
        ;;
      --receipt=*)
        if [ -n "$have_receipt" ]; then
          log "error: duplicate -receipt flag"
          exit 2
        fi
        have_receipt=1
        RAW_RECEIPT="${arg#--receipt=}"
        RECEIPT_ARG_IDX="$i"
        RECEIPT_ARG_PREFIX="--receipt="
        i=$((i + 1))
        ;;
      *)
        log "error: invalid review command or arguments"
        exit 2
        ;;
    esac
  done

  if [ "$subcmd" = submit ] && [ -z "$saw_dashdash" ]; then
    log "error: invalid review command or arguments"
    exit 2
  fi

  if [ -n "$have_receipt" ]; then
    [ -n "$RAW_RECEIPT" ] || {
      log "error: -receipt requires a non-empty file path"
      exit 2
    }
    return 0
  fi

  case "$subcmd" in
    submit | get | cancel)
      log "error: -receipt FILE is required"
      exit 2
      ;;
    verify-mcp)
      # Allow verify-mcp without -receipt to fail cleanly before minting if omitted.
      log "error: -receipt FILE is required"
      exit 2
      ;;
  esac
}

main() {
  local client status=0 subcmd="" canon_receipt="" rsv_out="" rsv_inode=""
  local -a env=() client_args=("$@")

  if [ "${1-}" = retire-orphan-gen ]; then
    shift
    cmd_retire_orphan_gen "$@"
    return $?
  fi

  if [ -z "${DRYDOCK_GATEWAY_URL-}" ] && [ "${DRYDOCK_PLATFORM:-kind}" != kind ]; then
    log "error: DRYDOCK_GATEWAY_URL is required when DRYDOCK_PLATFORM=$DRYDOCK_PLATFORM"
    exit 2
  fi
  gateway_origin >/dev/null
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  resolve_gateway_route "$DRYDOCK_GATEWAY_URL" copy-ca
  if [ "$GATEWAY_ROUTE" = local-kind ]; then
    check_gateway_ca
  else
    subcmd="${1-}"
    parse_remote_receipt_arg "$@"
    canon_receipt="$(/usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" pr-review-path --receipt="$RAW_RECEIPT")" || exit 2
    client_args[RECEIPT_ARG_IDX]="${RECEIPT_ARG_PREFIX}${canon_receipt}"
  fi

  use_go
  check_build_files ./cmd/pr-review
  if [ "$GATEWAY_ROUTE" = local-kind ]; then
    # shellcheck disable=SC2034 # mint_gateway_token (gateway-client.sh) runs it
    KUBECTL="$(trusted_tool kubectl)"
    use_cluster_kubeconfig
  fi

  client="$SCRATCH_HOME/pr-review"
  env -i "${GO_ENV[@]}" "$GO" -C "$ROOT" build -mod=readonly -o "$client" ./cmd/pr-review ||
    die "could not build cmd/pr-review"

  if [ "$GATEWAY_ROUTE" = remote ]; then
    recheck_gateway_generation
    if [ "$subcmd" = submit ]; then
      rsv_out="$(/usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" pr-review-reserve-gen \
        --receipt="$canon_receipt" --generation "$GATEWAY_GENERATION")" || exit 2
      rsv_inode="${rsv_out%%$'\n'*}"
      [ -n "$rsv_inode" ] || die "failed to reserve receipt generation sidecar"
      RESERVED_GEN_INODE="$rsv_inode"
      RESERVED_GEN_RECEIPT="$canon_receipt"
    else
      /usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" pr-review-verify-gen \
        --receipt="$canon_receipt" --generation "$GATEWAY_GENERATION" >/dev/null || exit 2
    fi
  fi

  mint_gateway_token 10m pr-review
  recheck_gateway_generation

  # The client reads the reviewed commits with git: no git configuration of the user's steers it.
  env=("PATH=$SYSTEM_PATH" "HOME=$SCRATCH_HOME" "LANG=C" "LC_ALL=C" "GIT_CONFIG_NOSYSTEM=1" "GIT_CONFIG_GLOBAL=/dev/null"
    "KUBERC=off" "DRYDOCK_GATEWAY_URL=$GATEWAY_ORIGIN")
  [ -z "${TMPDIR-}" ] || env+=("TMPDIR=$TMPDIR")
  [ -z "${DRYDOCK_GATEWAY_CA-}" ] || env+=("DRYDOCK_GATEWAY_CA=$DRYDOCK_GATEWAY_CA")
  [ -z "${DRYDOCK_GATEWAY_ACCEPTANCE_ID-}" ] || env+=("DRYDOCK_GATEWAY_ACCEPTANCE_ID=$DRYDOCK_GATEWAY_ACCEPTANCE_ID")
  # The client runs in the background so INT and TERM reach it through cleanup.
  env -i "${env[@]}" "$client" ${client_args[@]+"${client_args[@]}"} < <(printf '%s\n' "$TOKEN") &
  CLIENT_PID=$!
  TOKEN=""
  wait "$CLIENT_PID" || status=$?
  CLIENT_PID=""
  return "$status"
}

main "$@"
