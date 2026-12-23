#!/usr/bin/env bash
# Focused shell test suite for deploy/provision-firecracker-host.sh and
# deploy/systemd/runner-center-runtime.service. Runs on macOS and Linux without
# root privileges or touching host system paths.

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
PROVISIONER="$SCRIPT_DIR/provision-firecracker-host.sh"
RUNTIME_UNIT="$SCRIPT_DIR/systemd/runner-center-runtime.service"

TMP_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/rc-provision-test.XXXXXX")
trap 'rm -rf "$TMP_ROOT"' EXIT

PASS=0
FAIL=0

pass() {
  PASS=$((PASS + 1))
  printf 'PASS: %s\n' "$1"
}

fail_test() {
  FAIL=$((FAIL + 1))
  printf 'FAIL: %s\n' "$1" >&2
}

assert_eq() {
  local actual=$1 expected=$2 label=$3
  if [ "$actual" = "$expected" ]; then
    pass "$label"
  else
    fail_test "$label (expected '$expected', got '$actual')"
  fi
}

assert_contains() {
  local haystack=$1 needle=$2 label=$3
  if grep -Fq -- "$needle" <<< "$haystack"; then
    pass "$label"
  else
    fail_test "$label (missing '$needle')"
  fi
}

assert_not_contains() {
  local haystack=$1 needle=$2 label=$3
  if grep -Fq -- "$needle" <<< "$haystack"; then
    fail_test "$label (unexpectedly contained '$needle')"
  else
    pass "$label"
  fi
}

# Extract a top-level bash function from the provisioner so tests run the exact
# production implementation without invoking main-body side effects.
extract_fn() {
  local name=$1
  awk -v fn="$name" '
    $0 ~ "^" fn "\\(\\) \\{" { capture = 1 }
    capture {
      print
      if (heredoc != "") {
        if ($0 == heredoc) heredoc = ""
        next
      }
      if (match($0, /<<'\''?[A-Z_]+'\''?/)) {
        tag = substr($0, RSTART + 2, RLENGTH - 2)
        gsub(/'\''/, "", tag)
        heredoc = tag
        next
      }
      if (/^\}$/) exit
    }
  ' "$PROVISIONER"
}

HELPERS="$TMP_ROOT/helpers.sh"
{
  printf 'set -euo pipefail\n'
  printf 'fail() { printf "error: %%s\\n" "$1" >&2; exit 1; }\n'
  printf 'note() { printf "    %%s\\n" "$1"; }\n'
  for fn in has_sysfs_token validate_hugepages_gib validate_cpu_governor \
    write_host_modules emit_sysctl_if_present raise_sysctl_if_present write_host_forwarding_sysctls \
    write_host_tuning_sysctls apply_optional_sysctls \
    resolve_block_disks queue_floor_rule switch_scheduler configure_storage_queues write_host_tune_script; do
    extract_fn "$fn"
    printf '\n'
  done
} > "$HELPERS"

# 1. Syntax check.
if bash -n "$PROVISIONER"; then
  pass 'bash -n syntax check on provision-firecracker-host.sh'
else
  fail_test 'bash -n syntax check on provision-firecracker-host.sh'
fi

# 2. --help output.
help_out=$(bash "$PROVISIONER" --help)
assert_contains "$help_out" '--hugepages-gib' '--help documents --hugepages-gib'
assert_contains "$help_out" '--cpu-governor' '--help documents --cpu-governor'

# 3. CLI flag validation via stubbed id/uname (stops before touching host).
STUB_BIN="$TMP_ROOT/stub-bin"
mkdir -p "$STUB_BIN"
cat > "$STUB_BIN/id" <<'STUB'
#!/usr/bin/env bash
printf '0\n'
STUB
cat > "$STUB_BIN/uname" <<'STUB'
#!/usr/bin/env bash
case "${1:-}" in
  -m) printf 'x86_64\n' ;;
  *) printf 'Linux\n' ;;
esac
STUB
chmod +x "$STUB_BIN/id" "$STUB_BIN/uname"

FAKE_RT="$TMP_ROOT/fake-runtime"
printf '#!/usr/bin/env bash\nexit 0\n' > "$FAKE_RT"
chmod +x "$FAKE_RT"

run_cli_expect_fail() {
  local label=$1 expected_err=$2
  shift 2
  local err_file="$TMP_ROOT/cli.err"
  if PATH="$STUB_BIN:/usr/bin:/bin" bash "$PROVISIONER" "$@" >/dev/null 2>"$err_file"; then
    fail_test "$label (expected failure, got exit 0)"
  else
    assert_contains "$(cat "$err_file")" "$expected_err" "$label"
  fi
}

run_cli_expect_fail 'CLI rejects --hugepages-gib 0' 'positive whole number' \
  --runtime-binary "$FAKE_RT" --file-backed-pool 32 --hugepages-gib 0
run_cli_expect_fail 'CLI rejects --hugepages-gib 08 (leading zero)' 'positive whole number' \
  --runtime-binary "$FAKE_RT" --file-backed-pool 32 --hugepages-gib 08
run_cli_expect_fail 'CLI rejects --hugepages-gib abc' 'positive whole number' \
  --runtime-binary "$FAKE_RT" --file-backed-pool 32 --hugepages-gib abc
run_cli_expect_fail 'CLI rejects invalid --cpu-governor' 'performance, schedutil, or powersave' \
  --runtime-binary "$FAKE_RT" --file-backed-pool 32 --cpu-governor ondemand

# 4. Helper validation: --hugepages-gib against 80% of MemTotal and 2 MiB sysfs pool.
MEMINFO="$TMP_ROOT/meminfo"
# 16 GiB = 16777216 KiB -> 80% = 13421772 KiB (12 GiB fits, 13 GiB exceeds).
printf 'MemTotal:       16777216 kB\nMemFree:        12000000 kB\n' > "$MEMINFO"
SYS_HP="$TMP_ROOT/sys-hp"
mkdir -p "$SYS_HP/kernel/mm/hugepages/hugepages-2048kB"
printf '0\n' > "$SYS_HP/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages"
SYS_NO_HP="$TMP_ROOT/sys-no-hp"
mkdir -p "$SYS_NO_HP/kernel/mm/hugepages/hugepages-1048576kB"

