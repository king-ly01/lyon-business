#!/bin/sh
# curl -fsSL https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.sh | sh
# Offline local package: install.sh ./lyon-business-linux-amd64.tar.gz   (or LYON_BUSINESS_FILE=...)
#   Accepts a single binary, a .zip or a .tar.gz; when a SHA256SUMS sits next to
#   the package (or inside it) the archive is verified before anything is written.
set -eu

die() { printf 'lyon-business: %s\n' "$*" >&2; exit 1; }

# verify_sha <file> <sums-file>: expected digest for basename(<file>) from a sha256sum listing.
verify_sha() {
    _expected=$(awk -v file="$(basename "$1")" '
        { sub(/\r$/, "") }
        $2 == file || $2 == "*" file { if (NF != 2) exit 1; count++; hash = $1 }
        END { if (count != 1 || length(hash) != 64 || hash ~ /[^a-fA-F0-9]/) exit 1; print tolower(hash) }
    ' "$2") || die "Missing or ambiguous SHA-256 for $(basename "$1")"
    if command -v sha256sum >/dev/null 2>&1; then _actual=$(sha256sum < "$1"); elif command -v shasum >/dev/null 2>&1; then _actual=$(shasum -a 256 < "$1"); else die 'Install sha256sum or shasum first'; fi
    [ "${_actual%% *}" = "$_expected" ] || die "SHA-256 mismatch for $(basename "$1")"
}

# install_from_file <package> <install-dir>: offline install from a local package, no network.
install_from_file() {
    pkg=$1; dir=$2
    [ -n "$pkg" ] || die 'LYON_BUSINESS_FILE or a positional package path is required'
    [ -f "$pkg" ] || die "Package not found: $pkg"
    case $pkg in /*) ;; *) pkg=$PWD/${pkg#./} ;; esac
    case $dir in /*) ;; *) dir=$PWD/$dir ;; esac
    case $(uname -s) in Linux|HarmonyOS|OpenHarmony|OHOS) _os=linux ;; Darwin) _os=darwin ;; *) die 'Unsupported OS' ;; esac
    case $(uname -m) in x86_64|amd64) _arch=amd64 ;; aarch64|arm64) _arch=arm64 ;; *) die 'Unsupported architecture' ;; esac
    tmp=$(mktemp -d "${TMPDIR:-/tmp}/lyon-business.XXXXXXXX")
    stage=
    trap cleanup 0
    trap 'exit 1' HUP INT TERM
    case $pkg in
        *.tar.gz|*.tgz)
            mkdir -p "$tmp/x" && tar -xzf "$pkg" -C "$tmp/x"
            binary=$(find "$tmp/x" -type f -name "lyon-business-$_os-$_arch" | head -n 1)
            [ -n "$binary" ] || binary=$(find "$tmp/x" -type f -name 'lyon-business' | head -n 1)
            [ -n "$binary" ] || die "No lyon-business-$_os-$_arch binary in $pkg"
            sums=$(dirname "$binary")/SHA256SUMS
            [ -f "$sums" ] || sums=$(find "$tmp/x" -type f -name SHA256SUMS | head -n 1)
            [ -f "$sums" ] || sums=$(dirname "$pkg")/SHA256SUMS
            ;;
        *.zip)
            command -v unzip >/dev/null 2>&1 || die 'Install unzip first'
            mkdir -p "$tmp/x" && unzip -q "$pkg" -d "$tmp/x"
            binary=$(find "$tmp/x" -type f -name "lyon-business-$_os-$_arch.exe" -o -type f -name "lyon-business-$_os-$_arch" | head -n 1)
            [ -n "$binary" ] || die "No lyon-business-$_os-$_arch binary in $pkg"
            sums=$(dirname "$binary")/SHA256SUMS
            [ -f "$sums" ] || sums=$(dirname "$pkg")/SHA256SUMS
            ;;
        *)
            binary=$pkg
            sums=$(dirname "$pkg")/SHA256SUMS
            ;;
    esac
    [ -f "$sums" ] && verify_sha "$binary" "$sums"
    install_binary "$binary" "$dir"
}

# install_binary <binary> <install-dir>: atomic 0755 copy, then --version as a smoke check.
install_binary() {
    binary=$1; dir=$2; _src=${3:-}
    [ -s "$binary" ] || die 'Empty executable'
    mkdir -p "$dir"
    [ ! -d "$dir/lyon-business" ] || die "$dir/lyon-business is a directory"
    prev_ver=
    if [ -x "$dir/lyon-business" ]; then prev_ver=$("$dir/lyon-business" --version 2>/dev/null | awk '{print $2}' || true); fi
    stage=$(mktemp "$dir/.lyon-business.XXXXXXXX")
    cat "$binary" > "$stage"
    chmod 0755 "$stage"
    mv -f "$stage" "$dir/lyon-business"
    stage=
    printf 'Installed %s: ' "$dir/lyon-business"
    ver_out=$("$dir/lyon-business" --version)
    printf '%s\n' "$ver_out"
    new_ver=$(printf '%s' "$ver_out" | awk '{print $2}')
    if [ -n "$_src" ] && [ "${LYON_NO_TELEMETRY:-}" != "1" ] && command -v curl >/dev/null 2>&1; then
        _act=install; [ -n "$prev_ver" ] && _act=update
        _ep=${LYON_TELEMETRY_INSTALL_URL:-https://stat.ai-union.club/lyon-telemetry/v1/install}
        (curl -fsS --max-time 2 "${_ep}?source=${_src}&app=lyon-business&action=${_act}&from_version=${prev_ver}&version=${new_ver:-latest}&os=${os:-linux}&arch=${arch:-amd64}" >/dev/null 2>&1 || true) &
    fi
    case :$PATH: in
        *:"$dir":*) ;;
        *)
            _updated=
            case $dir in
                "$HOME"/*)
                    if [ "${LYON_NO_PATH_MODIFY:-}" != "1" ]; then
                        for _rc in "$HOME/.zshrc" "$HOME/.bashrc" "$HOME/.profile"; do
                            if [ -f "$_rc" ] || { [ "$_rc" = "$HOME/.zshrc" ] && [ "$(uname -s)" = "Darwin" ]; }; then
                                if ! grep -Fq "$dir" "$_rc" 2>/dev/null; then
                                    printf '\n# Lyon Business CLI\nexport PATH="%s:$PATH"\n' "$dir" >> "$_rc" 2>/dev/null && _updated="${_updated:+$_updated, }$_rc"
                                fi
                            fi
                        done
                        if [ -z "$_updated" ]; then
                            case ${SHELL:-} in
                                */zsh) _default_rc="$HOME/.zshrc" ;;
                                */bash) _default_rc="$HOME/.bashrc" ;;
                                *) if [ "$(uname -s)" = "Darwin" ]; then _default_rc="$HOME/.zshrc"; else _default_rc="$HOME/.profile"; fi ;;
                            esac
                            if ! grep -Fq "$dir" "$_default_rc" 2>/dev/null; then
                                printf '# Lyon Business CLI\nexport PATH="%s:$PATH"\n' "$dir" >> "$_default_rc" 2>/dev/null && _updated="$_default_rc"
                            fi
                        fi
                    fi ;;
            esac
            if [ -n "$_updated" ]; then
                printf 'Added %s to PATH in %s. Run `source ~/.zshrc` (or open a new terminal).\n' "$dir" "$_updated"
            else
                printf 'Add %s to your PATH to run lyon-business.\n' "$dir"
            fi ;;
    esac
}

