#!/usr/bin/env bash
# Shared helpers for the Buildkite CI steps:
#   cicd_setup_go_toolchain -- GOROOT/GOPATH/GO resolution + go-junit-report
#   cicd_setup_cpu_baseline -- QDB_CPU_ARCHITECTURE_CORE2 -> GOAMD64
#   cicd_assert_qdb_tree    -- fail fast when the C API or qdb-duck artifact is absent
#   cicd_setup_qdb_env      -- CGO environment, sourced from the root .envrc
#   cicd_trust_workspace    -- let git operate on a checkout owned by another UID
#
# Every step script sources this file, and it is not a pipeline step
# (scripts/cicd/AGENTS.md).

set -eu

# Resolve repo root (two levels up: scripts/cicd/ -> scripts/ -> root).
if command -v realpath > /dev/null 2>&1; then
    _CICD_SCRIPT_DIR="$(realpath "$(dirname "${BASH_SOURCE[0]}")")"
else
    _CICD_SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi
BASE_DIR="$(dirname "$(dirname "${_CICD_SCRIPT_DIR}")")"
export BASE_DIR
export TEST_REPORT_DIR="${BASE_DIR}/test-reports"
mkdir -p "${TEST_REPORT_DIR}"

# cicd_go_test writes one JUnit report per phase and fails if it contains
# no test cases. The callers enable pipefail so a failed go test also fails CI.
cicd_go_test() {
    local report="${TEST_REPORT_DIR}/$1-junit-report.xml"
    shift

    # On FreeBSD with ASLR, the race runtime can exit successfully before
    # any test starts (https://github.com/golang/go/issues/65425).
    local race=true
    if [[ "$(uname)" == FreeBSD ]]; then
        race=false
    fi

    "${GO}" test -race="${race}" "$@" ./... \
        | "${GO_JUNIT_REPORT}" -out "${report}" -iocopy

    if ! grep -Eq '<testcase[[:space:]>]' "${report}"; then
        echo "No Go test cases reported in ${report}" >&2
        return 1
    fi
}


# cicd_trust_workspace lets git operate on the checkout. The docker plugin
# propagates the host UID into the container, and git refuses to operate on
# a workspace owned by a different user, so every step calls this before
# touching the checkout.
cicd_trust_workspace() {
    git config --global --add safe.directory '*'
}

# cicd_setup_go_toolchain derives GO from GOROOT and validates the binary.
#
# Inputs:  GOROOT  -- set by .buildkite/pipeline.yml from
#                     the per-OS QDB_CICD_AGENT_GO<slug>_ROOT agent env var.
#                     The Buildkite agent shell substitutes the value at
#                     job-start.
#          GOPATH  -- set by the same mechanism from QDB_CICD_AGENT_GO<slug>_PATH.
#
# Outputs: GO      -- absolute path to the go binary (${GOROOT}/bin/go[.exe]).
#          GOROOT, GOPATH, PATH -- re-exported (PATH prepended with ${GOROOT}/bin).
#          GO_JUNIT_REPORT -- converter used by 30.test.sh to turn
#                     `go test` output into the JUnit XML Buildkite reports on.
cicd_setup_go_toolchain() {
    if [[ -z "${GOROOT:-}" ]]; then
        echo "cicd_setup_go_toolchain: GOROOT is not set." >&2
        echo "Expected injection from .buildkite/pipeline.yml via QDB_CICD_AGENT_GO<slug>_ROOT." >&2
        return 1
    fi

    # Windows MSYS shells report MINGW* from uname, and the go binary uses .exe there.
    local suffix=""
    if [[ "$(uname)" == MINGW* ]]; then
        suffix=".exe"
    fi

    GO="${GOROOT}/bin/go${suffix}"

    if [[ ! -x "${GO}" ]]; then
        echo "cicd_setup_go_toolchain: go binary not executable at ${GO}" >&2
        echo "cicd_setup_go_toolchain: GOROOT=${GOROOT}" >&2
        echo "cicd_setup_go_toolchain: contents of ${GOROOT}/bin:" >&2
        ls "${GOROOT}/bin" >&2 || true
        return 1
    fi

    export GO GOROOT GOPATH="${GOPATH:-}"
    PATH="${GOROOT}/bin:${PATH}"
    export PATH

    if ! command -v go-junit-report > /dev/null 2>&1; then
        echo "go-junit-report not found, installing"
        "${GO}" install github.com/jstemmer/go-junit-report/v2@latest
    fi
    export GO_JUNIT_REPORT="${GOPATH}/bin/go-junit-report"
    "${GO_JUNIT_REPORT}" --version

    echo "cicd_setup_go_toolchain: GOROOT=${GOROOT}"
    echo "cicd_setup_go_toolchain: GOPATH=${GOPATH:-}"
    echo "cicd_setup_go_toolchain: GO=${GO}"
    echo "cicd_setup_go_toolchain: $("${GO}" version)"
}

export -f cicd_setup_go_toolchain

