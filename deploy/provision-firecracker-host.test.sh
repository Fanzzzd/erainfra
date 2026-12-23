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
    write_host_modules emit_sysctl_if_present write_host_sysctls \
    resolve_block_disks configure_storage_queues write_host_tune_script; do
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

# 4. Helper validation: --hugepages-gib against 80% of MemTotal.
MEMINFO="$TMP_ROOT/meminfo"
# 16 GiB = 16777216 KiB -> 80% = 13421772 KiB (12 GiB fits, 13 GiB exceeds).
printf 'MemTotal:       16777216 kB\nMemFree:        12000000 kB\n' > "$MEMINFO"

if bash -c ". '$HELPERS'; validate_hugepages_gib 12 '$MEMINFO'"; then
  pass 'validate_hugepages_gib accepts 12 GiB on 16 GiB host (<=80%)'
else
  fail_test 'validate_hugepages_gib accepts 12 GiB on 16 GiB host (<=80%)'
fi

err_out=$(bash -c ". '$HELPERS'; validate_hugepages_gib 13 '$MEMINFO'" 2>&1 || true)
assert_contains "$err_out" 'exceeds 80%' 'validate_hugepages_gib rejects 13 GiB on 16 GiB host (>80%)'

for gov in performance schedutil powersave; do
  if bash -c ". '$HELPERS'; validate_cpu_governor '$gov'"; then
    pass "validate_cpu_governor accepts $gov"
  else
    fail_test "validate_cpu_governor accepts $gov"
  fi
done

# 5. Host sysctls & modules generation: full kernel with BBR, low conntrack, hugepages.
PROC_FULL="$TMP_ROOT/proc-full"
mkdir -p "$PROC_FULL/net/core" "$PROC_FULL/net/ipv4" "$PROC_FULL/net/netfilter" \
  "$PROC_FULL/kernel" "$PROC_FULL/vm" "$PROC_FULL/fs/inotify"
for rel in \
  net/core/rmem_max net/core/wmem_max net/core/netdev_max_backlog net/core/somaxconn \
  net/core/default_qdisc net/ipv4/tcp_rmem net/ipv4/tcp_wmem net/ipv4/tcp_max_syn_backlog \
  net/ipv4/tcp_fastopen net/ipv4/tcp_slow_start_after_idle net/ipv4/tcp_tw_reuse \
  net/ipv4/tcp_congestion_control kernel/sched_autogroup_enabled vm/max_map_count \
  vm/vfs_cache_pressure vm/nr_hugepages fs/inotify/max_user_watches \
  fs/inotify/max_user_instances; do
  printf '0\n' > "$PROC_FULL/$rel"
done
printf '65536\n' > "$PROC_FULL/net/netfilter/nf_conntrack_max"

SYSCTL_FULL="$TMP_ROOT/sysctl-full.conf"
MODULES_FULL="$TMP_ROOT/modules-full.conf"
bash -c ". '$HELPERS'; write_host_modules '$MODULES_FULL' 1; write_host_sysctls '$SYSCTL_FULL' 1 8 '$PROC_FULL'"

sysctl_full_txt=$(cat "$SYSCTL_FULL")
modules_full_txt=$(cat "$MODULES_FULL")
assert_contains "$sysctl_full_txt" 'net.ipv4.ip_forward = 1' 'full sysctl keeps ip_forward'
assert_contains "$sysctl_full_txt" 'net.ipv4.conf.all.forwarding = 1' 'full sysctl keeps all.forwarding'
assert_contains "$sysctl_full_txt" 'net.core.rmem_max = 33554432' 'full sysctl sets rmem_max'
assert_contains "$sysctl_full_txt" 'net.core.wmem_max = 33554432' 'full sysctl sets wmem_max'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_rmem = 4096 131072 33554432' 'full sysctl sets tcp_rmem'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_wmem = 4096 65536 33554432' 'full sysctl sets tcp_wmem'
assert_contains "$sysctl_full_txt" 'net.core.netdev_max_backlog = 16384' 'full sysctl sets netdev_max_backlog'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_max_syn_backlog = 8192' 'full sysctl sets tcp_max_syn_backlog'
assert_contains "$sysctl_full_txt" 'net.core.somaxconn = 8192' 'full sysctl sets somaxconn'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_fastopen = 3' 'full sysctl sets tcp_fastopen'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_slow_start_after_idle = 0' 'full sysctl sets tcp_slow_start_after_idle'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_tw_reuse = 1' 'full sysctl sets tcp_tw_reuse'
assert_contains "$sysctl_full_txt" 'kernel.sched_autogroup_enabled = 0' 'full sysctl sets sched_autogroup_enabled'
assert_contains "$sysctl_full_txt" 'vm.max_map_count = 262144' 'full sysctl sets vm.max_map_count'
assert_contains "$sysctl_full_txt" 'fs.inotify.max_user_watches = 655360' 'full sysctl sets max_user_watches'
assert_contains "$sysctl_full_txt" 'fs.inotify.max_user_instances = 1280' 'full sysctl sets max_user_instances'
assert_contains "$sysctl_full_txt" 'vm.vfs_cache_pressure = 50' 'full sysctl sets vfs_cache_pressure'
assert_contains "$sysctl_full_txt" 'net.core.default_qdisc = fq' 'full sysctl sets fq when BBR present'
assert_contains "$sysctl_full_txt" 'net.ipv4.tcp_congestion_control = bbr' 'full sysctl sets bbr when BBR present'
assert_contains "$sysctl_full_txt" 'net.netfilter.nf_conntrack_max = 262144' 'full sysctl raises low nf_conntrack_max'
assert_contains "$sysctl_full_txt" 'vm.nr_hugepages = 4096' 'full sysctl computes 8 GiB -> 4096 2 MiB HugePages'
sysctl_full_active=$(grep -v '^#' "$SYSCTL_FULL")
assert_not_contains "$sysctl_full_active" 'net.ipv6.' 'sysctl does not set IPv6 keys'
assert_contains "$modules_full_txt" 'tcp_bbr' 'modules conf includes tcp_bbr when BBR present'