if bash -c ". '$HELPERS'; validate_hugepages_gib 12 '$MEMINFO' '$SYS_HP'"; then
  pass 'validate_hugepages_gib accepts 12 GiB on 16 GiB host (<=80%) with 2M pool'
else
  fail_test 'validate_hugepages_gib accepts 12 GiB on 16 GiB host (<=80%) with 2M pool'
fi

err_out=$(bash -c ". '$HELPERS'; validate_hugepages_gib 13 '$MEMINFO' '$SYS_HP'" 2>&1 || true)
assert_contains "$err_out" 'exceeds 80%' 'validate_hugepages_gib rejects 13 GiB on 16 GiB host (>80%)'

err_no_2m=$(bash -c ". '$HELPERS'; validate_hugepages_gib 4 '$MEMINFO' '$SYS_NO_HP'" 2>&1 || true)
assert_contains "$err_no_2m" 'hugepages-2048kB/nr_hugepages is unavailable' 'validate_hugepages_gib rejects host without 2 MiB hugepage pool'

for gov in performance schedutil powersave; do
  if bash -c ". '$HELPERS'; validate_cpu_governor '$gov'"; then
    pass "validate_cpu_governor accepts $gov"
  else
    fail_test "validate_cpu_governor accepts $gov"
  fi
done

# 5. Host sysctls & modules generation: full kernel with BBR + fq, low conntrack.
PROC_FULL="$TMP_ROOT/proc-full"
mkdir -p "$PROC_FULL/net/core" "$PROC_FULL/net/ipv4" "$PROC_FULL/net/netfilter" \
  "$PROC_FULL/kernel" "$PROC_FULL/vm" "$PROC_FULL/fs/inotify"
for rel in \
  net/core/rmem_max net/core/wmem_max net/core/netdev_max_backlog net/core/somaxconn \
  net/core/default_qdisc net/ipv4/tcp_rmem net/ipv4/tcp_wmem net/ipv4/tcp_max_syn_backlog \
  net/ipv4/tcp_fastopen net/ipv4/tcp_slow_start_after_idle net/ipv4/tcp_tw_reuse \
  net/ipv4/tcp_congestion_control kernel/sched_autogroup_enabled vm/max_map_count \
  vm/vfs_cache_pressure fs/inotify/max_user_watches \
  fs/inotify/max_user_instances; do
  printf '0\n' > "$PROC_FULL/$rel"
done
printf '65536\n' > "$PROC_FULL/net/netfilter/nf_conntrack_max"

SYSCTL_FWD="$TMP_ROOT/sysctl-fwd.conf"
SYSCTL_FULL="$TMP_ROOT/sysctl-full.conf"
MODULES_FULL="$TMP_ROOT/modules-full.conf"
bash -c ". '$HELPERS'; write_host_modules '$MODULES_FULL' 1 1; write_host_forwarding_sysctls '$SYSCTL_FWD'; write_host_tuning_sysctls '$SYSCTL_FULL' 1 1 '$PROC_FULL'"

sysctl_fwd_txt=$(cat "$SYSCTL_FWD")
sysctl_full_txt=$(cat "$SYSCTL_FULL")
modules_full_txt=$(cat "$MODULES_FULL")
assert_contains "$sysctl_fwd_txt" 'net.ipv4.ip_forward = 1' 'forwarding sysctl keeps ip_forward'
assert_contains "$sysctl_fwd_txt" 'net.ipv4.conf.all.forwarding = 1' 'forwarding sysctl keeps all.forwarding'
assert_contains "$sysctl_full_txt" 'net.core.rmem_max = 33554432' 'full tuning sysctl sets rmem_max'
assert_contains "$sysctl_full_txt" 'net.core.wmem_max = 33554432' 'full tuning sysctl sets wmem_max'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_rmem = 4096 131072 33554432' 'full tuning sysctl sets tcp_rmem'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_wmem = 4096 65536 33554432' 'full tuning sysctl sets tcp_wmem'
assert_contains "$sysctl_full_txt" 'net.core.netdev_max_backlog = 16384' 'full tuning sysctl sets netdev_max_backlog'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_max_syn_backlog = 8192' 'full tuning sysctl sets tcp_max_syn_backlog'
assert_contains "$sysctl_full_txt" 'net.core.somaxconn = 8192' 'full tuning sysctl sets somaxconn'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_fastopen = 3' 'full tuning sysctl sets tcp_fastopen'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_slow_start_after_idle = 0' 'full tuning sysctl sets tcp_slow_start_after_idle'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_tw_reuse = 1' 'full tuning sysctl sets tcp_tw_reuse'
assert_contains "$sysctl_full_txt" 'kernel.sched_autogroup_enabled = 0' 'full tuning sysctl sets sched_autogroup_enabled'
assert_contains "$sysctl_full_txt" 'vm.max_map_count = 262144' 'full tuning sysctl sets vm.max_map_count'
assert_contains "$sysctl_full_txt" 'fs.inotify.max_user_watches = 655360' 'full tuning sysctl sets max_user_watches'
assert_contains "$sysctl_full_txt" 'fs.inotify.max_user_instances = 1280' 'full tuning sysctl sets max_user_instances'
assert_contains "$sysctl_full_txt" 'vm.vfs_cache_pressure = 50' 'full tuning sysctl sets vfs_cache_pressure'
assert_contains "$sysctl_full_txt" 'net.core.default_qdisc = fq' 'full tuning sysctl sets fq when BBR and sch_fq present'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_congestion_control = bbr' 'full tuning sysctl sets bbr when BBR present'
assert_contains "$sysctl_full_txt" 'net.netfilter.nf_conntrack_max = 262144' 'full tuning sysctl raises low nf_conntrack_max'
assert_not_contains "$sysctl_full_txt" 'vm.nr_hugepages' 'sysctl never writes default-size vm.nr_hugepages'
sysctl_active=$(grep -v '^#' "$SYSCTL_FWD" "$SYSCTL_FULL")
assert_not_contains "$sysctl_active" 'net.ipv6.' 'sysctls do not set IPv6 keys'
assert_contains "$modules_full_txt" 'tcp_bbr' 'modules conf includes tcp_bbr when BBR present'
assert_contains "$modules_full_txt" 'sch_fq' 'modules conf includes sch_fq when sch_fq present'