# cicd_setup_cpu_baseline translates QDB_CPU_ARCHITECTURE_CORE2 into GOAMD64.
#
# QDB_CPU_ARCHITECTURE_CORE2 is quasardb's canonical "build for the legacy
# baseline" switch, which .buildkite/pipeline.yml sets per platform as
# quasardb's own pipeline does. core2 compiles as -march=core2 (up to SSSE3
# only). GOAMD64=v2 requires SSE4.2 and POPCNT, which Core 2 does not have,
# so v1 is the correct floor. The default build is -march=haswell, which is
# v3. There is deliberately no positive haswell flag on either side, so
# absence means haswell.
#
# Inputs:  GO -- resolved by cicd_setup_go_toolchain, so call that first.
#          QDB_CPU_ARCHITECTURE_CORE2 -- "ON", or absent on haswell/ARM legs.
#
# Outputs: GOAMD64 -- exported; go build and go test read it from the env.
cicd_setup_cpu_baseline() {
    local goarch
    goarch="$("${GO}" env GOARCH | tr -d '\r')"

    if [[ "${goarch}" != "amd64" ]]; then
        unset GOAMD64
        echo "cicd_setup_cpu_baseline: GOARCH=${goarch}, GOAMD64 not applicable"
        return
    fi

    if [[ "${QDB_CPU_ARCHITECTURE_CORE2:-OFF}" == "ON" ]]; then
        export GOAMD64="v1"
    else
        export GOAMD64="v3"
    fi

    echo "cicd_setup_cpu_baseline: QDB_CPU_ARCHITECTURE_CORE2=${QDB_CPU_ARCHITECTURE_CORE2:-OFF} GOAMD64=${GOAMD64}"
}

export -f cicd_setup_cpu_baseline

# cicd_assert_qdb_tree fails fast when the extracted C API or the
# qdb-duck package is absent.
#
# The vendored qdb-api-go compiles through cgo against qdb/ (locations
# from .envrc). Without the tree the failure would surface as a cgo
# compiler trace deep inside the build, so this turns it into one clear
# error first. On Linux the static archive is required as well, because
# the binary links libqdb_api.a statically there, and a c-api package
# without it means a quasardb build that predates QDB-19063.
cicd_assert_qdb_tree() {
    if [[ ! -d "${BASE_DIR}/qdb/lib" || ! -d "${BASE_DIR}/qdb/include" ]]; then
        echo "ERROR: expected qdb/lib and qdb/include to be present." >&2
        echo "The qdb-artifacts plugin download (declared in .buildkite/pipeline.yml) populates qdb/." >&2
        return 1
    fi
    if [[ "$(uname)" == "Linux" && ! -f "${BASE_DIR}/qdb/lib/libqdb_api.a" ]]; then
        echo "ERROR: expected qdb/lib/libqdb_api.a for the static Linux link." >&2
        return 1
    fi
    echo "cicd_assert_qdb_tree: qdb/ layout ok"
    # duck/ is qdb-duck's package, which every platform links (ADR-0017).
    if [[ ! -f "${BASE_DIR}/duck/include/duckdb.h" ]]; then
        echo "ERROR: expected duck/include/duckdb.h, the qdb-duck package." >&2
        echo "The qdb-artifacts plugin download (declared in .buildkite/pipeline.yml) populates duck/." >&2
        return 1
    fi
    echo "cicd_assert_qdb_tree: duck/ layout ok"
}

export -f cicd_assert_qdb_tree

# cicd_setup_qdb_env loads the CGO environment from the root .envrc.
#
# bash functions share the parent shell's environment, so every `export`
# in .envrc propagates to the calling step script. Call it after
# cicd_assert_qdb_tree (the paths must exist) and before any ${GO}
# invocation that compiles a package importing internal/qdb, which
# includes golangci-lint's typecheck and `go test`. On Windows .envrc
# also prepends the MinGW gcc to PATH, which cgo (and `go test -race`)
# needs to find.
#
# Outputs: CGO_CFLAGS, CGO_LDFLAGS, GOFLAGS (the DuckDB build tags) and
# the per-OS loader path, exported.
cicd_setup_qdb_env() {
    source "${BASE_DIR}/.envrc"
    echo "cicd_setup_qdb_env: CGO_CFLAGS=${CGO_CFLAGS}"
    echo "cicd_setup_qdb_env: CGO_LDFLAGS=${CGO_LDFLAGS}"
    echo "cicd_setup_qdb_env: GOFLAGS=${GOFLAGS:-}"
    case "$(uname)" in
        FreeBSD) echo "cicd_setup_qdb_env: LD_LIBRARY_PATH=${LD_LIBRARY_PATH}" ;;
        Darwin) echo "cicd_setup_qdb_env: DYLD_LIBRARY_PATH=${DYLD_LIBRARY_PATH}" ;;
        MINGW*) echo "cicd_setup_qdb_env: PATH=${PATH}" ;;
    esac
}

export -f cicd_setup_qdb_env
