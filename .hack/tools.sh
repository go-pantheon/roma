#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
root=$PWD
source "$root/.hack/util.sh"
linter=${GOLANGCI_LINT_BIN:-golangci-lint}

case ${1:-} in
    lint|test|fix|tidy) ;;
    test_coverage) echo "mode: atomic" >coverage.txt ;;
    *) echo "use: lint, test, test_coverage, fix, tidy"; exit 0 ;;
esac

modules=$(util::find_modules)
while IFS= read -r module; do
    (
        cd "$module"
        echo "$1 $module"
        case $1 in
            lint) "$linter" run --timeout=5m --config="$root/.golangci.yml" ;;
            fix) "$linter" run -v --fix --timeout=5m --config="$root/.golangci.yml" ;;
            test) go test -race ./... ;;
            tidy) go mod tidy ;;
            test_coverage)
                profile=$(mktemp)
                trap 'rm -f "$profile"' EXIT
                go test -race -coverprofile="$profile" -covermode=atomic ./...
                tail -n +2 "$profile" >>"$root/coverage.txt"
                ;;
        esac
    ) </dev/null
done <<<"$modules"