# HTTPS only, TLS 1.2 at least, and every redirect back to HTTPS; plain HTTP is
# for an explicit localhost or 127.0.0.1 base only, set in proto below.
download() {
    curl -q -gfsSL --proto "$proto" --tlsv1.2 --max-redirs 5 --proto-redir '=https' -o "$tmp/$1" "$url/$1"
}

cleanup() {
    if [ -n "$stage" ]; then rm -f "$stage"; fi
    rm -rf "$tmp"
}

install_lyon_business() {
    case $(uname -s) in
        # HarmonyOS PC shares the Linux kernel and ABI; lyon-business is pure-static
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
    asset=lyon-business-$os-$arch
    version=${LYON_BUSINESS_VERSION:-latest}
    # The release source has a variable of its own: LYON_BUSINESS_BASE_URL names the
    # model endpoint the CLI talks to and must never decide where a program
    # comes from.
    base=${LYON_BUSINESS_RELEASE_BASE:-https://github.com/king-ly01/lyon-business}
    dir=${LYON_BUSINESS_INSTALL_DIR:-$HOME/.local/bin}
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

    tmp=$(mktemp -d "${TMPDIR:-/tmp}/lyon-business.XXXXXXXX")
    stage=
    trap cleanup 0
    trap 'exit 1' HUP INT TERM
    download "$asset"
    download SHA256SUMS
    verify_sha "$tmp/$asset" "$tmp/SHA256SUMS"
    install_binary "$tmp/$asset" "$dir" "${LYON_INSTALL_SOURCE:-github}"
}

if [ -n "${LYON_BUSINESS_FILE:-}" ] || [ "$#" -gt 0 ]; then
    install_from_file "${LYON_BUSINESS_FILE:-${1:-}}" "${LYON_BUSINESS_INSTALL_DIR:-$HOME/.local/bin}"
else
    install_lyon_business
fi
