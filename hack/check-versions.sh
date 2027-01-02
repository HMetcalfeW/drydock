#!/usr/bin/env bash
# Fails unless every file that restates a pin from install/versions.env agrees with it.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

# Pinned in infra/kind/versions.tf and .terraform.lock.hcl, not in versions.env.
KIND_PROVIDER_VERSION=0.13.0
# Pinned in the versions.tf and .terraform.lock.hcl of each module under infra/aws, not in versions.env.
AWS_PROVIDER_VERSION=6.75.0

failures=0

fail() {
  log "mismatch: $*"
  failures=$((failures + 1))
}

check_go_mod() {
  local file="$ROOT/go.mod" got
  [ -f "$file" ] || {
    fail "go.mod is missing"
    return 0
  }
  got="$(awk '$1 == "go" { print $2; exit }' "$file")"
  [ "$got" = "$GO_VERSION" ] || fail "go.mod has go '${got:-<none>}', versions.env GO_VERSION is '$GO_VERSION'"
}

# Every Dockerfile that builds with golang does so with GO_VERSION in each such stage. The root one must be
# there and have such a stage, and so must images/build-agent/Dockerfile where there is one: its image is
# Alpine, so it alone may take the tag's -alpine variant. They are searched for, hidden directories aside,
# so a new one is covered. An image in an ARG, a quoted one and a continued FROM line cannot be read here,
# so they are refused.
check_dockerfiles() {
  local rel froms needed suffix
  [ -f "$ROOT/Dockerfile" ] || fail "Dockerfile is missing"
  while IFS= read -r rel; do
    rel="${rel#./}"
    if grep -Eiq '^[[:space:]]*(FROM[[:space:]].*(["'\'']|\\[[:space:]]*$)|ARG[[:space:]].*(golang[:@]|=["'\'']?golang))' "$ROOT/$rel"; then
      fail "$rel: write each image unquoted on one FROM line, not in an ARG, so that its golang tag can be checked"
    fi
    froms="$(grep -Ei '^[[:space:]]*FROM[[:space:]]+(--[^[:space:]]+[[:space:]]+)*([^[:space:]]*/)?golang([:@[:space:]]|$)' "$ROOT/$rel" || true)"
    needed="" suffix=""
    case "$rel" in
      Dockerfile) needed=1 ;;
      images/build-agent/Dockerfile) needed=1 suffix="(-alpine)?" ;;
    esac
    [ -n "$froms" ] || [ -n "$needed" ] || continue
    # The tag must end at the version: golang:1.27.5 matches, golang:1.27.50 and golang:1.27 do not.
    if [ -z "$froms" ] || grep -Eqv "golang:$GO_VERSION$suffix([@[:space:]]|\$)" <<<"$froms"; then
      fail "$rel has no 'FROM golang:$GO_VERSION' builder stage, or one on another tag (GO_VERSION in versions.env)"
    fi
  done < <(cd "$ROOT" && find . -name '.?*' -prune -o -type f \( -name Dockerfile -o -name 'Dockerfile.*' -o -name '*.Dockerfile' \) \
    ! -name '*.dockerignore' -print | LC_ALL=C sort)
}

# Reads the file REL into CONTENT. Reports a mismatch and returns 1 when it holds a byte other than printable
# ASCII, tab, LF and CR, so that no line is read as another one: bash 5's read drops a NUL. LC_ALL=C makes
# the range space to ~ the printable ASCII.
read_ascii() {
  local rel="$1" LC_ALL=C
  CONTENT=""
  # read returns 0 only at a NUL, so 1 is a whole file without one.
  if IFS= read -r -d '' CONTENT <"$ROOT/$rel" || [[ "$CONTENT" == *[!$'\t\n\r '-~]* ]]; then
    fail "$rel holds a byte other than printable ASCII, tab, LF and CR"
    return 1
  fi
}

