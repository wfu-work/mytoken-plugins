#!/usr/bin/env bash
set -euo pipefail
export CGO_ENABLED=0

# Build and package first-party myToken plugins into zero-symlink .mtpkg (tar.gz) archives.
#
# Usage:
#   bash scripts/release/package-plugins.sh [options]
#
# Options:
#   --goos <os>                 Target GOOS (default: $GOOS or `go env GOOS`)
#   --goarch <arch>             Target GOARCH (default: $GOARCH or `go env GOARCH`)
#   --targets <os/arch,...>     Comma-separated GOOS/GOARCH list (overrides --goos/--goarch)
#   --plugins-dir <path>        Root plugins directory (default: plugins)
#   --modules-file <path>       Package only the listed module directories (one per line)
#   --starter                   Package only the three offline starter plugins
#   --out-dir <path>            Output directory (default: build/plugins or build/starter)
#   --clean                     Remove existing .mtpkg and SHA256SUMS in --out-dir first
#   -h, --help                  Show this help message

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"

PLUGINS_DIR="${ROOT_DIR}/plugins"
OUT_DIR="${OUT_DIR:-}"
STARTER=0
MODULES_FILE=""
TARGET_GOOS="${GOOS:-}"
TARGET_GOARCH="${GOARCH:-}"
TARGETS_CSV=""
CLEAN_OUT=0
GOTOOLCHAIN="${GOTOOLCHAIN:-auto}"

