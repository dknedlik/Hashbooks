#!/usr/bin/env bash
set -euo pipefail

# Reset local HashBooks dev data to the clean, zero-user golden L1 starter set,
# paired read-only with the local L2 OLA1 archive.
#
# Never modifies SEED_DIR and refuses to touch /var/lib/hashbooks.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

SEED_DIR="${HB_SEED_DIR:-/Users/david/data/hashbooks-seed}"
DATA_DIR="${REPO_ROOT}/data"
ADDR="127.0.0.1:8080"
AUTO_YES=0
DO_SERVE=0

usage() {
	cat <<'EOF'
Usage: scripts/reset-local.sh [options]

Options:
  --seed-dir <path>   Golden seed root containing l1-data/ and ol-archive.bin
                      (default: $HB_SEED_DIR or /Users/david/data/hashbooks-seed)
  --data-dir <path>   Local dev data directory to reset (default: <repo>/data)
  --addr <host:port>  Address printed/used with --serve (default: 127.0.0.1:8080)
  --yes               Skip interactive confirmation prompt
  --serve             Run hashbooks serve immediately after resetting
  -h, --help          Show this help
EOF
}

while [[ $# -gt 0 ]]; do
	case "$1" in
		--seed-dir)
			[[ $# -ge 2 ]] || { echo "error: --seed-dir requires a value" >&2; exit 2; }
			SEED_DIR="$2"
			shift 2
			;;
		--data-dir)
			[[ $# -ge 2 ]] || { echo "error: --data-dir requires a value" >&2; exit 2; }
			DATA_DIR="$2"
			shift 2
			;;
		--addr)
			[[ $# -ge 2 ]] || { echo "error: --addr requires a value" >&2; exit 2; }
			ADDR="$2"
			shift 2
			;;
		--yes)
			AUTO_YES=1
			shift
			;;
		--serve)
			DO_SERVE=1
			shift
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			echo "error: unknown option: $1" >&2
			usage >&2
			exit 2
			;;
	esac
done

L1_SRC="${SEED_DIR%/}/l1-data"
L2_ARCHIVE="${SEED_DIR%/}/ol-archive.bin"

if [[ ! -f "${L1_SRC}/snapshot.bin" ]]; then
	echo "error: missing starter L1 snapshot: ${L1_SRC}/snapshot.bin" >&2
	exit 1
fi
if [[ ! -f "${L2_ARCHIVE}" ]]; then
	echo "error: missing L2 archive: ${L2_ARCHIVE}" >&2
	exit 1
fi
if [[ -d "${L1_SRC}/users" ]]; then
	echo "error: starter L1 directory contains users/: ${L1_SRC}/users" >&2
	exit 1
fi

if [[ -L "${DATA_DIR}" ]]; then
	echo "error: refusing to reset symlinked data dir: ${DATA_DIR}" >&2
	exit 1
fi

mkdir -p "${DATA_DIR}"
REAL_DATA="$(cd "${DATA_DIR}" && pwd -P)"
REAL_SEED="$(cd "${SEED_DIR}" && pwd -P)"
REAL_HOME="$(cd "${HOME}" && pwd -P)"

case "${REAL_DATA}" in
	/|"${REAL_HOME}"|/var/lib/hashbooks|/var/lib/hashbooks/*|"${REAL_SEED}"|"${REAL_SEED}"/*)
		echo "error: refusing unsafe target data dir: ${REAL_DATA}" >&2
		exit 1
		;;
esac

if [[ "${REAL_SEED}" == "${REAL_DATA}"/* ]]; then
	echo "error: target data dir contains seed dir (${REAL_SEED})" >&2
	exit 1
fi

if [[ -f "${REAL_DATA}/LOCK" ]] && command -v lsof >/dev/null 2>&1; then
	if lsof -t "${REAL_DATA}/LOCK" >/dev/null 2>&1; then
		echo "error: ${REAL_DATA}/LOCK is currently open by a running process; stop hashbooks first" >&2
		exit 1
	fi
fi

if [[ "${AUTO_YES}" -ne 1 ]]; then
	echo "This will PERMANENTLY delete all contents of: ${REAL_DATA}"
	echo "and clone the clean starter L1 snapshot from: ${L1_SRC}"
	echo "L2 archive (read-only in place): ${L2_ARCHIVE}"
	printf "Continue? [y/N] "
	read -r reply
	case "${reply}" in
		y|Y|yes|YES) ;;
		*) echo "Aborted."; exit 0 ;;
	esac
fi

copy_file() {
	local src="$1" dst="$2"
	# Use APFS copy-on-write clone on macOS when supported; fall back to plain cp.
	if cp -c "${src}" "${dst}" 2>/dev/null; then
		return 0
	fi
	cp "${src}" "${dst}"
}

echo "Resetting ${REAL_DATA} ..."
find "${REAL_DATA}" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
chmod 0700 "${REAL_DATA}"

copy_file "${L1_SRC}/snapshot.bin" "${REAL_DATA}/snapshot.bin"
chmod 0600 "${REAL_DATA}/snapshot.bin"

if [[ -f "${L1_SRC}/search.idx" ]]; then
	copy_file "${L1_SRC}/search.idx" "${REAL_DATA}/search.idx"
	chmod 0600 "${REAL_DATA}/search.idx"
fi

if [[ -f "${L1_SRC}/seed-manifest.json" ]]; then
	copy_file "${L1_SRC}/seed-manifest.json" "${REAL_DATA}/seed-manifest.json"
	chmod 0644 "${REAL_DATA}/seed-manifest.json"
fi

: > "${REAL_DATA}/wal.log"
chmod 0600 "${REAL_DATA}/wal.log"
mkdir -p "${REAL_DATA}/covers" "${REAL_DATA}/imports"
chmod 0700 "${REAL_DATA}/covers" "${REAL_DATA}/imports"

BASE_URL="http://${ADDR}"
echo "Done. Clean zero-user starter L1 ready at: ${REAL_DATA}"
ls -lh "${REAL_DATA}"

if [[ "${DO_SERVE}" -eq 1 ]]; then
	cd "${REPO_ROOT}"
	if [[ "$(uname -s)" == "Darwin" ]] && [[ -z "${HB_GOOGLE_BOOKS_API_KEY+x}" ]] && command -v security >/dev/null 2>&1; then
		kc_user="${USER:-$(id -un)}"
		gb_key=""
		if gb_key="$(security find-generic-password -a "${kc_user}" -s "hashbooks-google-books-api-key" -w 2>/dev/null)" && [[ -n "${gb_key}" ]]; then
			exec env HB_GOOGLE_BOOKS_API_KEY="${gb_key}" go run ./cmd/hashbooks serve \
				-data "${REAL_DATA}" \
				-ol-archive "${L2_ARCHIVE}" \
				-addr "${ADDR}" \
				-base-url "${BASE_URL}" \
				-insecure-http
		fi
	fi
	exec go run ./cmd/hashbooks serve \
		-data "${REAL_DATA}" \
		-ol-archive "${L2_ARCHIVE}" \
		-addr "${ADDR}" \
		-base-url "${BASE_URL}" \
		-insecure-http
else
	echo ""
	echo "Start locally with:"
	echo "  go run ./cmd/hashbooks serve \\"
	echo "    -data ${REAL_DATA} \\"
	echo "    -ol-archive ${L2_ARCHIVE} \\"
	echo "    -addr ${ADDR} \\"
	echo "    -base-url ${BASE_URL} \\"
	echo "    -insecure-http"
fi
