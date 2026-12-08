#!/bin/sh
# 用临时 Go 模块验证 make test 和 workspace 分片脚本。
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
go_bin=${GO:-go}
export GO="$go_bin" GOFLAGS= GOWORK=off
unset RUN RACE SHARDS TIMEOUT COVERPROFILE FAIL_LIST FAIL_WORKSPACE

mkdir -p "$fixture/scripts" "$fixture/internal/workspace"
cp "$root/Makefile" "$fixture/"
cp "$root/scripts/test-workspace.sh" "$fixture/scripts/"
cd "$fixture"

cat >go.mod <<'EOF'
module github.com/Duang777/drove

go 1.24.2
EOF
printf 'package drove\n' >drove.go

cat >internal/workspace/workspace.go <<'EOF'
package workspace

func answer() int { return 42 }
EOF
cat >internal/workspace/workspace_test.go <<'EOF'
package workspace

import (
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("FAIL_LIST") == "1" && len(os.Args) > 1 && os.Args[1] == "-test.list" {
		fmt.Println("TestAlpha")
		os.Exit(17)
	}
	os.Exit(m.Run())
}

func TestAlpha(t *testing.T) {
	if answer() != 42 {
		t.Fatal("unexpected answer")
	}
}
EOF
cat >internal/workspace/race_test.go <<'EOF'
//go:build race

package workspace

import (
	"os"
	"testing"
)

func TestRaceWorkspace(t *testing.T) {
	if os.Getenv("FAIL_WORKSPACE") == "1" {
		t.Fatal("workspace race test ran")
	}
}
EOF

failed=0
expect() {
	name=$1
	expected_status=$2
	expected_output=$3
	shift 3
	status=0
	"$@" >check.log 2>&1 || status=$?
	if [ "$status" -eq "$expected_status" ] && grep -Fq -- "$expected_output" check.log; then
		printf 'ok: %s\n' "$name"
	else
		printf 'FAIL: %s (expected exit %s and output containing %s, got exit %s)\n' \
			"$name" "$expected_status" "$expected_output" "$status" >&2
		cat check.log >&2
		failed=1
	fi
}

for invalid in 0 00 9223372036854775808 99999999999999999999999999999999999999 +1 2x; do
	expect "reject SHARDS=$invalid" 2 'SHARDS must be a positive integer' \
		env SHARDS="$invalid" RACE=0 scripts/test-workspace.sh
done

expect 'make test runs workspace race tests with inherited RUN and RACE' 2 '--- FAIL: TestRaceWorkspace' \
	env RUN='^TestAlpha$' RACE=0 FAIL_WORKSPACE=1 make test
expect 'make test-workspace still accepts RUN and RACE' 0 'ok internal/workspace 1 tests' \
	env RUN='^TestAlpha$' RACE=0 FAIL_WORKSPACE=1 make test-workspace

mkdir raceonly
cat >raceonly/race_test.go <<'EOF'
//go:build race

package raceonly

import "testing"

func TestRacePackage(t *testing.T) { t.Fatal("race-only package ran") }
EOF
expect 'make test includes packages available only under race' 2 '--- FAIL: TestRacePackage' make test
rm -r raceonly

mkdir broken
printf 'invalid Go source\n' >broken/broken.go
printf 'existing coverage\n' >coverage.out
expect 'make test propagates a partial go list failure' 2 'broken/broken.go' make test
if [ "$(cat coverage.out)" != 'existing coverage' ]; then
	printf 'FAIL: make test overwrote coverage after go list failed\n' >&2
	failed=1
fi
rm -r broken

expect 'a partial test list propagates the test binary exit status' 17 'failed to list' \
	env FAIL_LIST=1 scripts/test-workspace.sh

mkdir "$fixture/bin" "$fixture/with space"
# macOS 的 mktemp -d 可能忽略 TMPDIR，显式提供模板以覆盖该路径。
cat >bin/mktemp <<'EOF'
#!/bin/sh
exec "$REAL_MKTEMP" "$@" "$SHARD_TMPDIR/shards.XXXXXX"
EOF
chmod +x bin/mktemp
profile="$fixture/with space/merged.cover"
expect 'shards write coverage under a temporary path with spaces' 0 'ok internal/workspace 2 tests' \
	env PATH="$fixture/bin:$PATH" REAL_MKTEMP="$(command -v mktemp)" \
	SHARD_TMPDIR="$fixture/with space" SHARDS=02 COVERPROFILE="$profile" scripts/test-workspace.sh
expect 'merged coverage is readable' 0 '100.0%' "$go_bin" tool cover -func="$profile"

rm drove.go
expect 'make test merges coverage when workspace is the only package' 0 '100.0%' make test

exit "$failed"