check_opentofu() {
  local rel="$1" label="$2" provider_ver="$3" file="$ROOT/$1"
  [ -f "$file" ] || {
    fail "$rel is missing"
    return 0
  }
  read_ascii "$rel" || return 0
  [[ "$CONTENT" == *"~> $OPENTOFU_VERSION"* ]] ||
    fail "$rel lacks '~> $OPENTOFU_VERSION' (OPENTOFU_VERSION in versions.env)"
  [[ "$CONTENT" == *"\"$provider_ver\""* ]] ||
    fail "$rel lacks $label provider version $provider_ver"
}

check_kagent_config() {
  local rel="$1" file="$ROOT/$1" got
  [ -f "$file" ] || {
    fail "$rel is missing"
    return 0
  }
  # The version: key inside the two-space-indented install.substrate block.
  got="$(awk '
    /^  substrate:/ { ins = 1; next }
    ins && /^  [^ ]/ { ins = 0 }
    ins && $1 == "version:" { gsub(/"/, "", $2); print $2; exit }
  ' "$file")"
  [ "$got" = "$SUBSTRATE_VERSION" ] ||
    fail "$rel has install.substrate.version '${got:-<none>}', versions.env SUBSTRATE_VERSION is '$SUBSTRATE_VERSION'"
  # The bundledPostgresImage: key of the install block, without which the CLI's own image runs.
  got="$(awk '
    /^install:/ { ins = 1; next }
    ins && /^[^ #]/ { ins = 0 }
    ins && /^  bundledPostgresImage:/ { gsub(/"/, "", $2); print $2; exit }
  ' "$file")"
  { [ -n "$got" ] && [ "$got" = "${POSTGRES_IMAGE:-}" ]; } ||
    fail "$rel has install.bundledPostgresImage '${got:-<none>}', versions.env POSTGRES_IMAGE is '${POSTGRES_IMAGE:-<unset>}'"
}

# The tag says which release the image is, and the digest fixes its bytes.
check_postgres_image() {
  local re='^[^[:space:]@]+:[A-Za-z0-9_][A-Za-z0-9._-]*@sha256:[0123456789abcdef]{64}$'
  [[ "${POSTGRES_IMAGE:-}" =~ $re ]] ||
    fail "POSTGRES_IMAGE '${POSTGRES_IMAGE:-<unset>}' is not <name>:<tag>@sha256:<64 lowercase hex> (versions.env)"
}

# The images that drydock runs in place of the Substrate chart's own defaults: each pin has a tag and a digest, and
# install/values/substrate.yaml restates it as images.<key>.
check_substrate_images() {
  local rel=install/values/substrate.yaml pair var got
  local re='^[^[:space:]@]+:[A-Za-z0-9_][A-Za-z0-9._-]*@sha256:[0123456789abcdef]{64}$'
  [ -f "$ROOT/$rel" ] || {
    fail "$rel is missing"
    return 0
  }
  for pair in RUSTFS_IMAGE:rustfs AWSCLI_IMAGE:awsCli; do
    var="${pair%:*}"
    [[ "${!var:-}" =~ $re ]] ||
      fail "$var '${!var:-<unset>}' is not <name>:<tag>@sha256:<64 lowercase hex> (versions.env)"
    # Every such key of the images block, so that a second one, which Helm would take, cannot go unseen.
    got="$(awk -v key="${pair#*:}:" '
      /^images:/ { ins = 1; next }
      ins && /^[^ #]/ { ins = 0 }
      ins && /^  [^ #]/ && $1 == key { gsub(/"/, "", $2); print $2 }
    ' "$ROOT/$rel")"
    { [ -n "$got" ] && [ "$got" = "${!var:-}" ]; } ||
      fail "$rel has images.${pair#*:} '${got:-<none>}', versions.env $var is '${!var:-<unset>}'"
  done
}

# KUBERNETES_VERSION selects the core schemas hack/lint-chart.sh validates against, so it must be the
# Kubernetes version the kind node image runs: the tag vX.Y.Z of KIND_NODE_IMAGE.
check_kubernetes_version() {
  local tag="" re='^[^@]*:v([0-9][0-9.]*)(@.*)?$'
  [[ ! "${KIND_NODE_IMAGE:-}" =~ $re ]] || tag="${BASH_REMATCH[1]}"
  [ -n "$tag" ] || {
    fail "KIND_NODE_IMAGE '${KIND_NODE_IMAGE:-<unset>}' has no tag vX.Y.Z, so KUBERNETES_VERSION cannot be checked"
    return 0
  }
  [ "${KUBERNETES_VERSION:-}" = "$tag" ] ||
    fail "KUBERNETES_VERSION '${KUBERNETES_VERSION:-<unset>}' differs from the version '$tag' in KIND_NODE_IMAGE (versions.env)"
}

# hack/cluster-check.sh reports a cluster off kind below KUBERNETES_PATCHED_VERSION, which is therefore a
# release of KUBERNETES_VERSION's minor, at that version or a later patch.
check_kubernetes_patched_version() {
  local got="${KUBERNETES_PATCHED_VERSION:-}" base="${KUBERNETES_VERSION:-}" re='^[0-9]+\.[0-9]+\.[0-9]+$'
  if [[ ! "$got" =~ $re ]]; then
    fail "KUBERNETES_PATCHED_VERSION '${got:-<unset>}' is not X.Y.Z (versions.env)"
  elif [[ ! "$base" =~ $re ]] || [ "${got%.*}" != "${base%.*}" ]; then
    fail "KUBERNETES_PATCHED_VERSION '$got' is not of the same minor as KUBERNETES_VERSION '${base:-<unset>}' (versions.env)"
  elif [ "$((10#${got##*.}))" -lt "$((10#${base##*.}))" ]; then
    fail "KUBERNETES_PATCHED_VERSION '$got' is lower than KUBERNETES_VERSION '$base' (versions.env)"
  fi
}

# The EKS module's default is the minor of KUBERNETES_VERSION, so that the cluster runs the Kubernetes
# version the manifests are validated against.
check_eks_kubernetes_version() {
  local rel=infra/aws/eks/variables.tf got want="${KUBERNETES_VERSION:-}"
  want="${want%.*}"
  [ -f "$ROOT/$rel" ] || {
    fail "$rel is missing"
    return 0
  }
  got="$(awk '
    /^variable "kubernetes_version"/ { inv = 1; next }
    inv && /^}/ { exit }
    inv && $1 == "default" { gsub(/"/, "", $3); print $3; exit }
  ' "$ROOT/$rel")"
  [ "$got" = "$want" ] ||
    fail "$rel has kubernetes_version default '${got:-<none>}', KUBERNETES_VERSION in versions.env is minor '$want'"
}

check_agentgateway_digests() {
  local var val
  for var in AGENTGATEWAY_CONTROLLER_DIGEST AGENTGATEWAY_PROXY_DIGEST; do
    val="${!var:-}"
    if [[ ! "$val" =~ ^sha256:[0123456789abcdef]{64}$ ]]; then
      fail "$var '${val:-<unset>}' is not a sha256:<64 lowercase hex> digest (versions.env)"
    fi
  done
}

check_metrics_server_pins() {
  local val
  val="${METRICS_SERVER_VERSION:-}"
  if [[ ! "$val" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    fail "METRICS_SERVER_VERSION '${val:-<unset>}' is not X.Y.Z (versions.env)"
  fi
  val="${METRICS_SERVER_SHA256:-}"
  if [[ ! "$val" =~ ^[0123456789abcdef]{64}$ ]]; then
    fail "METRICS_SERVER_SHA256 '${val:-<unset>}' is not 64 lowercase hex (versions.env)"
  fi
  val="${METRICS_SERVER_IMAGE_DIGEST:-}"
  if [[ ! "$val" =~ ^sha256:[0123456789abcdef]{64}$ ]]; then
    fail "METRICS_SERVER_IMAGE_DIGEST '${val:-<unset>}' is not a sha256:<64 lowercase hex> digest (versions.env)"
  fi
}

# oci_references: every chart and image install/oci-digests.txt records, at the pinned versions.
# hack/drift.sh --update-digests reads the list from here. The agentgateway images are not in it: they
# are pinned in versions.env, which the chart templates restate.
oci_references() {
  local name
  for name in agentgateway agentgateway-crds; do
    printf 'cr.agentgateway.dev/charts/%s:v%s\n' "$name" "${AGENTGATEWAY_VERSION:-}"
  done
  printf 'ghcr.io/kagent-dev/kagent/controller:%s\n' "${KAGENT_VERSION:-}"
  for name in kagent kagent-crds; do
    printf 'ghcr.io/kagent-dev/kagent/helm/%s:%s\n' "$name" "${KAGENT_VERSION:-}"
  done
  for name in ate-idp-server ateapi atecontroller atelet ateworker-gvisor kubernetes-secrets objectstore-plugin podcertcontroller; do
    printf 'ghcr.io/kagent-dev/substrate/%s:v%s\n' "$name" "${SUBSTRATE_VERSION:-}"
  done
  for name in substrate substrate-atelet substrate-crds substrate-podcert; do
    printf 'ghcr.io/kagent-dev/substrate/helm/%s:%s\n' "$name" "${SUBSTRATE_VERSION:-}"
  done
}

# check_oci_digests: the record holds one well-formed digest for each reference of the pinned versions and
# nothing else.
check_oci_digests() {
  local file="$ROOT/install/oci-digests.txt" fix="run hack/drift.sh --update-digests" refs ref digest lines
  local re='^sha256:[0123456789abcdef]{64}$' recorded i
  [ -f "$file" ] || {
    fail "install/oci-digests.txt is missing; $fix"
    return 0
  }
  read_ascii install/oci-digests.txt || return 0
  refs="$(oci_references)"
  # The record is read once: recorded holds the reference of each of its lines, for the count below.
  recorded=()
  while read -r ref digest || [ -n "$ref" ]; do
    case "$ref" in '' | '#'*) continue ;; esac
    recorded+=("$ref")
    [[ $'\n'"$refs"$'\n' == *$'\n'"$ref"$'\n'* ]] ||
      fail "install/oci-digests.txt records $ref, which no pinned version uses; $fix"
    [[ "$digest" =~ $re ]] ||
      fail "install/oci-digests.txt has a malformed digest for $ref: '$digest'; $fix"
  done <"$file"
  for ref in $refs; do
    lines=0
    for ((i = 0; i < ${#recorded[@]}; i++)); do
      [ "${recorded[i]}" != "$ref" ] || lines=$((lines + 1))
    done
    [ "$lines" -eq 1 ] || fail "install/oci-digests.txt has $lines lines for $ref, need 1; $fix"
  done
}

# gateway_image_pins FILE emits `<doc>\t<field>\t=<val>=` for every AgentgatewayParameters document
# in FILE, using <none> when a field is absent and wrapping values in `=` sentinels so read with
# IFS=$'\t' preserves leading/trailing whitespace in quoted YAML values.
gateway_image_pins() {
  local file="$1"
  awk -v q="'" '
    function flush() {
      if (in_params) {
        print doc "\ttag\t=" (tag_n == 0 ? "<none>" : tag) "="
        print doc "\tdigest\t=" (digest_n == 0 ? "<none>" : digest) "="
      }
      in_params = 0
      in_spec = 0
      in_image = 0
      tag = ""
      tag_n = 0
      digest = ""
      digest_n = 0
    }
    function strip_val(line,   val) {
      val = line
      sub(/^    [^:]+:[[:space:]]*/, "", val)
      sub(/[[:space:]]+#.*$/, "", val)
      sub(/[[:space:]]+$/, "", val)
      if (length(val) >= 2 &&
          ((substr(val, 1, 1) == "\"" && substr(val, length(val), 1) == "\"") ||
           (substr(val, 1, 1) == q && substr(val, length(val), 1) == q))) {
        val = substr(val, 2, length(val) - 2)
      }
      return val
    }
    { sub(/\r$/, "") }
    /^(---|\.\.\.)([[:space:]]+(#.*)?)?$/ { flush(); next }
    /^[[:space:]]*#/ { next }
    /^kind:[[:space:]]*/ {
      if ($0 ~ /^kind:[[:space:]]*AgentgatewayParameters([[:space:]]+(#.*)?)?$/) {
        flush()
        doc++
        in_params = 1
      } else {
        flush()
      }
      next
    }
    in_params && /^spec:([[:space:]]+(#.*)?)?$/ { in_spec = 1; in_image = 0; next }
    in_params && /^[^[:space:]]/ { in_spec = 0; in_image = 0 }
    in_spec && /^  image:([[:space:]]+(#.*)?)?$/ { in_image = 1; next }
    in_spec && /^  [^[:space:]]/ { in_image = 0 }
    in_image && /^    [^[:space:]]/ && $1 == "tag:" {
      v = strip_val($0)
      tag_n++
      tag = (tag_n == 1 ? v : tag "," v)
      next
    }
    in_image && /^    [^[:space:]]/ && $1 == "digest:" {
      v = strip_val($0)
      digest_n++
      digest = (digest_n == 1 ? v : digest "," v)
      next
    }
    END { flush() }
  ' "$file"
}

check_gateway_template() {
  local rel="$1"
  local file="$ROOT/$rel" want_tag pins doc field val
  [ -f "$file" ] || {
    fail "$rel is missing"
    return 0
  }
  want_tag="v${AGENTGATEWAY_VERSION:-}"
  pins="$(gateway_image_pins "$file")"
  if [ -z "$pins" ]; then
    fail "$rel has no AgentgatewayParameters document"
    return 0
  fi
  while IFS=$'\t' read -r doc field val; do
    val="${val#=}"
    val="${val%=}"
    case "$field" in
      tag)
        [ -n "${AGENTGATEWAY_VERSION:-}" ] && [ "$val" = "$want_tag" ] ||
          fail "$rel has spec.image.tag '$val' (AgentgatewayParameters #$doc), versions.env AGENTGATEWAY_VERSION is '${AGENTGATEWAY_VERSION:-<unset>}' (want '$want_tag')"
        ;;
      digest)
        [ -n "${AGENTGATEWAY_PROXY_DIGEST:-}" ] && [ "$val" = "$AGENTGATEWAY_PROXY_DIGEST" ] ||
          fail "$rel has spec.image.digest '$val' (AgentgatewayParameters #$doc), versions.env AGENTGATEWAY_PROXY_DIGEST is '${AGENTGATEWAY_PROXY_DIGEST:-<unset>}'"
        ;;
    esac
  done <<<"$pins"
}

# custom_gcl_pins FILE emits `<key>\t=<val>=` lines for the top-level `version:` and the
# `github.com/HMetcalfeW/nilguard` plugin entry under `plugins:`.
custom_gcl_pins() {
  local file="$1"
  awk -v q="'" '
    function strip_val(raw,   val, c, i, tail) {
      val = raw
      sub(/^[[:space:]]+/, "", val)
      c = substr(val, 1, 1)
      if (c == "\"" || c == q) {
        val = substr(val, 2)
        i = index(val, c)
        if (i > 0) {
          tail = substr(val, i + 1)
          if (tail ~ /^[[:space:]]*(#.*)?$/) {
            return substr(val, 1, i - 1)
          }
        }
        sub(/[[:space:]]+$/, "", raw)
        return raw
      }
      sub(/[[:space:]]+#.*$/, "", val)
      sub(/[[:space:]]+$/, "", val)
      return val
    }
    function append_val(cur, cnt, val) {
      return cnt == 1 ? val : cur "," val
    }
    function flush_item() {
      if (in_item && item_mod == "github.com/HMetcalfeW/nilguard") {
        ng_count++
        ng_ver = (item_ver_n == 0 ? "<none>" : item_ver)
        ng_imp = (item_imp_n == 0 ? "<none>" : item_imp)
      }
      in_item = 0
      dash_indent = -1
      item_indent = -1
      item_mod = ""
      item_mod_n = 0
      item_ver = ""
      item_ver_n = 0
      item_imp = ""
      item_imp_n = 0
    }
    function handle_item_kv(kv,   v) {
      if (kv ~ /^module:[[:space:]]*/) {
        v = kv
        sub(/^module:[[:space:]]*/, "", v)
        item_mod_n++
        item_mod = append_val(item_mod, item_mod_n, strip_val(v))
      } else if (kv ~ /^version:[[:space:]]*/) {
        v = kv
        sub(/^version:[[:space:]]*/, "", v)
        item_ver_n++
        item_ver = append_val(item_ver, item_ver_n, strip_val(v))
      } else if (kv ~ /^import:[[:space:]]*/) {
        v = kv
        sub(/^import:[[:space:]]*/, "", v)
        item_imp_n++
        item_imp = append_val(item_imp, item_imp_n, strip_val(v))
      }
    }
    { sub(/\r$/, "") }
    /^[[:space:]]*$/ || /^[[:space:]]*#/ { next }
    /^version:[[:space:]]*/ {
      flush_item()
      in_plugins = 0
      v = $0
      sub(/^version:[[:space:]]*/, "", v)
      gcl_ver_n++
      gcl_ver = append_val(gcl_ver, gcl_ver_n, strip_val(v))
      next
    }
    /^plugins:[[:space:]]*(#.*)?$/ {
      flush_item()
      in_plugins = 1
      next
    }
    /^[^[:space:]#-]/ {
      flush_item()
      in_plugins = 0
      next
    }
    in_plugins {
      match($0, /^[ ]*/)
      ind = RLENGTH
      rest = substr($0, ind + 1)
      if (rest ~ /^-[[:space:]]+/ || rest ~ /^-$/) {
        if (!in_item || ind == dash_indent) {
          flush_item()
          in_item = 1
          dash_indent = ind
          after = rest
          sub(/^-[[:space:]]*/, "", after)
          if (after != "" && after !~ /^#/) {
            match(rest, /^-[[:space:]]*/)
            item_indent = ind + RLENGTH
            handle_item_kv(after)
          }
          next
        }
      }
      if (in_item) {
        if (ind <= dash_indent) {
          flush_item()
          in_plugins = 0
          next
        }
        if (item_indent < 0) {
          item_indent = ind
        }
        if (ind == item_indent) {
          handle_item_kv(rest)
        }
      }
    }
    END {
      flush_item()
      print "gcl_version\t=" (gcl_ver_n == 0 ? "<none>" : gcl_ver) "="
      print "nilguard_count\t=" (ng_count + 0) "="
      print "nilguard_version\t=" (ng_count == 1 ? ng_ver : "<none>") "="
      print "nilguard_import\t=" (ng_count == 1 ? ng_imp : "<none>") "="
    }
  ' "$file"
}

check_custom_gcl() {
  local file="$ROOT/.custom-gcl.yml" pins key val
  local gcl_ver="<none>" ng_count=0 ng_ver="<none>" ng_imp="<none>"
  local want_gcl="v${GOLANGCI_LINT_VERSION:-}" want_ng="v${NILGUARD_VERSION:-}"
  local want_imp="github.com/HMetcalfeW/nilguard/golangci"
  [ -f "$file" ] || {
    fail ".custom-gcl.yml is missing"
    return 0
  }
  pins="$(custom_gcl_pins "$file")"
  while IFS=$'\t' read -r key val; do
    val="${val#=}"
    val="${val%=}"
    case "$key" in
      gcl_version) gcl_ver="$val" ;;
      nilguard_count) ng_count="$val" ;;
      nilguard_version) ng_ver="$val" ;;
      nilguard_import) ng_imp="$val" ;;
    esac
  done <<<"$pins"
  [ -n "${GOLANGCI_LINT_VERSION:-}" ] && [ "$gcl_ver" = "$want_gcl" ] ||
    fail ".custom-gcl.yml has version '$gcl_ver', versions.env GOLANGCI_LINT_VERSION is '${GOLANGCI_LINT_VERSION:-<unset>}' (want '$want_gcl')"
  if [ "$ng_count" -ne 1 ]; then
    fail ".custom-gcl.yml has $ng_count plugin entries for github.com/HMetcalfeW/nilguard, need 1"
    return 0
  fi
  [ -n "${NILGUARD_VERSION:-}" ] && [ "$ng_ver" = "$want_ng" ] ||
    fail ".custom-gcl.yml has nilguard plugin version '$ng_ver', versions.env NILGUARD_VERSION is '${NILGUARD_VERSION:-<unset>}' (want '$want_ng')"
  [ "$ng_imp" = "$want_imp" ] ||
    fail ".custom-gcl.yml has nilguard plugin import '$ng_imp', want '$want_imp'"
}

# The lint tools come from .bin/ (hack/tools.sh, verified by checksum). A .bin/ left over from an
# older pin would lint with the wrong version, so a present but stale tool fails here; an absent one
# is reported by `make lint-prereqs`.
bin_version() {
  local bin="$ROOT/.bin/$1"
  case "$1" in
    tofu) "$bin" version 2>/dev/null | awk 'NR == 1 { sub(/^OpenTofu v/, ""); print; exit }' ;;
    tflint) "$bin" --version 2>/dev/null | awk 'NR == 1 { print $3; exit }' ;;
    golangci-lint) "$bin" --version 2>/dev/null | awk 'NR == 1 { print $4; exit }' ;;
    shellcheck) "$bin" --version 2>/dev/null | awk '$1 == "version:" { print $2; exit }' ;;
  esac
}

check_bin_tool() {
  local tool="$1" var="$2" want="$3" got
  [ -x "$ROOT/.bin/$tool" ] || return 0
  got="$(bin_version "$tool" || true)"
  [ "$got" = "$want" ] ||
    fail ".bin/$tool is '${got:-<unreadable>}', need $want ($var in versions.env); run: make tools; if that keeps it, update install/checksums.txt, run hack/tools.sh --update-binaries, then make tools again"
}

if [ "${1-}" = --oci-references ]; then
  oci_references
  exit 0
fi

check_go_mod
check_dockerfiles
check_opentofu infra/kind/versions.tf kind "$KIND_PROVIDER_VERSION"
check_opentofu infra/aws/bedrock/versions.tf AWS "$AWS_PROVIDER_VERSION"
check_opentofu infra/aws/eks/versions.tf AWS "$AWS_PROVIDER_VERSION"
check_postgres_image
check_kagent_config install/kagent-config.yaml
check_kagent_config install/kagent-config-eks.yaml
check_substrate_images
check_kubernetes_version
check_kubernetes_patched_version
check_eks_kubernetes_version
check_agentgateway_digests
check_oci_digests
check_metrics_server_pins
check_gateway_template charts/drydock/templates/inference/gateway.yaml
check_gateway_template charts/drydock/templates/orchestration/gateway.yaml
check_custom_gcl
check_bin_tool tofu OPENTOFU_VERSION "$OPENTOFU_VERSION"
check_bin_tool tflint TFLINT_VERSION "$TFLINT_VERSION"
check_bin_tool golangci-lint GOLANGCI_LINT_VERSION "$GOLANGCI_LINT_VERSION"
check_bin_tool shellcheck SHELLCHECK_VERSION "$SHELLCHECK_VERSION"
[ "$failures" -eq 0 ] || die "$failures version mismatch(es)"
log "versions consistent"
