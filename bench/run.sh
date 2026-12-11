#!/bin/sh
# Runs SCENARIOS.md on watigo and on stock wasmtime, and
# prints one comparison table.
#
#   bench/run.sh [-count N] [-benchtime 1s|100x] [-bench REGEX]
#
# Defaults: -count 5 -benchtime 1s, all scenarios. -bench filters scenario
# names in every harness (e.g. -bench 'add|echo'). The raw benchmark lines
# go to bench/results.txt.
set -e
cd "$(dirname "$0")"
COUNT=5
BENCHTIME=1s
FILTER=".*"
while [ $# -gt 0 ]; do
  case $1 in
    -count) COUNT=$2; shift 2 ;;
    -benchtime) BENCHTIME=$2; shift 2 ;;
    -bench) FILTER=$2; shift 2 ;;
    *) echo "usage: $0 [-count N] [-benchtime D] [-bench REGEX]" >&2; exit 2 ;;
  esac
done
OUT=results.txt
: >$OUT

go test -run '^$' -bench "/^($FILTER)\$" -count "$COUNT" -benchtime "$BENCHTIME" \
  ./watigo/ | tee -a $OUT

# Stock wasmtime twice (native/Cargo.toml): default features (Native), and
# watigo's features and configuration (NativeWatigoConfig).
TC=$HOME/.rustup/toolchains/1.97.1-aarch64-apple-darwin
for features in "" --no-default-features; do
  PATH=$TC/bin:$PATH cargo run --release -q --manifest-path native/Cargo.toml \
    $features --target-dir "native/target/${features:+lean}" -- \
    -count "$COUNT" -benchtime "$BENCHTIME" -bench "/($FILTER)\$" | tee -a $OUT
done

echo
go run ./table <$OUT
