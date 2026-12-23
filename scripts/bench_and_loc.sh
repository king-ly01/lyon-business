#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go version
python3 - <<'PY'
import collections, pathlib
prod = collections.Counter()
test = 0
for p in pathlib.Path('.').rglob('*.go'):
    if any(d in ('.git','vendor','node_modules') for d in p.parts) or p.is_symlink(): continue
    with p.open('rb') as f: n = sum(1 for _ in f)
    if p.name.endswith('_test.go'): test += n
    else: prod[str(p.parent)] += n
print(f'Prod LOC: {sum(prod.values())}  Test LOC: {test}')
for pkg, n in sorted(prod.items(), key=lambda x: (-x[1], x[0])): print(f'{n:7}  {pkg}')
PY
bin="$work/lyon-business"
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$bin" ./cmd/lyon-business
printf 'Release bytes: %s\n' "$(wc -c < "$bin")"
"$bin" --version
python3 - "$bin" <<'PY'
import subprocess, sys, time, statistics, resource
ms = []
for _ in range(11):
    start = time.perf_counter_ns()
    subprocess.run([sys.argv[1], '--version'], check=True, stdout=subprocess.DEVNULL)
    ms.append((time.perf_counter_ns() - start)/1e6)
rss = resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss
if sys.platform == 'darwin': rss //= 1024
print(f'--version (11 warm runs): median {statistics.median(ms):.3f} ms, peak RSS {rss} KiB')
PY
go test -run='^$' -bench='Benchmark(Render|Tool|Display)' -benchmem -benchtime="${BENCHTIME:-500ms}" -count=1 ./internal/ui ./internal/tools