usage() {
  sed -n '4,/^$/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --goos)
      [[ $# -ge 2 ]] || { echo "error: --goos requires a value" >&2; exit 2; }
      TARGET_GOOS="$2"
      shift 2
      ;;
    --goarch)
      [[ $# -ge 2 ]] || { echo "error: --goarch requires a value" >&2; exit 2; }
      TARGET_GOARCH="$2"
      shift 2
      ;;
    --targets)
      [[ $# -ge 2 ]] || { echo "error: --targets requires a value" >&2; exit 2; }
      TARGETS_CSV="$2"
      shift 2
      ;;
    --plugins-dir)
      [[ $# -ge 2 ]] || { echo "error: --plugins-dir requires a value" >&2; exit 2; }
      PLUGINS_DIR="$2"
      shift 2
      ;;
    --modules-file)
      [[ $# -ge 2 ]] || { echo "error: --modules-file requires a value" >&2; exit 2; }
      MODULES_FILE="$2"
      shift 2
      ;;
    --starter)
      STARTER=1
      shift
      ;;
    --out-dir)
      [[ $# -ge 2 ]] || { echo "error: --out-dir requires a value" >&2; exit 2; }
      OUT_DIR="$2"
      shift 2
      ;;
    --clean)
      CLEAN_OUT=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

declare -a TARGETS=()
if [[ -n "${TARGETS_CSV}" ]]; then
  IFS=',' read -r -a TARGETS <<< "${TARGETS_CSV}"
else
  if [[ -z "${TARGET_GOOS}" ]]; then
    TARGET_GOOS="$(GOTOOLCHAIN="${GOTOOLCHAIN}" go env GOOS)"
  fi
  if [[ -z "${TARGET_GOARCH}" ]]; then
    TARGET_GOARCH="$(GOTOOLCHAIN="${GOTOOLCHAIN}" go env GOARCH)"
  fi
  TARGETS=("${TARGET_GOOS}/${TARGET_GOARCH}")
fi

if [[ ! -d "${PLUGINS_DIR}" ]]; then
  echo "error: plugins directory not found: ${PLUGINS_DIR}" >&2
  exit 1
fi

PLUGINS_DIR="$(cd "${PLUGINS_DIR}" && pwd -P)"

# Validate every module and ID before touching an existing output directory.
host_os="$(go env GOHOSTOS)"
host_arch="$(go env GOHOSTARCH)"
(
  cd "${ROOT_DIR}"
  GOOS="${host_os}" GOARCH="${host_arch}" go run . check-sources -plugins-dir "${PLUGINS_DIR}"
)

# Select from source so missing offline plugins fail the release instead of
# silently using a partial or stale catalog from another architecture.
if [[ -n "${MODULES_FILE}" ]]; then
  [[ "${STARTER}" -eq 0 && -f "${MODULES_FILE}" && -n "${OUT_DIR}" ]] || exit 2
  plugin_dirs=()
  while IFS= read -r name; do
    [[ "$name" =~ ^[a-z0-9][a-z0-9._-]*$ && "$name" != *..* && -f "${PLUGINS_DIR}/$name/go.mod" ]] || exit 2
    plugin_dirs+=("${PLUGINS_DIR}/$name")
  done < "${MODULES_FILE}"
elif [[ "${STARTER}" -eq 1 ]]; then
  OUT_DIR="${OUT_DIR:-${ROOT_DIR}/build/starter}"
  plugin_dirs=()
  for name in api-docs cli-companion playground; do
    dir="${PLUGINS_DIR}/${name}"
    if [[ ! -f "${dir}/go.mod" || ! -f "${dir}/manifest.json" ]]; then
      echo "error: missing starter plugin ${name} in ${PLUGINS_DIR}" >&2
      exit 1
    fi
    plugin_dirs+=("${dir}")
  done
else
  OUT_DIR="${OUT_DIR:-${ROOT_DIR}/build/plugins}"
  plugin_dirs=("${PLUGINS_DIR}"/*/)
fi

mkdir -p "${OUT_DIR}"
if [[ "${CLEAN_OUT}" -eq 1 ]]; then
  rm -f "${OUT_DIR}"/*.mtpkg "${OUT_DIR}/SHA256SUMS"
fi

if [[ -n "${MODULES_FILE}" && ! -s "${MODULES_FILE}" ]]; then
  : > "${OUT_DIR}/SHA256SUMS"
  echo "[plugin] No new official packages needed"
  exit 0
fi

TMP_PARENT="$(cd "${TMPDIR:-/tmp}" && pwd -P)"
TMP_ROOT="$(mktemp -d "${TMP_PARENT%/}/mytoken-plugins-pkg.XXXXXX")"
cleanup() {
  # Delete only the resolved temporary directory created by this invocation.
  local resolved
  resolved="$(cd "${TMP_ROOT}" && pwd -P)" || return
  case "${resolved}" in
    "${TMP_PARENT%/}/mytoken-plugins-pkg."*) rm -rf -- "${resolved}" ;;
  esac
}
trap cleanup EXIT

# Build the manifest helper for the host, not for the sidecar target. This
# also avoids relying on the Python Store alias on clean Windows machines.
manifest_tool="${TMP_ROOT}/pluginmanifest"
if [[ "${host_os}" == "windows" ]]; then
  manifest_tool="${manifest_tool}.exe"
fi
(
  cd "${ROOT_DIR}"
  CGO_ENABLED=0 GOOS="${host_os}" GOARCH="${host_arch}" go build -o "${manifest_tool}" ./tools/pluginmanifest
)

sha256_files() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$@"
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$@"
  else
    echo "error: neither sha256sum nor shasum is installed" >&2
    exit 1
  fi
}

PACKAGED_COUNT=0

for target in "${TARGETS[@]}"; do
  goos="${target%%/*}"
  goarch="${target##*/}"
  if [[ -z "${goos}" || -z "${goarch}" || "${goos}" == "${target}" ]]; then
    echo "error: invalid target '${target}' (expected goos/goarch)" >&2
    exit 2
  fi

  for plugin_dir in "${plugin_dirs[@]}"; do
    stage_dir="$(mktemp -d "${TMP_ROOT}/plugin.XXXXXX")"
    info="$("${manifest_tool}" "${goos}" "${plugin_dir}/manifest.json" "${stage_dir}/manifest.json")"
    IFS=$'\t' read -r plugin_id plugin_ver plugin_rt stage_ep <<< "${info}"

    if [[ "${STARTER}" -eq 1 && "${plugin_id}" != "mytoken-${plugin_dir##*/}" ]]; then
      echo "error: unexpected starter plugin ID ${plugin_id} in ${plugin_dir}" >&2
      exit 1
    fi

    pkg_name="${plugin_id}-${plugin_ver}-${goos}-${goarch}.mtpkg"
    build_goos="${goos}"
    build_goarch="${goarch}"
    if [[ "${plugin_rt}" == "wasm" ]]; then
      build_goos="wasip1"
      build_goarch="wasm"
    fi

    bin_dest="${stage_dir}/${stage_ep}"
    mkdir -p "$(dirname "${bin_dest}")"

    echo "[plugin] Building ${plugin_id}@${plugin_ver} (${build_goos}/${build_goarch}) -> ${stage_ep}..."
    (
      cd "${plugin_dir}"
      GOTOOLCHAIN="${GOTOOLCHAIN}" CGO_ENABLED=0 GOOS="${build_goos}" GOARCH="${build_goarch}" \
        go build -buildvcs=false -trimpath -ldflags "-s -w" -o "${bin_dest}" .
    )

    chmod 0644 "${stage_dir}/manifest.json"
    chmod 0755 "${bin_dest}"

    # Enforce strict zero-symlink guarantee required by internal/core/pluginhost/signing.
    if [[ -n "$(find "${stage_dir}" -type l -print)" ]]; then
      echo "error: symlink detected in staging directory ${stage_dir}" >&2
      exit 1
    fi

    # Strip macOS extended attributes if present so archives stay clean and portable.
    if command -v xattr >/dev/null 2>&1; then
      xattr -cr "${stage_dir}" 2>/dev/null || true
    fi

    pkg_path="${OUT_DIR}/${pkg_name}"
    rm -f "${pkg_path}"

    COPYFILE_DISABLE=1 tar -czf "${pkg_path}" -C "${stage_dir}" "manifest.json" "${stage_ep}"
    chmod 0644 "${pkg_path}"
    PACKAGED_COUNT=$((PACKAGED_COUNT + 1))
    echo "[plugin] Packaged ${pkg_path}"
    rm -f -- "${bin_dest}" "${stage_dir}/manifest.json"
  done
done

if [[ "${PACKAGED_COUNT}" -eq 0 ]]; then
  echo "error: no valid plugins (go.mod + manifest.json) found under ${PLUGINS_DIR}" >&2
  exit 1
fi

(
  cd "${OUT_DIR}"
  mapfile_list=()
  while IFS= read -r f; do
    mapfile_list+=("${f}")
  done < <(LC_ALL=C ls -1 -- *.mtpkg)
  sha256_files "${mapfile_list[@]}" > SHA256SUMS
)

echo "[plugin] Packaged ${PACKAGED_COUNT} .mtpkg archive(s); checksums written to ${OUT_DIR}/SHA256SUMS"