# 5b. BBR available without sch_fq omits default_qdisc=fq, and apply_optional_sysctls
# drops any rejected optional key instead of aborting provisioning.
SYSCTL_NOFQ="$TMP_ROOT/sysctl-nofq.conf"
MODULES_NOFQ="$TMP_ROOT/modules-nofq.conf"
bash -c ". '$HELPERS'; write_host_modules '$MODULES_NOFQ' 1 0; write_host_tuning_sysctls '$SYSCTL_NOFQ' 1 0 '$PROC_FULL'"
assert_contains "$(cat "$SYSCTL_NOFQ")" 'net.ipv4.tcp_congestion_control = bbr' 'BBR without sch_fq still sets bbr'
assert_not_contains "$(cat "$SYSCTL_NOFQ")" 'net.core.default_qdisc = fq' 'BBR without sch_fq omits fq'
assert_not_contains "$(cat "$MODULES_NOFQ")" 'sch_fq' 'modules conf omits sch_fq when unavailable'

FAKE_SYSCTL="$TMP_ROOT/fake-sysctl"
cat > "$FAKE_SYSCTL" <<'STUB'
#!/usr/bin/env bash
case "${2:-}" in
  net.core.default_qdisc=fq) exit 1 ;;
  *) exit 0 ;;
esac
STUB
chmod +x "$FAKE_SYSCTL"
SYSCTL_FILTERED="$TMP_ROOT/sysctl-filtered.conf"
cp "$SYSCTL_FULL" "$SYSCTL_FILTERED"
apply_out=$(bash -c ". '$HELPERS'; apply_optional_sysctls '$SYSCTL_FILTERED' '$FAKE_SYSCTL'")
assert_contains "$apply_out" 'warning: kernel rejected optional sysctl net.core.default_qdisc = fq' 'apply_optional_sysctls warns when kernel rejects an optional key'
assert_not_contains "$(cat "$SYSCTL_FILTERED")" 'net.core.default_qdisc = fq' 'apply_optional_sysctls drops rejected key from persisted file'
assert_contains "$(cat "$SYSCTL_FILTERED")" 'net.ipv4.tcp_congestion_control = bbr' 'apply_optional_sysctls retains accepted keys'

# 6. Minimal kernel: missing optional keys, no BBR, higher conntrack already set.
PROC_MIN="$TMP_ROOT/proc-min"
mkdir -p "$PROC_MIN/net/netfilter" "$PROC_MIN/vm"
printf '524288\n' > "$PROC_MIN/net/netfilter/nf_conntrack_max"
printf '65530\n' > "$PROC_MIN/vm/max_map_count"

SYSCTL_MIN="$TMP_ROOT/sysctl-min.conf"
MODULES_MIN="$TMP_ROOT/modules-min.conf"
bash -c ". '$HELPERS'; write_host_modules '$MODULES_MIN' 0 0; write_host_tuning_sysctls '$SYSCTL_MIN' 0 0 '$PROC_MIN'"

sysctl_min_txt=$(cat "$SYSCTL_MIN")
modules_min_txt=$(cat "$MODULES_MIN")
assert_contains "$sysctl_min_txt" 'vm.max_map_count = 262144' 'minimal tuning sysctl emits present optional key'
assert_not_contains "$sysctl_min_txt" 'net.core.rmem_max' 'minimal tuning sysctl omits absent optional key'
assert_not_contains "$sysctl_min_txt" 'tcp_congestion_control' 'minimal tuning sysctl omits bbr when unavailable'
assert_contains "$sysctl_min_txt" 'net.netfilter.nf_conntrack_max = 524288' 'a higher nf_conntrack_max is kept, and written so a reboot keeps it'

# A host that already allows more keeps its own limits, triples included.
PROC_HIGH="$TMP_ROOT/proc-high"
mkdir -p "$PROC_HIGH/net/ipv4" "$PROC_HIGH/vm"
printf '1048576\n' > "$PROC_HIGH/vm/max_map_count"
printf '8192\t262144\t33554432\n' > "$PROC_HIGH/net/ipv4/tcp_rmem"
printf '2048\t262144\t6291456\n' > "$PROC_HIGH/net/ipv4/tcp_wmem"
bash -c ". '$HELPERS'; write_host_tuning_sysctls '$TMP_ROOT/sysctl-high.conf' 0 0 '$PROC_HIGH'"
assert_contains "$(cat "$TMP_ROOT/sysctl-high.conf")" 'vm.max_map_count = 1048576' 'tuning never lowers a limit'
assert_contains "$(cat "$TMP_ROOT/sysctl-high.conf")" 'net.ipv4.tcp_rmem = 8192 262144 33554432' 'tuning never lowers a buffer minimum or default'
assert_contains "$(cat "$TMP_ROOT/sysctl-high.conf")" 'net.ipv4.tcp_wmem = 4096 262144 33554432' 'tuning raises each number of a triple on its own'
assert_not_contains "$modules_min_txt" 'tcp_bbr' 'modules conf omits tcp_bbr when unavailable'

# 7. Dedicated block storage queue tuning (NVMe partitions deduplicated + SATA SSD + HDD).
SYS_DEV="$TMP_ROOT/sys-devices"
SYS_BLK="$TMP_ROOT/sys-class-block"
mkdir -p "$SYS_DEV/nvme1n1/queue" "$SYS_DEV/nvme1n1/nvme1n1p1" "$SYS_DEV/nvme1n1/nvme1n1p2"
mkdir -p "$SYS_DEV/sdb/queue" "$SYS_DEV/sdb/sdb1"
mkdir -p "$SYS_DEV/sdc/queue"
mkdir -p "$SYS_BLK"

touch "$SYS_DEV/nvme1n1/nvme1n1p1/partition" "$SYS_DEV/nvme1n1/nvme1n1p2/partition"
printf '[mq-deadline] kyber bfq none\n' > "$SYS_DEV/nvme1n1/queue/scheduler"
printf '0\n' > "$SYS_DEV/nvme1n1/queue/rotational"
printf '1\n' > "$SYS_DEV/nvme1n1/queue/rq_affinity"
printf '1\n' > "$SYS_DEV/nvme1n1/queue/add_random"
printf '128\n' > "$SYS_DEV/nvme1n1/queue/read_ahead_kb"
printf '128\n' > "$SYS_DEV/nvme1n1/queue/nr_requests"