# 6. Minimal kernel: missing optional keys, no BBR, higher conntrack already set, no hugepages.
PROC_MIN="$TMP_ROOT/proc-min"
mkdir -p "$PROC_MIN/net/netfilter" "$PROC_MIN/vm"
printf '524288\n' > "$PROC_MIN/net/netfilter/nf_conntrack_max"
printf '65530\n' > "$PROC_MIN/vm/max_map_count"

SYSCTL_MIN="$TMP_ROOT/sysctl-min.conf"
MODULES_MIN="$TMP_ROOT/modules-min.conf"
bash -c ". '$HELPERS'; write_host_modules '$MODULES_MIN' 0; write_host_sysctls '$SYSCTL_MIN' 0 '' '$PROC_MIN'"

sysctl_min_txt=$(cat "$SYSCTL_MIN")
modules_min_txt=$(cat "$MODULES_MIN")
assert_contains "$sysctl_min_txt" 'net.ipv4.ip_forward = 1' 'minimal sysctl keeps ip_forward'
assert_contains "$sysctl_min_txt" 'vm.max_map_count = 262144' 'minimal sysctl emits present optional key'
assert_not_contains "$sysctl_min_txt" 'net.core.rmem_max' 'minimal sysctl omits absent optional key'
assert_not_contains "$sysctl_min_txt" 'tcp_congestion_control' 'minimal sysctl omits bbr when unavailable'
assert_not_contains "$sysctl_min_txt" 'nf_conntrack_max' 'minimal sysctl does not lower higher nf_conntrack_max'
assert_not_contains "$sysctl_min_txt" 'vm.nr_hugepages' 'minimal sysctl omits nr_hugepages when flag unset'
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
printf '128\n' > "$SYS_DEV/sdc/queue/read_ahead_kb"
printf '128\n' > "$SYS_DEV/sdc/queue/nr_requests"

ln -s "$SYS_DEV/nvme1n1" "$SYS_BLK/nvme1n1"
ln -s "$SYS_DEV/nvme1n1/nvme1n1p1" "$SYS_BLK/nvme1n1p1"
ln -s "$SYS_DEV/nvme1n1/nvme1n1p2" "$SYS_BLK/nvme1n1p2"
ln -s "$SYS_DEV/sdb" "$SYS_BLK/sdb"
ln -s "$SYS_DEV/sdb/sdb1" "$SYS_BLK/sdb1"
ln -s "$SYS_DEV/sdc" "$SYS_BLK/sdc"

UDEV_NVME="$TMP_ROOT/60-nvme.rules"
bash -c ". '$HELPERS'; configure_storage_queues '$UDEV_NVME' '/dev/nvme1n1p1' '/dev/nvme1n1p2' '$SYS_BLK'"
udev_nvme_txt=$(cat "$UDEV_NVME")
nvme_lines=$(grep -c '^ACTION==' "$UDEV_NVME")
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
assert_contains "$udev_mix_txt" 'KERNEL=="sdb", ATTR{queue/scheduler}="mq-deadline"' 'non-rotational SSD gets mq-deadline'
assert_contains "$udev_mix_txt" 'KERNEL=="sdc", ATTR{queue/rq_affinity}="2"' 'rotational HDD skips forced SSD scheduler'
assert_eq "$(cat "$SYS_DEV/sdb/queue/scheduler")" 'mq-deadline' 'SSD immediate apply wrote mq-deadline'
assert_eq "$(cat "$SYS_DEV/sdc/queue/scheduler")" '[bfq] mq-deadline none' 'HDD scheduler left untouched'

# 8. Generated host-tune.sh (THP madvise/defer+madvise + optional CPU governor).
FAKE_SYS="$TMP_ROOT/fake-sys"
mkdir -p "$FAKE_SYS/kernel/mm/transparent_hugepage" \
  "$FAKE_SYS/devices/system/cpu/cpu0/cpufreq" \
  "$FAKE_SYS/devices/system/cpu/cpu1/cpufreq"
