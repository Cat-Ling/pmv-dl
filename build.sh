#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

if ! command -v go >/dev/null 2>&1; then
    echo "Error: 'go' toolchain is not installed or not in PATH." >&2
    exit 1
fi

derive_version() {
    if [[ -n "${VERSION:-}" ]]; then
        echo "${VERSION}"
        return
    fi
    if tag="$(git describe --tags --exact-match 2>/dev/null)"; then
        echo "${tag}"
        return
    fi
    if desc="$(git describe --tags --always --dirty 2>/dev/null)"; then
        echo "${desc}"
        return
    fi
    echo "dev"
}

APP_VERSION="$(derive_version)"
LDFLAGS="-s -w -X main.version=${APP_VERSION}"

mode="${1:-local}"
case "$mode" in
    --all|all|release)
        OUTPUT_DIR="dist"
        BINARY_NAME="pmv-dl"
        rm -rf "$OUTPUT_DIR"
        mkdir -p "$OUTPUT_DIR"

        echo "Building ${BINARY_NAME} ${APP_VERSION} for all release targets..."
        targets=(
            "linux/amd64"
            "linux/arm64"
            "darwin/amd64"
            "darwin/arm64"
            "windows/amd64"
            "windows/arm64"
        )

        failures=0
        for target in "${targets[@]}"; do
            GOOS="${target%/*}"
            GOARCH="${target#*/}"
            EXT=""
            if [[ "${GOOS}" == "windows" ]]; then
                EXT=".exe"
            fi
            OUT="${OUTPUT_DIR}/${BINARY_NAME}-${GOOS}-${GOARCH}${EXT}"
            echo "  Building ${OUT}..."
            if CGO_ENABLED=0 GOOS="${GOOS}" GOARCH="${GOARCH}" \
                go build -trimpath -ldflags="${LDFLAGS}" -o "${OUT}" .; then
                size="$(ls -lh "${OUT}" | awk '{print $5}')"
                echo "    OK ${OUT} (${size})"
            else
                echo "    FAIL ${OUT}" >&2
                failures=$((failures + 1))
            fi
        done

        if [[ "$failures" -gt 0 ]]; then
            echo "Build failed for ${failures} target(s)." >&2
            exit 1
        fi

        cp LICENSE "${OUTPUT_DIR}/"
        (
            cd "${OUTPUT_DIR}"
            if command -v sha256sum >/dev/null 2>&1; then
                sha256sum "${BINARY_NAME}-"* LICENSE > SHA256SUMS.txt
            elif command -v shasum >/dev/null 2>&1; then
                shasum -a 256 "${BINARY_NAME}-"* LICENSE > SHA256SUMS.txt
            fi
        )
        echo "Build complete: ${SCRIPT_DIR}/${OUTPUT_DIR}/"
        ls -lh "${OUTPUT_DIR}/"
        ;;
    local|"")
        OUTPUT_BIN="pmv-dl"
        echo "Building ${OUTPUT_BIN} ${APP_VERSION}..."
        CGO_ENABLED=0 go build -trimpath -ldflags="${LDFLAGS}" -o "${OUTPUT_BIN}" .
        if [[ ! -x "${OUTPUT_BIN}" ]]; then
            echo "Error: Build finished but executable '${OUTPUT_BIN}' was not produced." >&2
            exit 1
        fi
        echo "Build complete: ${SCRIPT_DIR}/${OUTPUT_BIN}"
        ;;
    *)
        echo "Usage: ./build.sh [local|--all]" >&2
        exit 2
        ;;
esac