touch "$SYS_DEV/sdb/sdb1/partition"
printf 'none [bfq] mq-deadline\n' > "$SYS_DEV/sdb/queue/scheduler"
printf '0\n' > "$SYS_DEV/sdb/queue/rotational"
printf '1\n' > "$SYS_DEV/sdb/queue/rq_affinity"
printf '1\n' > "$SYS_DEV/sdb/queue/add_random"
printf '128\n' > "$SYS_DEV/sdb/queue/read_ahead_kb"
printf '128\n' > "$SYS_DEV/sdb/queue/nr_requests"

printf '[bfq] mq-deadline none\n' > "$SYS_DEV/sdc/queue/scheduler"
printf '1\n' > "$SYS_DEV/sdc/queue/rotational"
printf '1\n' > "$SYS_DEV/sdc/queue/rq_affinity"
printf '1\n' > "$SYS_DEV/sdc/queue/add_random"
printf '4096\n' > "$SYS_DEV/sdc/queue/read_ahead_kb"
printf '2048\n' > "$SYS_DEV/sdc/queue/nr_requests"

ln -s "$SYS_DEV/nvme1n1" "$SYS_BLK/nvme1n1"
ln -s "$SYS_DEV/nvme1n1/nvme1n1p1" "$SYS_BLK/nvme1n1p1"
ln -s "$SYS_DEV/nvme1n1/nvme1n1p2" "$SYS_BLK/nvme1n1p2"
ln -s "$SYS_DEV/sdb" "$SYS_BLK/sdb"
ln -s "$SYS_DEV/sdb/sdb1" "$SYS_BLK/sdb1"
ln -s "$SYS_DEV/sdc" "$SYS_BLK/sdc"

UDEV_NVME="$TMP_ROOT/60-nvme.rules"
bash -c ". '$HELPERS'; configure_storage_queues '$UDEV_NVME' '/dev/nvme1n1p1' '/dev/nvme1n1p2' '$SYS_BLK'"
udev_nvme_txt=$(cat "$UDEV_NVME")
nvme_lines=$(grep -c 'ATTR{queue/scheduler}=' "$UDEV_NVME")
assert_eq "$nvme_lines" '1' 'NVMe partitions on same disk deduplicate to 1 udev rule'
assert_contains "$udev_nvme_txt" 'KERNEL=="nvme1n1"' 'NVMe rule targets parent disk nvme1n1'
assert_contains "$udev_nvme_txt" 'ATTR{queue/scheduler}="none"' 'NVMe rule sets scheduler=none'
assert_contains "$udev_nvme_txt" 'ATTR{queue/rq_affinity}="2"' 'NVMe rule sets rq_affinity=2'
assert_contains "$udev_nvme_txt" 'ATTR{queue/add_random}="0"' 'NVMe rule sets add_random=0'
assert_contains "$udev_nvme_txt" 'ATTR{queue/read_ahead_kb}="256"' 'NVMe rule sets read_ahead_kb=256'
assert_contains "$udev_nvme_txt" 'ATTR{queue/nr_requests}="1024"' 'NVMe rule sets nr_requests=1024'
assert_eq "$(cat "$SYS_DEV/nvme1n1/queue/scheduler")" 'none' 'NVMe immediate apply wrote scheduler=none'
assert_eq "$(cat "$SYS_DEV/nvme1n1/queue/read_ahead_kb")" '256' 'NVMe immediate apply wrote read_ahead_kb=256'

UDEV_MIX="$TMP_ROOT/60-mix.rules"
bash -c ". '$HELPERS'; configure_storage_queues '$UDEV_MIX' '/dev/sdb1' '/dev/sdc' '$SYS_BLK'"
udev_mix_txt=$(cat "$UDEV_MIX")
assert_contains "$udev_mix_txt" 'ACTION=="add", KERNEL=="sdb", ATTR{queue/nr_requests}=="?|??|???|10[01]?|102[0-3]", ATTR{queue/scheduler}="mq-deadline"' 'non-rotational SSD below our queue depth gets mq-deadline as it appears'
assert_contains "$udev_mix_txt" 'KERNEL=="sdc", ATTR{queue/rq_affinity}="2"' 'rotational HDD skips forced SSD scheduler'
# udev matches with shell patterns, so a case statement checks the ones in the rule.
below_floor() { # attribute, value
  local pattern
  pattern=$(sed -n "s/.*KERNEL==\"sdc\", ATTR{queue\/$1}==\"\([^\"]*\)\".*/\1/p" "$UDEV_MIX")
  eval "case $2 in $pattern) echo raise ;; *) echo keep ;; esac"
}
wrong=''
for attribute_floor in read_ahead_kb:256 nr_requests:1024; do
  for value in $(seq 0 1100) 2048 4096 10240; do
    expected=keep
    [ "$value" -ge "${attribute_floor#*:}" ] || expected=raise
    [ "$(below_floor "${attribute_floor%:*}" "$value")" = "$expected" ] || wrong="$wrong $attribute_floor=$value"
  done
done
assert_eq "$wrong" '' 'the udev rule raises every queue limit below ours and no other'
assert_eq "$(cat "$SYS_DEV/sdc/queue/read_ahead_kb") $(cat "$SYS_DEV/sdc/queue/nr_requests")" '4096 2048' \
  'queue limits the host set higher are not lowered'
assert_eq "$(cat "$SYS_DEV/sdb/queue/scheduler")" 'mq-deadline' 'SSD immediate apply wrote mq-deadline'
assert_eq "$(cat "$SYS_DEV/sdc/queue/scheduler")" '[bfq] mq-deadline none' 'HDD scheduler left untouched'

# 8. Generated host-tune.sh (optional THP mode + explicit 2M HugePages + optional CPU governor).
FAKE_SYS="$TMP_ROOT/fake-sys"
mkdir -p "$FAKE_SYS/kernel/mm/transparent_hugepage" \
  "$FAKE_SYS/kernel/mm/hugepages/hugepages-2048kB" \
  "$FAKE_SYS/kernel/mm/hugepages/hugepages-1048576kB" \
  "$FAKE_SYS/devices/system/cpu/cpu0/cpufreq" \
  "$FAKE_SYS/devices/system/cpu/cpu1/cpufreq"
