#!/bin/sh
# curl -fsSL https://raw.githubusercontent.com/king-ly01/lyonex/main/install.sh | sh
set -eu

die() { printf 'lyonex: %s\n' "$*" >&2; exit 1; }

# HTTPS only, TLS 1.2 at least, and every redirect back to HTTPS; plain HTTP is
# for an explicit localhost or 127.0.0.1 base only, set in proto below.
download() {
    curl -q -gfsSL --proto "$proto" --tlsv1.2 --max-redirs 5 --proto-redir '=https' -o "$tmp/$1" "$url/$1"
}

cleanup() {
    if [ -n "$stage" ]; then rm -f "$stage"; fi
    rm -rf "$tmp"
}

install_lyonex() {
    case $(uname -s) in
        # HarmonyOS PC shares the Linux kernel and ABI; lyonex is pure-static
        # (CGO_ENABLED=0), so the same linux asset runs on glibc and musl alike.
        Linux|HarmonyOS|OpenHarmony|OHOS) os=linux ;;
        Darwin) os=darwin ;;
        *) die 'Unsupported OS' ;;
    esac
    case $(uname -m) in
        x86_64|amd64) arch=amd64 ;;
        aarch64|arm64) arch=arm64 ;;
        *) die 'Unsupported architecture' ;;
    esac
    asset=lyonex-$os-$arch
    version=${LYONEX_VERSION:-latest}
    # The release source has a variable of its own: LYONEX_BASE_URL names the
    # model endpoint the CLI talks to and must never decide where a program
    # comes from.
    base=${LYONEX_RELEASE_BASE:-https://github.com/king-ly01/lyonex}
    dir=${LYONEX_INSTALL_DIR:-$HOME/.local/bin}
    case $dir in /*) ;; *) dir=$PWD/$dir ;; esac
    case $base in
        *'@'*|*'?'*|*'#'*) die 'Invalid repository URL' ;;
        https://?*) proto='=https' ;;
        http://*)
            host=${base#http://}
            host=${host%%/*}
            case ${host%%:*} in localhost|127.0.0.1) ;; *) die 'Use HTTPS for remote downloads' ;; esac
            case $host in *:*) case ${host#*:} in ''|*[!0-9]*) die 'Invalid local port' ;; esac ;; esac
            proto='=https,http' ;;
        *) die 'Expected an HTTPS repository URL' ;;
    esac
    case $version in
        latest) url=${base%/}/releases/latest/download ;;
        .|..|*[!a-zA-Z0-9._+-]*) die 'Invalid release tag' ;;
        *) url=${base%/}/releases/download/$version ;;
    esac

    tmp=$(mktemp -d "${TMPDIR:-/tmp}/lyonex.XXXXXXXX")
    stage=
    trap cleanup 0
    trap 'exit 1' HUP INT TERM
    download "$asset"
    download SHA256SUMS
    expected=$(awk -v file="$asset" '
        { sub(/\r$/, "") }
        $2 == file || $2 == "*" file { if (NF != 2) exit 1; count++; hash = $1 }
        END { if (count != 1 || length(hash) != 64 || hash ~ /[^a-fA-F0-9]/) exit 1; print tolower(hash) }
    ' "$tmp/SHA256SUMS") || die "Missing or ambiguous SHA-256 for $asset"
    binary=$tmp/$asset
    if command -v sha256sum >/dev/null 2>&1; then
        actual=$(sha256sum < "$binary")
    elif command -v shasum >/dev/null 2>&1; then
        actual=$(shasum -a 256 < "$binary")
    else
        die 'Install sha256sum or shasum first'
    fi
    [ "${actual%% *}" = "$expected" ] || die "SHA-256 mismatch for $asset"

    mkdir -p "$dir"
    [ ! -d "$dir/lyonex" ] || die "$dir/lyonex is a directory"
    stage=$(mktemp "$dir/.lyonex.XXXXXXXX")
    cat "$binary" > "$stage"
    [ -s "$stage" ] || die 'Empty executable'
    chmod 0755 "$stage"
    mv -f "$stage" "$dir/lyonex"
    stage=
    printf 'Installed %s: ' "$dir/lyonex"
    "$dir/lyonex" --version
    case :$PATH: in
        *:"$dir":*) ;;
        *) printf 'Add %s to your PATH to run lyonex.\n' "$dir" ;;
    esac
}

install_lyonex