printf '[always] madvise never\n' > "$FAKE_SYS/kernel/mm/transparent_hugepage/enabled"
printf '[always] defer defer+madvise madvise never\n' > "$FAKE_SYS/kernel/mm/transparent_hugepage/defrag"
printf 'powersave performance schedutil\n' > "$FAKE_SYS/devices/system/cpu/cpu0/cpufreq/scaling_available_governors"
printf 'powersave\n' > "$FAKE_SYS/devices/system/cpu/cpu0/cpufreq/scaling_governor"
printf 'powersave performance schedutil\n' > "$FAKE_SYS/devices/system/cpu/cpu1/cpufreq/scaling_available_governors"
printf 'powersave\n' > "$FAKE_SYS/devices/system/cpu/cpu1/cpufreq/scaling_governor"

HOST_TUNE_SH="$TMP_ROOT/host-tune.sh"
bash -c ". '$HELPERS'; write_host_tune_script '$HOST_TUNE_SH' 'performance'"
bash -n "$HOST_TUNE_SH" && pass 'generated host-tune.sh passes bash -n'
bash "$HOST_TUNE_SH" "$FAKE_SYS"
assert_eq "$(cat "$FAKE_SYS/kernel/mm/transparent_hugepage/enabled")" 'madvise' 'host-tune sets THP enabled=madvise'
assert_eq "$(cat "$FAKE_SYS/kernel/mm/transparent_hugepage/defrag")" 'defer+madvise' 'host-tune sets THP defrag=defer+madvise'
assert_eq "$(cat "$FAKE_SYS/devices/system/cpu/cpu0/cpufreq/scaling_governor")" 'performance' 'host-tune sets cpu0 governor'
assert_eq "$(cat "$FAKE_SYS/devices/system/cpu/cpu1/cpufreq/scaling_governor")" 'performance' 'host-tune sets cpu1 governor'

# Verify host-tune.sh succeeds even when cpufreq does not exist.
FAKE_SYS_NOCPUFREQ="$TMP_ROOT/fake-sys-nocpufreq"
mkdir -p "$FAKE_SYS_NOCPUFREQ/kernel/mm/transparent_hugepage"
printf '[always] madvise never\n' > "$FAKE_SYS_NOCPUFREQ/kernel/mm/transparent_hugepage/enabled"
printf 'always [madvise] never\n' > "$FAKE_SYS_NOCPUFREQ/kernel/mm/transparent_hugepage/defrag"
bash "$HOST_TUNE_SH" "$FAKE_SYS_NOCPUFREQ"
assert_eq "$(cat "$FAKE_SYS_NOCPUFREQ/kernel/mm/transparent_hugepage/enabled")" 'madvise' 'host-tune works without cpufreq'

# 9. Static invariants across provisioner and runtime systemd unit.
prov_txt=$(cat "$PROVISIONER")
unit_txt=$(cat "$RUNTIME_UNIT")

assert_contains "$prov_txt" 'discard_blocks = false' 'containerd.toml keeps discard_blocks = false'
assert_contains "$prov_txt" 'async_remove = true' 'containerd.toml enables async_remove = true'
assert_contains "$prov_txt" 'RC_HUGEPAGES=auto' 'runtime.env writes RC_HUGEPAGES=auto when --hugepages-gib is set'
assert_contains "$prov_txt" 'LimitMEMLOCK=infinity' 'containerd service sets LimitMEMLOCK=infinity'
assert_contains "$prov_txt" 'IOSchedulingClass=best-effort' 'containerd service sets IOSchedulingClass=best-effort'
assert_contains "$prov_txt" 'IOSchedulingPriority=0' 'containerd service sets IOSchedulingPriority=0'
assert_contains "$unit_txt" 'LimitMEMLOCK=infinity' 'runtime service sets LimitMEMLOCK=infinity'
assert_contains "$unit_txt" 'IOSchedulingClass=best-effort' 'runtime service sets IOSchedulingClass=best-effort'
assert_contains "$unit_txt" 'IOSchedulingPriority=0' 'runtime service sets IOSchedulingPriority=0'

# Verify uninstall removes all added tuning files and unit.
uninstall_fn=$(extract_fn uninstall)
assert_contains "$uninstall_fn" '$HOST_TUNE_UNIT' 'uninstall removes runner-center-host-tune.service'
assert_contains "$uninstall_fn" '$SYSCTL_CONF' 'uninstall removes /etc/sysctl.d/99-runner-center.conf'
assert_contains "$uninstall_fn" '$MODULES_CONF' 'uninstall removes /etc/modules-load.d/runner-center.conf'
assert_contains "$uninstall_fn" '$UDEV_STORAGE_RULES' 'uninstall removes /etc/udev/rules.d/60-runner-center-storage.rules'
assert_contains "$uninstall_fn" '$HOST_TUNE_SCRIPT' 'uninstall removes host-tune.sh'

# ADR 0002: pool_table must never include skip_block_zeroing.
pool_table_line=$(grep -E "printf '0 %s thin-pool" "$PROVISIONER")
assert_not_contains "$pool_table_line" 'skip_block_zeroing' 'ADR 0002: pool_table never sets skip_block_zeroing'

printf '\nSummary: %d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