printf 'always [madvise] never\n' > "$FAKE_SYS/kernel/mm/transparent_hugepage/enabled"
printf '0\n' > "$FAKE_SYS/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages"
printf '0\n' > "$FAKE_SYS/kernel/mm/hugepages/hugepages-1048576kB/nr_hugepages"
printf 'powersave performance schedutil\n' > "$FAKE_SYS/devices/system/cpu/cpu0/cpufreq/scaling_available_governors"
printf 'powersave\n' > "$FAKE_SYS/devices/system/cpu/cpu0/cpufreq/scaling_governor"
printf 'powersave performance schedutil\n' > "$FAKE_SYS/devices/system/cpu/cpu1/cpufreq/scaling_available_governors"
printf 'powersave\n' > "$FAKE_SYS/devices/system/cpu/cpu1/cpufreq/scaling_governor"

HOST_TUNE_SH="$TMP_ROOT/host-tune.sh"
bash -c ". '$HELPERS'; write_host_tune_script '$HOST_TUNE_SH' 'performance' '8' 'always'"
bash -n "$HOST_TUNE_SH" && pass 'generated host-tune.sh passes bash -n'
bash "$HOST_TUNE_SH" "$FAKE_SYS"
assert_eq "$(cat "$FAKE_SYS/kernel/mm/transparent_hugepage/enabled")" 'always' 'host-tune sets the THP mode the operator chose'
assert_eq "$(cat "$FAKE_SYS/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages")" '4096' 'host-tune reserves 4096 explicit 2 MiB hugepages for 8 GiB'
assert_eq "$(cat "$FAKE_SYS/kernel/mm/hugepages/hugepages-1048576kB/nr_hugepages")" '0' 'host-tune leaves 1 GiB hugepage pool untouched'
assert_eq "$(cat "$FAKE_SYS/devices/system/cpu/cpu0/cpufreq/scaling_governor")" 'performance' 'host-tune sets cpu0 governor'
assert_eq "$(cat "$FAKE_SYS/devices/system/cpu/cpu1/cpufreq/scaling_governor")" 'performance' 'host-tune sets cpu1 governor'

# Verify host-tune.sh succeeds even when cpufreq does not exist.
FAKE_SYS_NOCPUFREQ="$TMP_ROOT/fake-sys-nocpufreq"
mkdir -p "$FAKE_SYS_NOCPUFREQ/kernel/mm/transparent_hugepage"
printf '[always] madvise never\n' > "$FAKE_SYS_NOCPUFREQ/kernel/mm/transparent_hugepage/enabled"
bash -c ". '$HELPERS'; write_host_tune_script '$HOST_TUNE_SH' 'performance' '8'"
bash "$HOST_TUNE_SH" "$FAKE_SYS_NOCPUFREQ"
assert_eq "$(cat "$FAKE_SYS_NOCPUFREQ/kernel/mm/transparent_hugepage/enabled")" '[always] madvise never' 'host-tune works without cpufreq and leaves an unchosen THP mode alone'

# 9. Static invariants across provisioner and runtime systemd unit.
prov_txt=$(cat "$PROVISIONER")
unit_txt=$(cat "$RUNTIME_UNIT")

assert_contains "$prov_txt" 'discard_blocks = false' 'containerd.toml keeps discard_blocks = false'
assert_contains "$prov_txt" 'async_remove = true' 'containerd.toml enables async_remove = true'
assert_contains "$prov_txt" 'RC_HUGEPAGES=auto' 'runtime.env writes RC_HUGEPAGES=auto when --hugepages-gib is set'
assert_contains "$prov_txt" 'systemctl restart "$HOST_TUNE_UNIT"' 'reprovisioning restarts host-tune unit to apply changes'
assert_contains "$prov_txt" 'systemctl restart "$CONTAINERD_UNIT"' 'reprovisioning restarts containerd unit to apply config and limits'
assert_contains "$prov_txt" 'LimitMEMLOCK=infinity' 'containerd service sets LimitMEMLOCK=infinity'
assert_contains "$prov_txt" 'IOSchedulingClass=best-effort' 'containerd service sets IOSchedulingClass=best-effort'
assert_contains "$prov_txt" 'IOSchedulingPriority=0' 'containerd service sets IOSchedulingPriority=0'
assert_contains "$unit_txt" 'LimitMEMLOCK=infinity' 'runtime service sets LimitMEMLOCK=infinity'
assert_contains "$unit_txt" 'IOSchedulingClass=best-effort' 'runtime service sets IOSchedulingClass=best-effort'
assert_contains "$unit_txt" 'IOSchedulingPriority=0' 'runtime service sets IOSchedulingPriority=0'

# Verify uninstall removes all added tuning files and unit.
uninstall_fn=$(extract_fn uninstall)
assert_contains "$uninstall_fn" 'rm -rf "$RC_PREVIOUS_DIR"' 'uninstall removes the state of an unfinished update'
assert_contains "$uninstall_fn" '$HOST_TUNE_UNIT' 'uninstall removes runner-center-host-tune.service'
assert_contains "$uninstall_fn" '$SYSCTL_CONF' 'uninstall removes /etc/sysctl.d/99-runner-center.conf'
assert_contains "$uninstall_fn" '$SYSCTL_TUNING_CONF' 'uninstall removes /etc/sysctl.d/99-runner-center-tuning.conf'
assert_contains "$uninstall_fn" '$MODULES_CONF' 'uninstall removes /etc/modules-load.d/runner-center.conf'
assert_contains "$uninstall_fn" '$UDEV_STORAGE_RULES' 'uninstall removes /etc/udev/rules.d/60-runner-center-storage.rules'
assert_contains "$uninstall_fn" '$HOST_TUNE_SCRIPT' 'uninstall removes host-tune.sh'

# ADR 0002: pool_table must never include skip_block_zeroing.
pool_table_line=$(grep -E "printf '0 %s thin-pool" "$PROVISIONER")
assert_not_contains "$pool_table_line" 'skip_block_zeroing' 'ADR 0002: pool_table never sets skip_block_zeroing'

# 10. --update, run end to end against a sandboxed host.
#
# The script's absolute paths move under a sandbox and every host tool is a stub that logs its
# call. A fake runtime reports its version, renders a policy naming it, and fails preflight when
# BROKEN is in its body, so the test reads which release ended up installed.
UP="$TMP_ROOT/update"
UP_LIB="$UP/usr/local/lib/runner-center"
UP_UNIT="$UP/etc/systemd/system/runner-center-runtime.service"
UP_CNI="$UP/etc/runner-center/cni/net.d/10-runner-center.conflist"
UP_POLICY="$UP/etc/runner-center/nftables.rc.conf"
UP_BIN="$UP/bin"

