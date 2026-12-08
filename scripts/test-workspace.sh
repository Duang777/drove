#!/bin/sh
# 分片并行运行 internal/workspace 的测试，默认带 -race。
#
# 该包有数百个测试，每个都要建临时仓库并多次启动 git，串行跑在 macOS 上接近
# go test 默认的 10 分钟时限（10 核 macOS 带 -race 实测约 540 秒），慢一点的机器就会超时。
# 测试大量使用 t.Setenv 注入假 git，无法 t.Parallel，
# 因此改为进程级分片：只编译一次测试二进制，把测试名轮转分给 N 个进程并发执行，
# 每个进程拥有独立的环境变量与超时。
#
# 环境变量：
#   GO           Go 命令，默认 go
#   SHARDS       并发进程数，默认取 CPU 核数（最多 8）
#   TIMEOUT      每个分片的超时，默认 20m
#   RACE         设为 0 关闭 -race，默认 1
#   RUN          只运行名称匹配该正则的测试，默认全部
#   COVERPROFILE 设置后把各分片覆盖率合并写入该文件（相对路径以仓库根为基准）
#
# 每个分片结束后核对实际结果数与分配数，漏跑、重复或超时都会使脚本失败。

set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
package=./internal/workspace
go_bin=${GO:-go}
timeout=${TIMEOUT:-20m}
race=${RACE:-1}
run=${RUN:-.}
coverprofile=${COVERPROFILE:-}
case "$coverprofile" in
'' | /*) ;;
*) coverprofile="$root/$coverprofile" ;;
esac

cpus=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
shards=${SHARDS:-$((cpus > 8 ? 8 : cpus))}
valid_shard_count() {
	case "$1" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$1" -gt 0 ] 2>/dev/null
}
if ! valid_shard_count "$shards"; then
	printf 'SHARDS must be a positive integer, got %s\n' "$shards" >&2
	exit 2
fi

work=$(mktemp -d)
keep=0
pids=
cleanup() {
	if [ "$keep" -eq 0 ]; then
		rm -rf "$work"
	fi
}
trap cleanup EXIT
trap 'kill $pids 2>/dev/null || true; exit 130' INT TERM

build_flags=
if [ "$race" != 0 ]; then
	build_flags="-race"
fi
if [ -n "$coverprofile" ]; then
	build_flags="$build_flags -cover"
fi

cd "$root"
printf 'build %s test binary (race=%s)\n' "$package" "$race"
# shellcheck disable=SC2086
"$go_bin" test -c $build_flags -o "$work/workspace.test" "$package"

# 测试二进制要在包目录运行，与 go test 的工作目录保持一致。
# 插桩二进制在未设置 GOCOVERDIR 时会打印警告，列名阶段不收集覆盖率，指向临时目录即可。
cd "$root/internal/workspace"
GOCOVERDIR="$work" "$work/workspace.test" -test.list "$run" >"$work/test.list" || {
	status=$?
	printf 'failed to list %s tests (exit %s)\n' "$package" "$status" >&2
	cat "$work/test.list" >&2 || true
	exit "$status"
}
awk '/^Test/' "$work/test.list" >"$work/all.list"
total=$(wc -l <"$work/all.list" | tr -d ' ')
if [ "$total" -eq 0 ]; then
	printf 'no tests match RUN=%s\n' "$run" >&2
	exit 2
fi
if [ "$shards" -gt "$total" ]; then
	shards=$total
fi

printf 'run %s tests in %s shards (timeout %s per shard)\n' "$total" "$shards" "$timeout"
started=$(date +%s)

shard=0
while [ "$shard" -lt "$shards" ]; do
	awk -v n="$shards" -v i="$shard" '(NR - 1) % n == i' "$work/all.list" >"$work/shard-$shard.list"
	pattern="^($(paste -s -d'|' "$work/shard-$shard.list"))\$"
	set -- -test.v -test.count=1 -test.timeout="$timeout" -test.run "$pattern"
	if [ -n "$coverprofile" ]; then
		set -- "$@" "-test.coverprofile=$work/shard-$shard.cover"
	fi
	# 不经子 shell 启动，使 $! 就是测试进程本身，中断时才能杀掉它。
	"$work/workspace.test" "$@" >"$work/shard-$shard.log" 2>&1 &
	pids="$pids $!"
	shard=$((shard + 1))
done

failed=0
shard=0
reported_total=0
for pid in $pids; do
	status=0
	wait "$pid" || status=$?
	log="$work/shard-$shard.log"
	assigned=$(wc -l <"$work/shard-$shard.list" | tr -d ' ')
	passed=$(grep -c '^--- PASS: ' "$log" || true)
	skipped=$(grep -c '^--- SKIP: ' "$log" || true)
	failures=$(grep -c '^--- FAIL: ' "$log" || true)
	reported=$((passed + skipped + failures))
	reported_total=$((reported_total + reported))
	if [ "$status" -ne 0 ] || [ "$failures" -ne 0 ] || [ "$reported" -ne "$assigned" ]; then
		failed=1
		printf 'shard %s FAIL: exit=%s assigned=%s pass=%s skip=%s fail=%s\n' \
			"$shard" "$status" "$assigned" "$passed" "$skipped" "$failures" >&2
		grep -E '^(--- FAIL: |panic: |FAIL)' "$log" >&2 || true
		printf '  log: %s\n' "$log" >&2
	else
		printf 'shard %s ok: %s tests (%s skipped)\n' "$shard" "$assigned" "$skipped"
	fi
	shard=$((shard + 1))
done

if [ "$shard" -ne "$shards" ] || [ "$reported_total" -ne "$total" ]; then
	failed=1
	printf 'expected %s shards and %s tests, got %s shards and %s tests\n' \
		"$shards" "$total" "$shard" "$reported_total" >&2
fi

if [ "$failed" -ne 0 ]; then
	keep=1
	printf 'FAIL internal/workspace (logs kept in %s)\n' "$work" >&2
	exit 1
fi

if [ -n "$coverprofile" ]; then
	# 同一覆盖块在各分片里计数不同，按块累加后合并为一份 profile。
	awk '
		/^mode:/ { if (!mode) { print; mode = 1 } next }
		{ n = $NF; $NF = ""; if (!($0 in sum)) order[++k] = $0; sum[$0] += n }
		END { for (i = 1; i <= k; i++) printf "%s%d\n", order[i], sum[order[i]] }
	' "$work"/shard-*.cover >"$coverprofile.tmp"
	mv "$coverprofile.tmp" "$coverprofile"
fi

printf 'ok internal/workspace %s tests in %ss\n' "$total" "$(($(date +%s) - started))"