fake_runtime() { # path version [BROKEN|HANGS|VERBOSE]
  cat > "$1" <<RUNTIME
#!/usr/bin/env bash
# ${3:-healthy}
case "\$1" in
  version) echo "runner-center-runtime $2" ;;
  render-cni) echo "cni $2 cache=\${RC_CACHE_SERVICE_URL-} egress=\${RC_EGRESS_ALLOW-}" ;;
  render-nftables) echo "policy $2" ;;
  preflight)
    ! grep -q '^# HANGS' "\$0" || exec sleep 600
    # More than a pipe holds.
    ! grep -q '^# VERBOSE' "\$0" || { head -c 1048576 /dev/zero | tr '\\0' x; exit 1; }
    ! grep -q '^# BROKEN' "\$0" ;;
esac
RUNTIME
  chmod +x "$1"
}

reset_update_host() {
  rm -rf "$UP"
  mkdir -p "$UP_LIB" "$(dirname "$UP_UNIT")" "$(dirname "$UP_CNI")" "$UP_BIN"
  fake_runtime "$UP_LIB/runner-center-runtime" 1.0.0
  echo 'unit 1.0.0' > "$UP_UNIT"
  echo 'cni 1.0.0' > "$UP_CNI"
  echo 'policy 1.0.0' > "$UP_POLICY"
  echo 'RC_EGRESS_ALLOW=10.0.250.2/32' > "$UP/etc/runner-center/runtime.env"
  echo 'unit 2.0.0' > "$UP/new.service"
  sed -e "s#'/usr/local/lib/runner-center'#'$UP_LIB'#" \
    -e "s#'/etc/runner-center'#'$UP/etc/runner-center'#" \
    -e "s#/etc/systemd/system/#$UP/etc/systemd/system/#g" \
    -e "s#'/run/runner-center-provision.lock'#'$UP/lock'#" \
    -e "s#'/run/runner-center-update.log'#'$UP/update.log'#" \
    -e 's#timeout -k 5 15 #timeout -k 5 1 #' \
    -e 's#^  *sleep [0-9]*$#:#' "$PROVISIONER" > "$UP/provision.sh"
  cp "$STUB_BIN/uname" "$UP_BIN/uname"
  printf '#!/usr/bin/env bash\n[ "${1:-}" = -u ] && [ "$#" -eq 1 ] && echo 0 || echo 1000\n' > "$UP_BIN/id"
  # install -o root needs root; drop the ownership and keep the rest.
  cat > "$UP_BIN/install" <<'STUB'
#!/usr/bin/env bash
args=()
while [ "$#" -gt 0 ]; do
  case "$1" in -o|-g) shift 2 ;; *) args+=("$1"); shift ;; esac
done
# The disk refuses the rollback's copy of the policy.
[ "$RESTORE_FAILS" = 0 ] || case "${args[*]}" in *previous/nftables.rc.conf*) echo 'install: no space' >&2; exit 1 ;; esac
exec /usr/bin/install "${args[@]}"
STUB
  # The Agent's state lives in a file, so a stop or start is visible to the next question.
  cat > "$UP_BIN/systemctl" <<'STUB'
#!/usr/bin/env bash
echo "systemctl $*" >> "$UP_LOG"
case "$*" in
  'show -p Environment --value'*) [ "$SHOW_FAILS" = 0 ] || exit 1; echo 'RC_CACHE_SERVICE_URL=http://10.0.250.2:8721' ;;
  'show -p EnvironmentFiles --value'*)
    echo "$UP_ROOT/etc/runner-center/runtime.env (ignore_errors=yes)"
    echo "$UP_ROOT/etc/runner-center/nft.env (ignore_errors=no)" ;;
  'is-active --quiet runner-center-runtime.service') [ "$(cat "$UP_ROOT/runtime-state")" = active ] ;;
  'show -p ActiveState --value runner-center-runtime.service')
    [ "$STATE_FAILS" = 0 ] || exit 1; cat "$UP_ROOT/runtime-state" ;;
  'stop runner-center-runtime.service')
    stops=$(cat "$UP_ROOT/stops" 2>/dev/null || echo 0); echo $((stops + 1)) > "$UP_ROOT/stops"
    [ "$stops" != "$STOP_FAILS_AFTER" ] || exit 1
    echo inactive > "$UP_ROOT/runtime-state" ;;
  'start runner-center-runtime.service' | 'restart runner-center-runtime.service')
    echo active > "$UP_ROOT/runtime-state" ;;
  '--user show -p LoadState'*) [ "$BUS_FAILS" = 0 ] || exit 1; echo loaded ;;
  '--user show -p ActiveState'*) cat "$UP_ROOT/agent-state" ;;
  '--user stop'*) rm -f "$UP_ROOT/new.service"; echo inactive > "$UP_ROOT/agent-state" ;;
  '--user start'*) [ "$AGENT_START_FAILS" = 1 ] || echo active > "$UP_ROOT/agent-state" ;;
esac
STUB
  # Stands in for systemd's own resolution: Environment first, then each file in order.
  cat > "$UP_BIN/systemd-run" <<'STUB'
#!/usr/bin/env bash
set -a
while [ "$1" != env ]; do
  case "$1" in
    Environment=*) eval "${1#Environment=}" ;;
    EnvironmentFile=*) file=${1#EnvironmentFile=}; . "${file#-}" ;;
  esac
  shift
done
/usr/bin/env | tr '\n' '\0'
STUB
  printf '#!/usr/bin/env bash\n[ "$LOCKED" = 0 ]\n' > "$UP_BIN/flock"
  printf '#!/usr/bin/env bash\n:\n' > "$UP_BIN/sync"
  echo 'RC_NFT_BINARY=nft-pinned' > "$UP/etc/runner-center/nft.env"
  echo active > "$UP/runtime-state"
  echo inactive > "$UP/agent-state"
  # macOS has no timeout. An alarm survives exec and ends the command the same way.
  cat > "$UP_BIN/timeout" <<'STUB'
#!/usr/bin/env bash
[ ! -x /usr/bin/timeout ] || exec /usr/bin/timeout "$@"
shift 2
exec perl -e 'alarm shift; exec @ARGV' "$@"
STUB
  # macOS tail knows no --pid. Copying the log once the script ends is enough there.
  cat > "$UP_BIN/tail" <<'STUB'
#!/usr/bin/env bash
! /usr/bin/tail --version >/dev/null 2>&1 || exec /usr/bin/tail "$@"
for arg in "$@"; do case "$arg" in --pid=*) pid=${arg#--pid=} ;; esac; done
while kill -0 "$pid" 2>/dev/null; do /bin/sleep 0.1; done
exec cat "$arg"
STUB
  cat > "$UP_BIN/runuser" <<'STUB'
#!/usr/bin/env bash
while [ "$1" != systemctl ]; do shift; done
exec "$@"
STUB
  cat > "$UP_BIN/nft-pinned" <<'STUB'
#!/usr/bin/env bash
echo "nft-pinned $*" >> "$UP_LOG"
[ "$NFT_REFUSES" = 0 ]
STUB
  cat > "$UP_BIN/pgrep" <<'STUB'
#!/usr/bin/env bash
[ "$PGREP_FAILS" = 0 ] || exit 3
[ "$GUESTS" != 0 ] || exit 1
seq "$GUESTS"
STUB
  chmod +x "$UP_BIN"/*
  : > "$UP/log"
}

# closed: the reader leaves at once. stuck: it keeps the pipe open and reads nothing
# until the update has ended, or for 60 seconds at most.
read_update_output() {
  case "${OUTPUT:-read}" in
    closed) ;;
    stuck) for _ in $(seq 600); do [ ! -e "$UP/ended" ] || break; sleep 0.1; done
      [ -e "$UP/ended" ] || echo 'blocked on its output' > "$UP/blocked" ;;
    *) cat > "$UP/out" ;;
  esac
}

run_update() { # new runtime, then extra flags; reads the stubs' switches
  local binary=$1
  shift
  UP_STATUS=0
  # The stub takes the caller's unit away during the drain.
  echo 'unit 2.0.0' > "$UP/new.service"
  [ "${AGENT_ACTIVE:-0}" = 0 ] || echo active > "$UP/agent-state"
  rm -f "$UP/ended"
  {
    UP_LOG="$UP/log" UP_ROOT="$UP" SHOW_FAILS=${SHOW_FAILS:-0} STATE_FAILS=${STATE_FAILS:-0} STOP_FAILS_AFTER=${STOP_FAILS_AFTER:-never} \
      BUS_FAILS=${BUS_FAILS:-0} AGENT_START_FAILS=${AGENT_START_FAILS:-0} LOCKED=${LOCKED:-0} \
      RESTORE_FAILS=${RESTORE_FAILS:-0} GUESTS=${GUESTS:-0} PGREP_FAILS=${PGREP_FAILS:-0} NFT_REFUSES=${NFT_REFUSES:-0} \
      PATH="$UP_BIN:/usr/bin:/bin" bash "$UP/provision.sh" --update --runtime-binary "$binary" \
      --runtime-unit "$UP/new.service" "$@" 2>&1 || UP_STATUS=$?
    : > "$UP/ended"
    exit "$UP_STATUS"
  } | read_update_output || UP_STATUS=$?
}

installed_release() {
  printf '%s|%s|%s|%s' "$("$UP_LIB/runner-center-runtime" version)" "$(cat "$UP_UNIT")" \
    "$(cut -d ' ' -f 1,2 "$UP_CNI")" "$(cat "$UP_POLICY")"
}
OLD_RELEASE='runner-center-runtime 1.0.0|unit 1.0.0|cni 1.0.0|policy 1.0.0'
NEW_RELEASE='runner-center-runtime 2.0.0|unit 2.0.0|cni 2.0.0|policy 2.0.0'

reset_update_host
fake_runtime "$UP/new" 2.0.0
AGENT_ACTIVE=1 GUESTS=1 run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS" 0 '--update succeeds with a drained Agent and idle warm VMs'
assert_eq "$(installed_release)" "$NEW_RELEASE" '--update installs the binary, unit, CNI config and policy together'
assert_eq "$(cat "$UP_CNI")" 'cni 2.0.0 cache=http://10.0.250.2:8721 egress=10.0.250.2/32' \
  '--update renders with the drop-ins and runtime.env the host already has'
assert_contains "$(cat "$UP/log")" 'nft-pinned -c -f' '--update checks the policy with the nft the unit names'
assert_eq "$(grep -E -- '--user (stop|start)|^systemctl (stop|start) ' "$UP/log" | cut -d ' ' -f 2,3 | paste -sd , -)" \
  '--user stop,stop runner-center-runtime.service,start runner-center-runtime.service,--user start' \
  '--update drains the Agent, swaps the runtime, then starts the Agent'
assert_eq "$("$UP_LIB/previous/runner-center-runtime" version)" 'runner-center-runtime 1.0.0' '--update keeps the previous runtime'

reset_update_host
fake_runtime "$UP/new" 2.0.0 BROKEN
AGENT_ACTIVE=1 run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS" 1 '--update fails when the new runtime is not ready'
assert_eq "$(installed_release)" "$OLD_RELEASE" '--update rolls every file back after a failed readiness check'
assert_eq "$(cat "$UP/agent-state")" 'active' '--update starts the Agent after a rollback'

reset_update_host
fake_runtime "$UP/new" 2.0.0 HANGS
AGENT_ACTIVE=1 run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS" 1 '--update fails when the new runtime never answers'
assert_contains "$(cat "$UP/out")" 'did not finish within' '--update says the readiness check got no answer'
assert_eq "$(installed_release)" "$OLD_RELEASE" '--update rolls back a runtime that never answers'
assert_eq "$(cat "$UP/agent-state")" 'active' '--update starts the Agent after a runtime that never answers'

reset_update_host
fake_runtime "$UP/new" 2.0.0
AGENT_ACTIVE=1 OUTPUT=closed run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS" 0 '--update finishes when nobody reads its output'
assert_eq "$(installed_release)" "$NEW_RELEASE" '--update installs the release when nobody reads its output'
assert_eq "$(cat "$UP/agent-state")" 'active' '--update starts the Agent when nobody reads its output'
reset_update_host
fake_runtime "$UP/new" 2.0.0 BROKEN
AGENT_ACTIVE=1 OUTPUT=closed run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS" 1 '--update still fails a broken runtime when nobody reads its output'
assert_eq "$(installed_release)" "$OLD_RELEASE" '--update rolls back when nobody reads its output'
assert_eq "$(cat "$UP/agent-state")" 'active' '--update starts the Agent after an unread rollback'

reset_update_host
fake_runtime "$UP/new" 2.0.0 VERBOSE
AGENT_ACTIVE=1 OUTPUT=stuck run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS" 1 '--update fails a broken runtime when its output is stuck'
assert_eq "$([ ! -e "$UP/blocked" ] || cat "$UP/blocked")" '' '--update does not wait for a stuck reader'
assert_eq "$(installed_release)" "$OLD_RELEASE" '--update rolls back when its output is stuck'
assert_eq "$(cat "$UP/agent-state")" 'active' '--update starts the Agent when its output is stuck'
assert_contains "$(cat "$UP/update.log")" 'The previous runtime is back and ready.' '--update keeps a log nobody has to read'

reset_update_host
fake_runtime "$UP/new" 2.0.0
NFT_REFUSES=1 AGENT_ACTIVE=1 run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS" 1 '--update refuses a policy this host cannot load'
assert_eq "$(installed_release)" "$OLD_RELEASE" '--update changes nothing when the policy check fails'
assert_not_contains "$(cat "$UP/log")" ' stop ' '--update checks the policy before it drains the Worker'
assert_eq "$(ls "$UP_LIB")" 'runner-center-runtime' '--update leaves no staged binary behind'

# Each of these must stop before the Worker changes. label, expected message, then switches.
refuses_untouched() {
  local label=$1 message=$2
  assert_eq "$UP_STATUS" 1 "--update refuses $label"
  assert_contains "$(cat "$UP/out")" "$message" "--update says why it refuses $label"
  assert_eq "$(installed_release)" "$OLD_RELEASE" "--update changes nothing when it refuses $label"
  assert_not_contains "$(cat "$UP/log")" 'systemctl stop' "--update leaves the runtime running when it refuses $label"
}

reset_update_host
fake_runtime "$UP/new" 2.0.0
run_update "$UP/new"
refuses_untouched 'a running runtime with no Worker account' 'no --worker-user names the Agent'
STATE_FAILS=1 run_update "$UP/new"
refuses_untouched 'a runtime state systemd cannot report' 'is not confirmed stopped'
echo activating > "$UP/runtime-state"
run_update "$UP/new"
refuses_untouched 'a starting runtime' 'is not confirmed stopped'
echo active > "$UP/runtime-state"
BUS_FAILS=1 AGENT_ACTIVE=1 run_update "$UP/new" --worker-user worker
refuses_untouched 'an account whose Agent it cannot read' 'has no runner-center-agent.service'
echo inactive > "$UP/agent-state"
GUESTS=1 run_update "$UP/new" --worker-user worker
refuses_untouched 'guests its Agent did not drain' 'Firecracker VMs are running'
PGREP_FAILS=1 run_update "$UP/new" --worker-user worker
refuses_untouched 'a host whose guests it cannot list' 'could not list the running Firecracker VMs'
SHOW_FAILS=1 AGENT_ACTIVE=1 run_update "$UP/new" --worker-user worker
refuses_untouched 'an environment systemd cannot report' 'could not read the environment'
LOCKED=1 AGENT_ACTIVE=1 run_update "$UP/new" --worker-user worker
refuses_untouched 'a second concurrent run' 'another run of this script'
run_update "$UP/new" --hugepages-gib 8
refuses_untouched 'provisioning options' '--update keeps the settings'
run_update "$UP/new" --force-network-reload
refuses_untouched '--force-network-reload' 'takes no --force-network-reload'
run_update "$UP/new" --uninstall
refuses_untouched '--uninstall' 'cannot be combined'

echo inactive > "$UP/runtime-state"
run_update "$UP/new"
assert_contains "$(cat "$UP/log")" 'systemctl start runner-center-runtime.service' \
  '--update accepts a runtime stopped by hand without a Worker account'

reset_update_host
fake_runtime "$UP/new" 2.0.0
AGENT_ACTIVE=1 AGENT_START_FAILS=1 run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS" 1 '--update fails when the Agent does not come back'
assert_contains "$(cat "$UP/out")" 'takes no jobs until it does' '--update says the Worker is offline'

reset_update_host
fake_runtime "$UP/new" 2.0.0 BROKEN
AGENT_ACTIVE=1 RESTORE_FAILS=1 run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS" 1 '--update fails when a rollback cannot finish'
assert_contains "$(cat "$UP/out")" 'the rollback is incomplete' '--update reports an incomplete rollback'
assert_eq "$(cat "$UP/agent-state")" 'inactive' '--update starts no Agent on a mixed install'
assert_not_contains "$(tail -n 2 "$UP/log")" 'start runner-center-runtime' '--update starts no runtime on a mixed install'
reset_update_host
fake_runtime "$UP/new" 2.0.0 BROKEN
AGENT_ACTIVE=1 STOP_FAILS_AFTER=1 run_update "$UP/new" --worker-user worker
assert_eq "$(installed_release)" "$NEW_RELEASE" '--update replaces no file under a runtime that will not stop'
assert_eq "$(cat "$UP/agent-state")" 'inactive' '--update keeps the Agent stopped when the rollback cannot stop the runtime'
run_update "$UP/new"
assert_eq "$UP_STATUS" 1 'the next --update refuses to forget the Agent the last one stopped'
assert_contains "$(cat "$UP/out")" 'pass --worker-user worker' 'the next --update names the account to pass'
fake_runtime "$UP/broken" 3.0.0 BROKEN
run_update "$UP/broken" --worker-user worker
assert_eq "$(installed_release)" "$OLD_RELEASE" 'the next --update still rolls back to the last good release'
assert_eq "$(cat "$UP/agent-state")" 'active' 'the next --update starts the Agent the last one left stopped'
echo inactive > "$UP/agent-state"
fake_runtime "$UP/new" 2.0.0
run_update "$UP/new" --worker-user worker
assert_eq "$UP_STATUS $(cat "$UP/agent-state")" '0 inactive' '--update leaves an Agent the operator stopped alone'

printf '\nSummary: %d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
