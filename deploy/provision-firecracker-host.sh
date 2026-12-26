#!/usr/bin/env bash
# Provision a Linux host so it can run EraInfra's strong-isolation
# executor: one ephemeral Firecracker microVM per job, on a copy-on-write root,
# behind a verified job network policy.
#
# Everything this installs is namespaced under runner-center: its own CNI plugin
# and configuration directories, its own containerd instance, its own
# device-mapper thin-pool and its own nftables table. A host that already runs
# Docker or Kubernetes keeps every one of those untouched, and --uninstall
# reverses exactly what was added.
#
# The network policy is not written by this script. It is rendered by the same
# runner-center-runtime build that later verifies it, so an installed host can
# never drift from what readiness demands.
#
#   sudo ./provision-firecracker-host.sh \
#     --runtime-binary ./runner-center-runtime \
#     --data-device /dev/nvme1n1 --meta-device /dev/nvme2n1 \
#     --worker-user "$USER"
#
# Later releases replace the runtime alone and keep the host's configuration:
#
#   sudo ./provision-firecracker-host.sh --update \
#     --runtime-binary ./runner-center-runtime --worker-user "$USER"
#
# Rollback:
#
#   sudo ./provision-firecracker-host.sh --uninstall

set -euo pipefail

FIRECRACKER_VERSION='v1.16.1'
FIRECRACKER_SHA256_x86_64='382a02a869e4d6d5cb14c40577f9545e8458021ea8b0b2d3fc10ec14d9c242e6'
FIRECRACKER_SHA256_aarch64='8d0e69f6d6f9a1724551f607f18504052c16c1828ee3d4d7b6e6c73380871e0e'

CNI_VERSION='v1.9.1'
CNI_SHA256_amd64='b98f74a0f8522f0a83867178729c1aa70f2158f90c45a2ca8fa791db1c76b303'
CNI_SHA256_arm64='56171987d3947707c3563db2f4001bccaf50fd63468611b9f3cbecb1375ee7ec'

# tc-redirect-tap publishes no release binaries. Pinning a commit and building it
# through the Go module proxy still gives a verified supply chain: the proxy and
# the public checksum database both attest the source for that exact revision.
TC_REDIRECT_TAP_COMMIT='34bf829e9a5c99df47318c7feeb637576df239fc'

# Firecracker's published guest kernels. The series is a prefix under
# https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/. Since v1.15 Firecracker
# publishes dated builds there instead of one prefix per release. Builds from
# 2026-09-01 on set CONFIG_FUSE_FS and CONFIG_TUN, which the v1.x ones do not (#383).
GUEST_KERNEL_SERIES='20261223-b7cee793f541-0'
GUEST_KERNEL_VERSION='6.1.188'
GUEST_KERNEL_SHA256_x86_64='9cb9fd35172f639bbdf0ccde6274e0a13175efb8278117fc5d1b0db1f039afef'
GUEST_KERNEL_SHA256_aarch64='10fb17188c2e9eaabe5eac159f24edd8314a263b3e2633b40eb7a4cfb76784d9'

RC_LIB_DIR='/usr/local/lib/runner-center'
RC_ETC_DIR='/etc/runner-center'
RC_STATE_DIR='/var/lib/runner-center'
RC_CNI_BIN_DIR='/opt/runner-center/cni/bin'
RC_CNI_CONFIG_DIR="$RC_ETC_DIR/cni/net.d"
RC_RUNTIME_ENV="$RC_ETC_DIR/runtime.env"
RC_GROUP='runner-center'
THIN_POOL='runner-center-thinpool'
CONTAINERD_UNIT='runner-center-containerd.service'
THINPOOL_UNIT='runner-center-thinpool.service'
HOST_TUNE_UNIT='runner-center-host-tune.service'
UDEV_WAIT_UNIT='runner-center-udev-wait.service'
UDEV_WAIT_TIMER='runner-center-udev-wait.timer'
RUNTIME_UNIT='runner-center-runtime.service'
SYSCTL_CONF='/etc/sysctl.d/99-runner-center.conf'
SYSCTL_TUNING_CONF='/etc/sysctl.d/99-runner-center-tuning.conf'
MODULES_CONF='/etc/modules-load.d/runner-center.conf'
UDEV_STORAGE_RULES='/etc/udev/rules.d/60-runner-center-storage.rules'
HOST_TUNE_SCRIPT="$RC_LIB_DIR/host-tune.sh"
UDEV_WAIT_SCRIPT="$RC_LIB_DIR/udev-wait.sh"
CONTAINERD_STATE='/run/runner-center-containerd'
CONTAINERD_ROOT="$RC_STATE_DIR/containerd"
CONTAINERD_SOCKET="$CONTAINERD_STATE/containerd.sock"

# The dual-name read (docs/runbooks/rename-phase-2.md, section 1), the sh copy of
# internal/dualenv: ERAINFRA_<NAME> wins over RC_<NAME>, an empty value counts as
# unset, and the two set to different values stop the script naming both. It
# resolves in place, so every RC_ read below stays as it was. Each copy of this
# function is identical; apps/action-runner-agent/tests/dual-env-sh.test.ts
# compares them and runs one.
dual_env_resolve() {
  eval "_de_new=\${ERAINFRA_${1#RC_}-}"
  eval "_de_old=\${$1-}"
  if [ -n "$_de_new" ] && [ -n "$_de_old" ] && [ "$_de_new" != "$_de_old" ]; then
    printf 'error: ERAINFRA_%s and %s are both set, to different values; remove one, or give both the same value.\n' \
      "${1#RC_}" "$1" >&2
    exit 2
  fi
  if [ -n "$_de_new" ]; then
    eval "$1=\$_de_new"
  fi
}

RUNTIME_BINARY=''
DATA_DEVICE=''
META_DEVICE=''
FILE_POOL_GIB=''
POOL_DIR=''
WORKER_USER=''
EGRESS_MODE=''
EGRESS_ALLOW=''
NAMESERVERS=''
NETWORK_SUBNET=''
MIN_POOL_FREE_MIB=''
# Full hosted software needs about 60 GiB plus job workspace. containerd parses
# GB with RAMInBytes, so 96GB is 96 GiB. This only sizes NEW base snapshots;
# reprovisioning never resizes an existing thin device or its filesystem.
BASE_IMAGE_SIZE='96GB'
HUGEPAGES_GIB=''
CPU_GOVERNOR=''
TRANSPARENT_HUGEPAGES=''
RUNTIME_UNIT_FILE=''
FORCE_NETWORK_RELOAD=0
UNINSTALL=0
UPDATE=0
UPDATE_ARMED=0
AGENT_STOPPED=0
STAGED_RUNTIME=''
AGENT_UNIT='runner-center-agent.service'
RC_PREVIOUS_DIR="$RC_LIB_DIR/previous"
# Present while an update is between its backup and its last readiness check. An
# update that finds it was cut short, so the backup, not the install, is good.
UPDATE_MARKER="$RC_PREVIOUS_DIR/update-in-progress"
# Names the account whose Agent an update stopped and has not started again, so the
# next update still owes it a start.
STOPPED_AGENT_MARKER="$RC_PREVIOUS_DIR/stopped-agent"
HOST_LOCK='/run/runner-center-provision.lock'
UPDATE_LOG='/run/runner-center-update.log'
OUTPUT_DETACHED=0
TMP_DIR=''

# printf for messages. A reader that went away must not change what this script does.
# The subshell takes unwritten text with it; bash 3.2 would leak it into the next $(...).
tell() {
  (printf "$@") || true
}

fail() {
  tell 'error: %s\n' "$1" >&2
  exit 1
}

step() {
  tell '\n==> %s\n' "$1"
}

note() {
  tell '    %s\n' "$1"
}

# Every way out of an update passes here, a signal and set -e included: an armed
# update is undone, and an Action Runner Agent this script stopped starts again.
# A Worker left without its Agent or runtime is a failure whatever came before.
cleanup() {
  local status=$?
  # Neither a signal, a closed output pipe nor a failed message may cut this short.
  trap '' HUP INT TERM PIPE
  set +e
  if [ "$UPDATE_ARMED" -eq 1 ]; then
    UPDATE_ARMED=0
    [ "$status" -ne 0 ] || status=1
    if ! restore_previous_runtime; then
      AGENT_STOPPED=0
    fi
  fi
  if [ "$AGENT_STOPPED" -eq 1 ]; then
    AGENT_STOPPED=0
    if start_worker_agent; then
      rm -f "$STOPPED_AGENT_MARKER"
    else
      tell 'error: %s of %s did not start; this Worker takes no jobs until it does\n' "$AGENT_UNIT" "$WORKER_USER" >&2
      status=1
    fi
  fi
  [ -z "$STAGED_RUNTIME" ] || rm -f "$STAGED_RUNTIME"
  if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
  # The relay needs a moment to show the last lines.
  [ "$OUTPUT_DETACHED" -eq 0 ] || sleep 1
  exit "$status"
}
trap cleanup EXIT

usage() {
  cat <<'USAGE'
Usage:
  provision-firecracker-host.sh --runtime-binary PATH
                                (--data-device DEV --meta-device DEV
                                 | --file-backed-pool GIB [--pool-dir PATH])
                                [--worker-user NAME]
                                [--network-subnet CIDR]
                                [--egress-mode public|audit|allowlist]
                                [--egress-allow CIDR[,CIDR...]]
                                [--nameservers IP[,IP...]]
                                [--min-pool-free-mib N]
                                [--base-image-size SIZE]
                                [--hugepages-gib GIB]
                                [--cpu-governor performance|schedutil|powersave]
                                [--transparent-hugepages always|madvise]
                                [--runtime-unit PATH]
                                [--force-network-reload]
  provision-firecracker-host.sh --update --runtime-binary PATH
                                [--worker-user NAME] [--runtime-unit PATH]
  provision-firecracker-host.sh --uninstall

  --update             Replace the runtime, its unit and its network policy on a
                       provisioned host, and keep every other setting. It stops
                       the Action Runner Agent of --worker-user first, which
                       waits for running jobs, and starts it again at the end.
                       Without --worker-user the runtime must already be
                       stopped. A runtime that fails readiness is rolled back.
  --runtime-binary     runner-center-runtime for this host's architecture,
                       already verified against its published .sha256 sidecar.
  --data-device        Dedicated block device for thin-pool data.
  --meta-device        Dedicated block device for thin-pool metadata. 1 GiB
                       is ample. Reuse the original pair for an existing pool.
                       A new pair must be entirely zero-filled; setup checks
                       both devices in full and never erases existing contents.
  --file-backed-pool   Evaluation only: back the thin-pool with sparse files
                       instead of dedicated devices. Never use this in
                       production; a full backing filesystem then fails every
                       running job at once.
  --pool-dir           Directory holding those sparse files. Defaults to
                       /var/lib/runner-center. Point it at a roomy data
                       filesystem when the root filesystem is nearly full.
  --worker-user        Unprivileged account running the EraInfra Worker.
                       It is added to the runner-center group so it can reach
                       the runtime socket. Log out and back in afterwards.
  --hugepages-gib      Reserve GIB GiB of static 2 MiB HugePages (at most 80%
                       of host MemTotal) and write RC_HUGEPAGES=auto to
                       runtime.env.
  --transparent-hugepages
                       Set the host's transparent huge page mode. 'always' lets
                       guest memory use 2 MiB pages; it applies to every other
                       process on the host too. Unset leaves the host's mode.
  --cpu-governor       Optional CPU frequency governor to apply via
                       runner-center-host-tune.service when cpufreq exists
                       (performance, schedutil, or powersave).
  --force-network-reload
                       Provision even though Firecracker VMs are running.
                       Reloading the job network policy empties every running
                       guest's per-guest nftables sets, and restarting the
                       runtime ends every guest, so by default the script
                       refuses and says how to drain the Worker first.
USAGE
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --runtime-binary) [ "$#" -ge 2 ] || fail "$1 requires a value"; RUNTIME_BINARY=$2; shift 2 ;;
    --data-device) [ "$#" -ge 2 ] || fail "$1 requires a value"; DATA_DEVICE=$2; shift 2 ;;
    --meta-device) [ "$#" -ge 2 ] || fail "$1 requires a value"; META_DEVICE=$2; shift 2 ;;
    --file-backed-pool) [ "$#" -ge 2 ] || fail "$1 requires a value"; FILE_POOL_GIB=$2; shift 2 ;;
    --pool-dir) [ "$#" -ge 2 ] || fail "$1 requires a value"; POOL_DIR=$2; shift 2 ;;
    --worker-user) [ "$#" -ge 2 ] || fail "$1 requires a value"; WORKER_USER=$2; shift 2 ;;
    --network-subnet) [ "$#" -ge 2 ] || fail "$1 requires a value"; NETWORK_SUBNET=$2; shift 2 ;;
    --egress-mode) [ "$#" -ge 2 ] || fail "$1 requires a value"; EGRESS_MODE=$2; shift 2 ;;
    --egress-allow) [ "$#" -ge 2 ] || fail "$1 requires a value"; EGRESS_ALLOW=$2; shift 2 ;;
    --nameservers) [ "$#" -ge 2 ] || fail "$1 requires a value"; NAMESERVERS=$2; shift 2 ;;
    --min-pool-free-mib) [ "$#" -ge 2 ] || fail "$1 requires a value"; MIN_POOL_FREE_MIB=$2; shift 2 ;;
    --base-image-size) [ "$#" -ge 2 ] || fail "$1 requires a value"; BASE_IMAGE_SIZE=$2; shift 2 ;;
    --hugepages-gib) [ "$#" -ge 2 ] || fail "$1 requires a value"; HUGEPAGES_GIB=$2; shift 2 ;;
    --cpu-governor) [ "$#" -ge 2 ] || fail "$1 requires a value"; CPU_GOVERNOR=$2; shift 2 ;;
    --transparent-hugepages)
      [ "$#" -ge 2 ] || fail "$1 requires a value"
      case "$2" in always|madvise) ;; *) fail "$1 must be always or madvise (got: $2)" ;; esac
      TRANSPARENT_HUGEPAGES=$2; shift 2 ;;
    --runtime-unit) [ "$#" -ge 2 ] || fail "$1 requires a value"; RUNTIME_UNIT_FILE=$2; shift 2 ;;
    --force-network-reload) FORCE_NETWORK_RELOAD=1; shift ;;
    --uninstall) UNINSTALL=1; shift ;;
    --update) UPDATE=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; fail "unknown option: $1" ;;
  esac
done

[ "$(id -u)" -eq 0 ] || fail 'this provisioner must run as root'

case "$(uname -m)" in
  x86_64|amd64) HOST_ARCH='x86_64'; CNI_ARCH='amd64' ;;
  aarch64|arm64) HOST_ARCH='aarch64'; CNI_ARCH='arm64' ;;
  *) fail "unsupported architecture: $(uname -m)" ;;
esac

sha256_of() {
  sha256sum "$1" | cut -d ' ' -f 1
}

has_sysfs_token() {
  local file=$1 token=$2 padded
  [ -r "$file" ] || return 1
  padded=" $(tr '\t\r\n' '   ' < "$file" | tr -d '[]') "
  case "$padded" in
    *" $token "*) return 0 ;;
    *) return 1 ;;
  esac
}

validate_hugepages_gib() {
  local gib=$1 meminfo_path=${2:-/proc/meminfo} sys_root=${3:-/sys}
  local mem_total_kib max_kib requested_kib hp2m_path
  [ -n "$gib" ] || return 0
  case "$gib" in
    ''|0*|*[!0-9]*) fail '--hugepages-gib takes a positive whole number of GiB' ;;
  esac
  [ -r "$meminfo_path" ] || fail "cannot read $meminfo_path to validate --hugepages-gib"
  mem_total_kib=$(awk '/^MemTotal:/ { print $2; exit }' "$meminfo_path")
  case "$mem_total_kib" in
    ''|*[!0-9]*) fail "could not parse MemTotal from $meminfo_path" ;;
  esac
  [ "$mem_total_kib" -gt 0 ] || fail "invalid MemTotal in $meminfo_path"
  requested_kib=$((gib * 1024 * 1024))
  max_kib=$((mem_total_kib * 80 / 100))
  if [ "$requested_kib" -gt "$max_kib" ]; then
    fail "$(
      printf '%s GiB exceeds 80%% of host MemTotal (%d GiB total, %d GiB max for --hugepages-gib)' \
        "$gib" "$((mem_total_kib / 1024 / 1024))" "$((max_kib / 1024 / 1024))"
    )"
  fi
  hp2m_path="$sys_root/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages"
  if [ ! -e "$hp2m_path" ]; then
    fail "$hp2m_path is unavailable on this kernel; cannot configure --hugepages-gib"
  fi
}

validate_cpu_governor() {
  local mode=$1
  [ -n "$mode" ] || return 0
  case "$mode" in
    performance|schedutil|powersave) ;;
    *) fail "--cpu-governor must be performance, schedutil, or powersave (got: $mode)" ;;
  esac
}

write_host_modules() {
  local conf_path=$1 has_bbr=${2:-0} has_fq=${3:-0}
  {
    printf 'dm_thin_pool\n'
    printf 'tun\n'
    printf 'veth\n'
    printf 'nf_tables\n'
    if [ "$has_bbr" -eq 1 ]; then
      printf 'tcp_bbr\n'
    fi
    if [ "$has_fq" -eq 1 ]; then
      printf 'sch_fq\n'
    fi
  } > "$conf_path"
}

emit_sysctl_if_present() {
  local key=$1 value=$2 proc_sys=${3:-/proc/sys}
  local rel_path
  rel_path=$(printf '%s' "$key" | tr '.' '/')
  if [ -e "$proc_sys/$rel_path" ]; then
    printf '%s = %s\n' "$key" "$value"
  fi
}

# A limit is a floor: a host that already allows more keeps its own value, written
# out so a rerun and a reboot keep it too. Each number of a triple such as
# tcp_rmem is its own floor.
raise_sysctl_if_present() {
  local key=$1 value=$2 proc_sys=${3:-/proc/sys}
  local path i
  local -a wanted current
  path="$proc_sys/$(printf '%s' "$key" | tr '.' '/')"
  [ -r "$path" ] || return 0
  read -r -a wanted <<< "$value"
  read -r -a current <<< "$(tr -s '[:space:]' ' ' < "$path")"
  for i in "${!wanted[@]}"; do
    case "${current[$i]:-}" in
      ''|*[!0-9]*) ;;
      *) [ "${current[$i]}" -le "${wanted[$i]}" ] || wanted[i]=${current[$i]} ;;
    esac
  done
  printf '%s = %s\n' "$key" "${wanted[*]}"
}

write_host_forwarding_sysctls() {
  local conf_path=$1
  cat > "$conf_path" <<'SYSCTL'
# Guests reach the internet through the host, so forwarding is required. Every
# private and host-bound destination is denied by the runner-center nftables
# table, not by leaving forwarding off.
#
# IPv6 is deliberately left as the host has it. The runtime turns it off on the
# host side of each guest link as the guest boots (net.ipv6.conf.<veth>), and
# the table drops IPv6 arriving on those links. Setting it here for "all" or
# "default" would take IPv6 from the host and from every Docker container.
net.ipv4.ip_forward = 1
net.ipv4.conf.all.forwarding = 1
SYSCTL
}

write_host_tuning_sysctls() {
  local conf_path=$1 has_bbr=${2:-0} has_fq=${3:-0} proc_sys=${4:-/proc/sys}
  {
    printf '# Optional EraInfra host performance sysctls. Generated by\n'
    printf '# provision-firecracker-host.sh and removed by --uninstall.\n'
    raise_sysctl_if_present 'net.core.rmem_max' '33554432' "$proc_sys"
    raise_sysctl_if_present 'net.core.wmem_max' '33554432' "$proc_sys"
    raise_sysctl_if_present 'net.ipv4.tcp_rmem' '4096 131072 33554432' "$proc_sys"
    raise_sysctl_if_present 'net.ipv4.tcp_wmem' '4096 65536 33554432' "$proc_sys"
    raise_sysctl_if_present 'net.core.netdev_max_backlog' '16384' "$proc_sys"
    raise_sysctl_if_present 'net.ipv4.tcp_max_syn_backlog' '8192' "$proc_sys"
    raise_sysctl_if_present 'net.core.somaxconn' '8192' "$proc_sys"
    emit_sysctl_if_present 'net.ipv4.tcp_fastopen' '3' "$proc_sys"
    emit_sysctl_if_present 'net.ipv4.tcp_slow_start_after_idle' '0' "$proc_sys"
    emit_sysctl_if_present 'net.ipv4.tcp_tw_reuse' '1' "$proc_sys"
    emit_sysctl_if_present 'kernel.sched_autogroup_enabled' '0' "$proc_sys"
    raise_sysctl_if_present 'vm.max_map_count' '262144' "$proc_sys"
    raise_sysctl_if_present 'fs.inotify.max_user_watches' '655360' "$proc_sys"
    raise_sysctl_if_present 'fs.inotify.max_user_instances' '1280' "$proc_sys"
    emit_sysctl_if_present 'vm.vfs_cache_pressure' '50' "$proc_sys"
    if [ "$has_bbr" -eq 1 ] && [ "$has_fq" -eq 1 ]; then
      emit_sysctl_if_present 'net.core.default_qdisc' 'fq' "$proc_sys"
    fi
    if [ "$has_bbr" -eq 1 ]; then
      emit_sysctl_if_present 'net.ipv4.tcp_congestion_control' 'bbr' "$proc_sys"
    fi
    raise_sysctl_if_present 'net.netfilter.nf_conntrack_max' '262144' "$proc_sys"
  } > "$conf_path"
}

apply_optional_sysctls() {
  local conf_path=$1 sysctl_bin=${2:-sysctl}
  local tmp_path line key value
  tmp_path="${conf_path}.tmp.$$"
  : > "$tmp_path"
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in
      ''|'#'*)
        printf '%s\n' "$line" >> "$tmp_path"
        continue
        ;;
    esac
    key=$(printf '%s' "${line%%=*}" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
    value=$(printf '%s' "${line#*=}" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
    if [ -z "$key" ]; then
      continue
    fi
    if "$sysctl_bin" -w "$key=$value" >/dev/null 2>&1; then
      printf '%s = %s\n' "$key" "$value" >> "$tmp_path"
    else
      note "warning: kernel rejected optional sysctl $key = $value; omitting from $conf_path"
    fi
  done < "$conf_path"
  mv "$tmp_path" "$conf_path"
  chmod 0644 "$conf_path"
}

resolve_block_disks() {
  local name=$1 sys_block=${2:-/sys/class/block} depth=${3:-0}
  local entry canonical parent_dir slave slave_name has_slaves=0
  [ "$depth" -lt 8 ] || return 0
  entry="$sys_block/$name"
  [ -e "$entry" ] || return 0
  if [ -e "$entry/partition" ]; then
    canonical=$(readlink -f "$entry" 2>/dev/null || printf '%s' "$entry")
    parent_dir=$(dirname "$canonical")
    if [ -d "$parent_dir/queue" ]; then
      printf '%s\n' "$(basename "$parent_dir")"
    fi
    return 0
  fi
  if [ -d "$entry/slaves" ]; then
    for slave in "$entry"/slaves/*; do
      [ -e "$slave" ] || continue
      has_slaves=1
      slave_name=$(basename "$slave")
      resolve_block_disks "$slave_name" "$sys_block" "$((depth + 1))"
    done
    if [ "$has_slaves" -eq 1 ]; then
      return 0
    fi
  fi
  if [ -d "$entry/queue" ]; then
    printf '%s\n' "$name"
  fi
}

# Raises a queue attribute to our value now, and prints a udev rule that does so on
# every later event. Both leave a higher value alone. Prints nothing when the device
# refuses the value. The pattern matches each number below ours: udev has no "less than".
queue_floor_rule() { # disk, queue directory, attribute, our value, pattern
  local file="$2/$3" current
  [ -w "$file" ] || return 0
  current=$(tr -d '[:space:]' < "$file" 2>/dev/null) || return 0
  case "$current" in ''|*[!0-9]*) return 0 ;; esac
  if [ "$current" -lt "$4" ]; then
    printf '%s\n' "$4" 2>/dev/null > "$file" || return 0
  fi
  printf 'ACTION=="add|change", KERNEL=="%s", ATTR{queue/%s}=="%s", ATTR{queue/%s}="%s"\n' \
    "$1" "$3" "$5" "$3" "$4"
}

# Switches a queue's scheduler, which resets its depth. Succeeds only when the depth is
# no lower than before; otherwise the previous scheduler and depth come back.
switch_scheduler() { # queue directory, scheduler
  local dir=$1 previous depth after
  previous=$(sed -n 's/.*\[\(.*\)\].*/\1/p' "$dir/scheduler")
  [ "$previous" != "$2" ] || return 0
  depth=$(cat "$dir/nr_requests" 2>/dev/null) || depth=0
  printf '%s\n' "$2" 2>/dev/null > "$dir/scheduler" || return 1
  after=$(cat "$dir/nr_requests" 2>/dev/null) || after=0
  [ "$after" -lt "$depth" ] || return 0
  ! printf '%s\n' "$depth" 2>/dev/null > "$dir/nr_requests" || return 0
  note "kept scheduler $previous on $dir: $2 cannot hold its queue depth of $depth"
  printf '%s\n' "$previous" > "$dir/scheduler"
  printf '%s\n' "$depth" > "$dir/nr_requests"
  return 1
}

configure_storage_queues() {
  local rules_path=$1 data_dev=$2 meta_dev=$3 sys_block=${4:-/sys/class/block}
  local dev real_dev dev_name disk queue_dir sched rule rotational
  local below_1024='?|??|???|10[01]?|102[0-3]'
  local disks=''
  for dev in "$data_dev" "$meta_dev"; do
    [ -n "$dev" ] || continue
    real_dev=$(readlink -f "$dev" 2>/dev/null || printf '%s' "$dev")
    dev_name=$(basename "$real_dev")
    disks=$(printf '%s\n%s\n' "$disks" "$(resolve_block_disks "$dev_name" "$sys_block")")
  done
  disks=$(printf '%s\n' "$disks" | awk 'NF && !seen[$0]++')
  [ -n "$disks" ] || return 0

  {
    printf '# Generated by provision-firecracker-host.sh. Removed by --uninstall.\n'
    printf '# Block queue tuning for dedicated EraInfra thin-pool devices.\n'
    while IFS= read -r disk; do
      [ -n "$disk" ] || continue
      case "$disk" in
        *[!a-zA-Z0-9_-]*) continue ;;
      esac
      queue_dir="$sys_block/$disk/queue"
      [ -d "$queue_dir" ] || continue
      rule=''
      sched=''
      case "$disk" in
        nvme*) sched='none' ;;
        *)
          if [ -r "$queue_dir/rotational" ]; then
            rotational=$(tr -d '[:space:]' < "$queue_dir/rotational")
            [ "$rotational" = '0' ] && sched='mq-deadline'
          fi
          ;;
      esac
      # Only as the device appears, and only below our queue depth: the switch resets
      # the depth, and the rule after it can restore ours but no higher one. udev reads
      # an attribute once per event, so both rules must ask the same question.
      if [ -n "$sched" ] && has_sysfs_token "$queue_dir/scheduler" "$sched" &&
         switch_scheduler "$queue_dir" "$sched" >&2; then
        printf 'ACTION=="add", KERNEL=="%s", ATTR{queue/nr_requests}=="%s", ATTR{queue/scheduler}="%s"\n' \
          "$disk" "$below_1024" "$sched"
      fi
      if [ -w "$queue_dir/rq_affinity" ]; then
        printf '2\n' > "$queue_dir/rq_affinity" 2>/dev/null || true
        rule="$rule, ATTR{queue/rq_affinity}=\"2\""
      fi
      if [ -w "$queue_dir/add_random" ]; then
        printf '0\n' > "$queue_dir/add_random" 2>/dev/null || true
        rule="$rule, ATTR{queue/add_random}=\"0\""
      fi
      if [ -n "$rule" ]; then
        printf 'ACTION=="add|change", KERNEL=="%s"%s\n' "$disk" "$rule"
      fi
      queue_floor_rule "$disk" "$queue_dir" read_ahead_kb 256 '?|??|1??|2[0-4]?|25[0-5]'
      queue_floor_rule "$disk" "$queue_dir" nr_requests 1024 "$below_1024"
    done <<< "$disks"
  } > "$rules_path"
  chmod 0644 "$rules_path"
}

write_host_tune_script() {
  local script_path=$1 cpu_governor=${2:-} hugepages_gib=${3:-} transparent_hugepages=${4:-}
  local hugepages_2m_pages=''
  if [ -n "$hugepages_gib" ]; then
    hugepages_2m_pages=$((hugepages_gib * 512))
  fi
  cat > "$script_path" <<HOSTTUNE
#!/usr/bin/env bash
# Apply boot-persistent EraInfra host memory and CPU frequency defaults.
# Generated by provision-firecracker-host.sh; removed by --uninstall.
set -euo pipefail

SYS_ROOT=\${1:-/sys}
CPU_GOVERNOR='$cpu_governor'
HUGEPAGES_2M_PAGES='$hugepages_2m_pages'
TRANSPARENT_HUGEPAGES='$transparent_hugepages'

has_token() {
  local file=\$1 token=\$2 padded
  [ -r "\$file" ] || return 1
  padded=" \$(tr '\\t\\r\\n' '   ' < "\$file" | tr -d '[]') "
  case "\$padded" in
    *" \$token "*) return 0 ;;
    *) return 1 ;;
  esac
}

# Firecracker never asks for huge pages with madvise(2), so 'madvise' mode gives
# guest memory 4 KiB pages. Leave a host's mode alone unless the operator chose one.
thp_enabled="\$SYS_ROOT/kernel/mm/transparent_hugepage/enabled"
if [ -n "\$TRANSPARENT_HUGEPAGES" ] && [ -w "\$thp_enabled" ]; then
  printf '%s\\n' "\$TRANSPARENT_HUGEPAGES" > "\$thp_enabled"
fi

# Target the explicit 2 MiB pool so hosts with default_hugepagesz=1G still
# reserve 2 MiB pages rather than 512x the requested memory.
if [ -n "\$HUGEPAGES_2M_PAGES" ]; then
  hp2m="\$SYS_ROOT/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages"
  if [ -w "\$hp2m" ]; then
    printf '%s\\n' "\$HUGEPAGES_2M_PAGES" > "\$hp2m" 2>/dev/null || true
  fi
fi

if [ -n "\$CPU_GOVERNOR" ]; then
  for gov_file in "\$SYS_ROOT"/devices/system/cpu/cpu*/cpufreq/scaling_governor; do
    [ -w "\$gov_file" ] || continue
    avail_file="\$(dirname "\$gov_file")/scaling_available_governors"
    if [ -r "\$avail_file" ] && ! has_token "\$avail_file" "\$CPU_GOVERNOR"; then
      continue
    fi
    printf '%s\\n' "\$CPU_GOVERNOR" > "\$gov_file" 2>/dev/null || true
  done
fi
HOSTTUNE
  chmod 0755 "$script_path"
}

download_verified() {
  url=$1
  destination=$2
  expected=$3
  curl -fsSL "$url" -o "$destination" || fail "could not download $url"
  actual=$(sha256_of "$destination")
  [ "$actual" = "$expected" ] ||
    fail "checksum mismatch for $url: expected $expected but got $actual"
}

# Loading nftables.rc.conf starts with `delete table`, which empties every
# per-guest set. A guest that is still running loses its link binding, so its
# link accepts IPv6 and borrowed source addresses again, and its Profile egress
# membership, so an allowlist guest is no longer restricted. The runtime puts
# them back within seconds, but this script then restarts the runtime, which
# ends every guest anyway. So it refuses while any Firecracker VM runs, before
# it changes anything, and says how to drain the Worker first.
refuse_reload_under_running_guests() {
  # pgrep exits 1 when nothing matches. Any other failure is not an answer.
  local running status=0
  running=$(pgrep -x firecracker) || status=$?
  [ "$status" -le 1 ] || fail 'could not list the running Firecracker VMs with pgrep'
  running=$(printf '%s' "$running" | grep -c . || true)
  [ "$running" -gt 0 ] || return 0
  if [ "$FORCE_NETWORK_RELOAD" -eq 1 ]; then
    note "--force-network-reload: provisioning with $running Firecracker VMs running."
    note 'Their jobs end when the runtime restarts.'
    return 0
  fi
  fail "$running Firecracker VMs are running on this host.
Provisioning reloads the job network policy, which strips their per-guest
nftables sets, and restarts runner-center-runtime, which ends them. Drain the
Worker first:
  1. Wait until the dashboard's Attempts page shows nothing running on this
     Worker. For a Profile's only Worker, follow
     docs/runbooks/take-the-only-worker-away.md.
  2. sudo systemctl stop $RUNTIME_UNIT
     This ends the idle warm VMs the runtime keeps ready.
  3. pgrep -x firecracker
     It must print nothing.
Then rerun this script. --force-network-reload provisions anyway and ends every
running job."
}

# One provisioning, update or uninstall at a time: they share the staged binary,
# the backup and the units. The kernel drops the lock when the script ends.
lock_host() {
  exec 9> "$HOST_LOCK"
  flock -n 9 || fail 'another run of this script is changing this host; wait for it to finish'
}

worker_agent() { # systemctl arguments
  runuser -u "$WORKER_USER" -- env XDG_RUNTIME_DIR="/run/user/$(id -u "$WORKER_USER")" \
    systemctl --user "$@" "$AGENT_UNIT"
}

worker_agent_state() {
  worker_agent show -p ActiveState --value
}

start_worker_agent() {
  worker_agent start || return 1
  sleep 2
  [ "$(worker_agent_state)" = active ]
}

# True only when systemd answers and says stopped; an error is not an answer.
runtime_is_stopped() {
  local state
  state=$(systemctl show -p ActiveState --value "$RUNTIME_UNIT") || return 1
  [ "$state" = inactive ] || [ "$state" = failed ]
}

# Ends with no Action Runner Agent able to start an Attempt and none running, or
# fails. An empty process list alone proves nothing: an Agent still claiming can
# start an Attempt a second later.
drain_worker() {
  local state owed=''
  if [ -e "$STOPPED_AGENT_MARKER" ]; then
    owed=$(cat "$STOPPED_AGENT_MARKER")
    [ "$owed" = "$WORKER_USER" ] ||
      fail "an earlier update stopped the $AGENT_UNIT of $owed and did not start it again; pass --worker-user $owed"
  fi
  if [ -z "$WORKER_USER" ]; then
    runtime_is_stopped ||
      fail "$RUNTIME_UNIT is not confirmed stopped and no --worker-user names the Agent to drain.
Pass --worker-user, or stop the Agent and then $RUNTIME_UNIT first."
    refuse_reload_under_running_guests
    return 0
  fi
  [ "$(worker_agent show -p LoadState --value)" = loaded ] ||
    fail "$WORKER_USER has no $AGENT_UNIT; name the account that runs this Worker's Agent"
  state=$(worker_agent_state) || fail "could not read the state of $AGENT_UNIT for $WORKER_USER"
  case "$state" in
    inactive|failed)
      refuse_reload_under_running_guests
      if [ -n "$owed" ]; then
        note "an earlier update stopped $AGENT_UNIT for $WORKER_USER; this one starts it again"
        AGENT_STOPPED=1
      fi
      ;;
    *)
      note "stopping $AGENT_UNIT for $WORKER_USER; this waits for running jobs"
      install -d -m 0755 "$RC_PREVIOUS_DIR"
      printf '%s\n' "$WORKER_USER" > "$STOPPED_AGENT_MARKER"
      AGENT_STOPPED=1
      worker_agent stop || fail "could not stop $AGENT_UNIT for $WORKER_USER"
      state=$(worker_agent_state) || fail "could not read the state of $AGENT_UNIT for $WORKER_USER"
      case "$state" in
        inactive|failed) ;;
        *) fail "$AGENT_UNIT is $state after the stop; nothing changed" ;;
      esac
      # The drained Agent has no jobs left. Any VM still up is an idle warm one.
      ;;
  esac
}

# The unit, its drop-ins and every EnvironmentFile configure the runtime. systemd
# itself resolves them, in a transient unit that prints what it was given, so
# what is rendered here is what runs.
load_runtime_environment() {
  local environment files file optional pair
  local -a properties=()
  environment=$(systemctl show -p Environment --value "$RUNTIME_UNIT") ||
    fail "could not read the environment of $RUNTIME_UNIT"
  files=$(systemctl show -p EnvironmentFiles --value "$RUNTIME_UNIT") ||
    fail "could not read the environment files of $RUNTIME_UNIT"
  [ -z "$environment" ] || properties+=(-p "Environment=$environment")
  while IFS= read -r file; do
    [ -n "$file" ] || continue
    optional=''
    case "$file" in *' (ignore_errors=yes)') optional='-' ;; esac
    properties+=(-p "EnvironmentFile=$optional${file% (ignore_errors=*)}")
  done <<< "$files"
  systemd-run --quiet --wait --pipe --collect ${properties[@]+"${properties[@]}"} env -0 \
    < /dev/null > "$TMP_DIR/environment" ||
    fail "systemd could not resolve the environment of $RUNTIME_UNIT"
  while IFS= read -r -d '' pair; do
    case "$pair" in
      RC_*|ERAINFRA_*) export "${pair?}" ;;
    esac
  done < "$TMP_DIR/environment"
  dual_env_resolve RC_CNI_NAME
  dual_env_resolve RC_NFT_BINARY
  CNI_CONFLIST="$RC_CNI_CONFIG_DIR/10-${RC_CNI_NAME:-runner-center}.conflist"
}

# Everything the script and its commands print from here on goes to a file, which
# never blocks and never closes. A relay copies it to the caller. A paused
# terminal, a stalled pipe or a lost connection then holds up only the relay, not
# a Worker whose Agent is stopped. The relay must not keep the host lock.
detach_output() {
  # A new file, so a relay left over from an earlier run keeps reading the old one.
  rm -f "$UPDATE_LOG"
  (umask 077 && : > "$UPDATE_LOG")
  tail -n +1 -f -s 0.2 --pid=$$ "$UPDATE_LOG" 9>&- &
  OUTPUT_DETACHED=1
  exec >> "$UPDATE_LOG" 2>&1
}

# preflight has no deadline of its own, and a runtime that accepts a connection and
# never answers must count as not ready, or no rollback would ever start.
runtime_is_ready() { # attempts
  local status
  for _ in $(seq "$1"); do
    sleep 2
    systemctl is-active --quiet "$RUNTIME_UNIT" || continue
    status=0
    timeout -k 5 15 "$RC_LIB_DIR/runner-center-runtime" preflight > "$TMP_DIR/preflight" 2>&1 || status=$?
    [ "$status" -ne 0 ] || return 0
    [ "$status" -lt 124 ] || printf 'preflight did not finish within 15 seconds\n' >> "$TMP_DIR/preflight"
  done
  cat "$TMP_DIR/preflight" >&2 2>/dev/null || true
  return 1
}

# Called from a condition, where set -e does not apply, so every step is chained.
restore_previous_runtime() {
  step 'Rolling back to the previous runtime'
  systemctl stop "$RUNTIME_UNIT" || true
  if ! { runtime_is_stopped &&
    install -o root -g root -m 0755 "$RC_PREVIOUS_DIR/runner-center-runtime" "$RC_LIB_DIR/runner-center-runtime" &&
    install -o root -g root -m 0644 "$RC_PREVIOUS_DIR/$RUNTIME_UNIT" "/etc/systemd/system/$RUNTIME_UNIT" &&
    install -o root -g root -m 0644 "$RC_PREVIOUS_DIR/conflist" "$CNI_CONFLIST" &&
    install -o root -g root -m 0644 "$RC_PREVIOUS_DIR/nftables.rc.conf" "$RC_ETC_DIR/nftables.rc.conf" &&
    systemctl daemon-reload; }; then
    tell 'error: the rollback is incomplete; the Agent stays stopped, and nothing starts the runtime.\n' >&2
    tell 'The previous files are in %s; fix the error above and rerun --update.\n' "$RC_PREVIOUS_DIR" >&2
    return 1
  fi
  rm -f "$UPDATE_MARKER"
  systemctl restart "$RUNTIME_UNIT" || true
  if runtime_is_ready 10; then
    tell '\nThe previous runtime is back and ready.\n' >&2
  else
    # Its files are whole. The Agent starts, and its readiness check reports the rest.
    tell '\nerror: the previous runtime is not ready either; see journalctl -u %s\n' "$RUNTIME_UNIT" >&2
  fi
}

update_runtime() {
  local new path unit_source nft_binary new_version
  # The terminal or pipe that reads this may close while a drain waits for jobs.
  trap '' PIPE
  step 'Checking the new runtime against this host'
  for path in "$RC_LIB_DIR/runner-center-runtime" "$RC_RUNTIME_ENV" "$RC_ETC_DIR/nftables.rc.conf" \
    "/etc/systemd/system/$RUNTIME_UNIT"; do
    [ -f "$path" ] || fail "$path is missing; --update needs a host this script provisioned"
  done
  lock_host
  if [ -n "$WORKER_USER" ]; then
    id "$WORKER_USER" >/dev/null 2>&1 || fail "user $WORKER_USER does not exist"
  fi
  unit_source=${RUNTIME_UNIT_FILE:-$(dirname "$0")/systemd/$RUNTIME_UNIT}
  [ -f "$unit_source" ] || fail "could not find the runtime unit at $unit_source; pass --runtime-unit"
  TMP_DIR=$(mktemp -d /tmp/rc-provision.XXXXXX)
  load_runtime_environment
  [ -f "$CNI_CONFLIST" ] || fail "$CNI_CONFLIST is missing; --update needs a host this script provisioned"
  # Nothing the caller supplied is read after the drain, which can last hours.
  cp "$unit_source" "$TMP_DIR/unit"
  # Staged beside the installed binary, so the swap is a rename and /tmp may be noexec.
  new="$RC_LIB_DIR/runner-center-runtime.new"
  STAGED_RUNTIME=$new
  install -o root -g root -m 0755 "$RUNTIME_BINARY" "$new"
  note "installed: $("$RC_LIB_DIR/runner-center-runtime" version)"
  new_version=$("$new" version) || fail 'the new runtime could not report its version'
  note "new:       $new_version"
  "$new" render-cni > "$TMP_DIR/conflist" || fail 'the new runtime could not render the CNI configuration'
  "$new" render-nftables > "$TMP_DIR/nftables" || fail 'the new runtime could not render the nftables ruleset'
  nft_binary=${RC_NFT_BINARY:-nft}
  "$nft_binary" -c -f "$TMP_DIR/nftables" ||
    fail "this host's kernel or $nft_binary cannot load the new network policy; nothing changed"

  note "a copy of everything below goes to $UPDATE_LOG"
  detach_output

  step 'Draining the Worker'
  drain_worker

  step 'Replacing the runtime'
  install -d -m 0755 "$RC_PREVIOUS_DIR"
  if [ -e "$UPDATE_MARKER" ]; then
    note "an earlier update was cut short; keeping the backup it made in $RC_PREVIOUS_DIR"
  else
    cp -p "$RC_LIB_DIR/runner-center-runtime" "$RC_PREVIOUS_DIR/runner-center-runtime"
    cp -p "/etc/systemd/system/$RUNTIME_UNIT" "$RC_PREVIOUS_DIR/$RUNTIME_UNIT"
    cp -p "$CNI_CONFLIST" "$RC_PREVIOUS_DIR/conflist"
    cp -p "$RC_ETC_DIR/nftables.rc.conf" "$RC_PREVIOUS_DIR/nftables.rc.conf"
    sync -f "$RC_PREVIOUS_DIR"
    : > "$UPDATE_MARKER"
  fi
  UPDATE_ARMED=1
  systemctl stop "$RUNTIME_UNIT"
  runtime_is_stopped || fail "$RUNTIME_UNIT is not confirmed stopped"
  mv -f "$new" "$RC_LIB_DIR/runner-center-runtime"
  install -o root -g root -m 0644 "$TMP_DIR/unit" "/etc/systemd/system/$RUNTIME_UNIT"
  install -o root -g root -m 0644 "$TMP_DIR/conflist" "$CNI_CONFLIST"
  install -o root -g root -m 0644 "$TMP_DIR/nftables" "$RC_ETC_DIR/nftables.rc.conf"
  systemctl daemon-reload
  # The unit's ExecStartPre loads the policy just written.
  systemctl start "$RUNTIME_UNIT"

  step 'Verifying readiness'
  runtime_is_ready 10 || fail 'the new runtime is not ready; its report is above'
  rm -f "$UPDATE_MARKER"
  UPDATE_ARMED=0
  note "kept the previous runtime in $RC_PREVIOUS_DIR"
  tell '\n✅ %s is running and ready.\n' "$new_version"
}

uninstall() {
  step 'Stopping and removing EraInfra services'
  for unit in "$RUNTIME_UNIT" "$CONTAINERD_UNIT" "$THINPOOL_UNIT" "$HOST_TUNE_UNIT" \
    "$UDEV_WAIT_TIMER" "$UDEV_WAIT_UNIT"; do
    systemctl disable --now "$unit" >/dev/null 2>&1 || true
    rm -f "/etc/systemd/system/$unit"
  done
  rm -f "/etc/systemd/system/$RUNTIME_UNIT.d/10-network-policy.conf"
  rmdir "/etc/systemd/system/$RUNTIME_UNIT.d" 2>/dev/null || true
  systemctl daemon-reload || true

  step 'Removing host kernel, module and storage tuning'
  rm -f "$SYSCTL_CONF" "$SYSCTL_TUNING_CONF" "$MODULES_CONF" "$UDEV_STORAGE_RULES"
  udevadm control --reload-rules >/dev/null 2>&1 || true

  step 'Removing the job network policy'
  nft delete table inet runner-center >/dev/null 2>&1 || true
  rm -f "$RC_ETC_DIR/nftables.rc.conf"
  rm -rf "$RC_CNI_CONFIG_DIR"

  step 'Removing the thin-pool'
  dmsetup remove "$THIN_POOL" >/dev/null 2>&1 || true
  # The images may live outside the state directory, so take their real paths
  # from the configuration this script wrote rather than assuming the default.
  pool_data_image="$RC_STATE_DIR/thinpool-data.img"
  pool_meta_image="$RC_STATE_DIR/thinpool-meta.img"
  if [ -f "$RC_ETC_DIR/thinpool.env" ]; then
    # shellcheck disable=SC1091
    . "$RC_ETC_DIR/thinpool.env"
    [ -z "${RC_POOL_DATA_IMAGE:-}" ] || pool_data_image=$RC_POOL_DATA_IMAGE
    [ -z "${RC_POOL_META_IMAGE:-}" ] || pool_meta_image=$RC_POOL_META_IMAGE
  fi
  for image in "$pool_data_image" "$pool_meta_image"; do
    for loop in $(losetup -j "$image" 2>/dev/null | cut -d: -f1); do
      losetup -d "$loop" || true
    done
  done

  step 'Removing installed files'
  rm -rf "$RC_CNI_BIN_DIR"
  # Only the files this script put in the lib directory, never the directory
  # itself: a host can also run a scale-set controller, whose binary
  # `/install --role controller` keeps beside these, and an uninstall must not
  # take a Profile's job intake down with the Worker.
  rm -f "$RC_LIB_DIR/runner-center-runtime" "$RC_LIB_DIR/thinpool-setup.sh"
  rm -f "$HOST_TUNE_SCRIPT" "$UDEV_WAIT_SCRIPT"
  # --update alone writes here. Left behind, its state would steer the update of a
  # later installation.
  rm -rf "$RC_PREVIOUS_DIR"
  rm -f /usr/local/bin/firecracker "$RC_ETC_DIR/thinpool.env" "$RC_RUNTIME_ENV" \
    "$RC_ETC_DIR/containerd.toml"
  # Take the private directory trees with them, rather than leaving a skeleton
  # of empty directories behind. rmdir, not rm -rf: anything an operator put
  # here that this script did not write stays, and says so by the directory
  # surviving.
  for directory in /opt/runner-center/cni /opt/runner-center "$RC_ETC_DIR/cni" "$RC_ETC_DIR" \
    "$RC_LIB_DIR"; do
    rmdir "$directory" 2>/dev/null || true
  done
  printf '\n'
  note "Left in place on purpose: $RC_STATE_DIR (guest kernels, containerd"
  note 'content), the thin-pool images and the runner-center group. Remove them by'
  note 'hand once you are sure nothing else needs them:'
  note "  sudo rm -f $pool_data_image $pool_meta_image"
  note "  sudo rm -rf $RC_STATE_DIR && sudo groupdel $RC_GROUP"
  exit 0
}

if [ "$UPDATE" -eq 1 ]; then
  [ "$UNINSTALL" -eq 0 ] || fail '--update and --uninstall cannot be combined'
  [ "$FORCE_NETWORK_RELOAD" -eq 0 ] ||
    fail '--update drains the Worker and never ends a running job, so it takes no --force-network-reload'
fi

if [ "$UNINSTALL" -eq 1 ]; then
  lock_host
  uninstall
fi

[ -n "$RUNTIME_BINARY" ] || { usage >&2; fail '--runtime-binary is required'; }
[ -x "$RUNTIME_BINARY" ] || fail "$RUNTIME_BINARY is not an executable file"
if [ "$UPDATE" -eq 1 ]; then
  [ -z "$DATA_DEVICE$META_DEVICE$FILE_POOL_GIB$POOL_DIR$NETWORK_SUBNET$EGRESS_MODE$EGRESS_ALLOW$NAMESERVERS$MIN_POOL_FREE_MIB$HUGEPAGES_GIB$CPU_GOVERNOR$TRANSPARENT_HUGEPAGES" ] ||
    fail '--update keeps the settings this host was provisioned with; rerun without --update to change them'
  update_runtime
  exit 0
fi
validate_hugepages_gib "$HUGEPAGES_GIB"
validate_cpu_governor "$CPU_GOVERNOR"
# df needs a path that exists. The pool directory is created later, so measure
# the filesystem that will actually hold it by walking up to its first existing
# ancestor.
free_kib() {
  path=$1
  while [ ! -d "$path" ] && [ "$path" != '/' ]; do
    path=$(dirname "$path")
  done
  df -Pk "$path" | awk 'NR == 2 { print $4 }'
}

POOL_IMAGE_DIR="$RC_STATE_DIR"
if [ -n "$FILE_POOL_GIB" ]; then
  [ -z "$DATA_DEVICE$META_DEVICE" ] ||
    fail '--file-backed-pool cannot be combined with dedicated devices'
  case "$FILE_POOL_GIB" in
    ''|*[!0-9]*) fail '--file-backed-pool takes a whole number of GiB' ;;
  esac
  # Readiness requires 8 GiB of headroom before accepting an Attempt, so a pool
  # much smaller than this could never become ready.
  [ "$FILE_POOL_GIB" -ge 32 ] || fail '--file-backed-pool needs at least 32 GiB'
  if [ -n "$POOL_DIR" ]; then
    case "$POOL_DIR" in
      /*) ;;
      *) fail '--pool-dir must be an absolute path' ;;
    esac
    POOL_IMAGE_DIR=$POOL_DIR
  fi
  # The images are sparse, so this space is consumed as jobs write rather than
  # up front. Refusing a filesystem that cannot hold the full pool is still
  # right: exhausting it later fails every running job at once, and does so at
  # an arbitrary moment rather than during provisioning.
  pool_needed_kib=$(( (FILE_POOL_GIB + 2) * 1024 * 1024 ))
  pool_free_kib=$(free_kib "$POOL_IMAGE_DIR")
  [ "$pool_free_kib" -ge "$pool_needed_kib" ] || fail "$(
    printf '%s holds %d GiB free but a %d GiB pool needs %d GiB. Use --pool-dir to place it on a larger filesystem, or ask for a smaller pool.' \
      "$POOL_IMAGE_DIR" "$((pool_free_kib / 1024 / 1024))" "$FILE_POOL_GIB" "$((pool_needed_kib / 1024 / 1024))"
  )"
else
  [ -z "$POOL_DIR" ] || fail '--pool-dir only applies to --file-backed-pool'
  [ -n "$DATA_DEVICE" ] && [ -n "$META_DEVICE" ] ||
    fail 'provide --data-device and --meta-device, or --file-backed-pool GIB for an evaluation host'
  [ -b "$DATA_DEVICE" ] || fail "$DATA_DEVICE is not a block device"
  [ -b "$META_DEVICE" ] || fail "$META_DEVICE is not a block device"
fi

step 'Checking host prerequisites'
# thin_check is provided by thin-provisioning-tools. The CNI ptp and firewall plugins and the
# runtime's guest address recovery drive iptables.
for tool in curl tar sha256sum dmsetup nft iptables systemctl blockdev pgrep thin_check cmp ipcs ipcrm; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is required; install it first"
done
CONTAINERD_BIN=$(command -v containerd || true)
[ -n "$CONTAINERD_BIN" ] ||
  fail 'containerd 1.7+ is required. Install containerd.io or containerd, then rerun.'
[ -c /dev/kvm ] ||
  fail '/dev/kvm is missing. This host cannot provide guest-kernel isolation; use a bare-metal or nested-virtualization-capable machine.'
note "containerd: $($CONTAINERD_BIN --version)"
note "kvm: $(ls -l /dev/kvm)"
lock_host
refuse_reload_under_running_guests

GO_BIN=$(command -v go || true)
if [ -z "$GO_BIN" ] && [ -x /usr/local/go/bin/go ]; then
  GO_BIN=/usr/local/go/bin/go
fi

step 'Loading kernel modules and enabling forwarding'
for module in kvm dm_thin_pool tun veth nf_tables; do
  modprobe "$module" 2>/dev/null || note "module $module is builtin or unavailable"
done
HAS_BBR=0
if modprobe tcp_bbr 2>/dev/null &&
   has_sysfs_token /proc/sys/net/ipv4/tcp_available_congestion_control bbr; then
  HAS_BBR=1
fi
HAS_FQ=0
if [ "$HAS_BBR" -eq 1 ]; then
  if modprobe sch_fq 2>/dev/null ||
     has_sysfs_token /proc/sys/net/core/default_qdisc fq ||
     grep -Eq '^sch_fq[[:space:]]' /proc/modules 2>/dev/null; then
    HAS_FQ=1
  fi
fi
install -d -m 0755 /etc/modules-load.d
write_host_modules "$MODULES_CONF" "$HAS_BBR" "$HAS_FQ"
install -d -m 0755 /etc/sysctl.d
write_host_forwarding_sysctls "$SYSCTL_CONF"
sysctl --quiet --load "$SYSCTL_CONF"
write_host_tuning_sysctls "$SYSCTL_TUNING_CONF" "$HAS_BBR" "$HAS_FQ"
apply_optional_sysctls "$SYSCTL_TUNING_CONF"

step "Creating the $RC_GROUP group and state directories"
getent group "$RC_GROUP" >/dev/null || groupadd --system "$RC_GROUP"
install -d -m 0755 "$RC_LIB_DIR" "$RC_ETC_DIR" "$RC_CNI_BIN_DIR" "$RC_CNI_CONFIG_DIR"
install -d -m 0700 "$RC_STATE_DIR" "$RC_STATE_DIR/kernels" "$RC_STATE_DIR/attempts"
install -d -m 0700 "$RC_STATE_DIR/cni/networks" "$CONTAINERD_ROOT" "$CONTAINERD_ROOT/devmapper"

TMP_DIR=$(mktemp -d /tmp/rc-provision.XXXXXX)

step "Installing Firecracker $FIRECRACKER_VERSION"
if [ -x /usr/local/bin/firecracker ] &&
   /usr/local/bin/firecracker --version 2>/dev/null | grep -Fq "$FIRECRACKER_VERSION"; then
  note 'already at the pinned version'
else
  case "$HOST_ARCH" in
    x86_64) expected=$FIRECRACKER_SHA256_x86_64 ;;
    *) expected=$FIRECRACKER_SHA256_aarch64 ;;
  esac
  archive="$TMP_DIR/firecracker.tgz"
  download_verified \
    "https://github.com/firecracker-microvm/firecracker/releases/download/$FIRECRACKER_VERSION/firecracker-$FIRECRACKER_VERSION-$HOST_ARCH.tgz" \
    "$archive" "$expected"
  tar -xzf "$archive" -C "$TMP_DIR"
  install -o root -g root -m 0755 \
    "$TMP_DIR/release-$FIRECRACKER_VERSION-$HOST_ARCH/firecracker-$FIRECRACKER_VERSION-$HOST_ARCH" \
    /usr/local/bin/firecracker
fi
note "$(/usr/local/bin/firecracker --version | head -n 1)"

step "Installing CNI plugins $CNI_VERSION into $RC_CNI_BIN_DIR"
case "$CNI_ARCH" in
  amd64) expected=$CNI_SHA256_amd64 ;;
  *) expected=$CNI_SHA256_arm64 ;;
esac
if "$RC_CNI_BIN_DIR/ptp" --version 2>&1 | grep -Fq "$CNI_VERSION" &&
   "$RC_CNI_BIN_DIR/firewall" --version 2>&1 | grep -Fq "$CNI_VERSION" &&
   "$RC_CNI_BIN_DIR/host-local" --version 2>&1 | grep -Fq "$CNI_VERSION"; then
  note 'already at the pinned version'
else
  archive="$TMP_DIR/cni.tgz"
  download_verified \
    "https://github.com/containernetworking/plugins/releases/download/$CNI_VERSION/cni-plugins-linux-$CNI_ARCH-$CNI_VERSION.tgz" \
    "$archive" "$expected"
  mkdir -p "$TMP_DIR/cni"
  tar -xzf "$archive" -C "$TMP_DIR/cni"
  for plugin in ptp firewall host-local; do
    [ -f "$TMP_DIR/cni/$plugin" ] || fail "the CNI archive does not contain $plugin"
    install -o root -g root -m 0755 "$TMP_DIR/cni/$plugin" "$RC_CNI_BIN_DIR/$plugin"
  done
  note "installed ptp, firewall and host-local"
fi

step 'Installing tc-redirect-tap'
if [ -x "$RC_CNI_BIN_DIR/tc-redirect-tap" ]; then
  note 'already installed'
elif [ -n "$GO_BIN" ]; then
  note "building from awslabs/tc-redirect-tap@${TC_REDIRECT_TAP_COMMIT:0:12} through the Go module proxy"
  GOBIN="$TMP_DIR/gobin" GOPATH="$TMP_DIR/gopath" GOCACHE="$TMP_DIR/gocache" HOME="$TMP_DIR" \
    "$GO_BIN" install "github.com/awslabs/tc-redirect-tap/cmd/tc-redirect-tap@$TC_REDIRECT_TAP_COMMIT" ||
    fail 'could not build tc-redirect-tap'
  install -o root -g root -m 0755 "$TMP_DIR/gobin/tc-redirect-tap" "$RC_CNI_BIN_DIR/tc-redirect-tap"
else
  fail 'tc-redirect-tap has no release binaries and Go is not installed.
Install Go 1.23+ (https://go.dev/dl/) and rerun, or copy a tc-redirect-tap built
from commit '"$TC_REDIRECT_TAP_COMMIT"' to '"$RC_CNI_BIN_DIR"'/tc-redirect-tap.'
fi

step "Installing the guest kernel $GUEST_KERNEL_VERSION"
case "$HOST_ARCH" in
  x86_64) expected=$GUEST_KERNEL_SHA256_x86_64 ;;
  *) expected=$GUEST_KERNEL_SHA256_aarch64 ;;
esac
if [ -f "$RC_STATE_DIR/kernels/vmlinux" ] &&
   [ "$(sha256_of "$RC_STATE_DIR/kernels/vmlinux")" = "$expected" ]; then
  note 'already at the pinned kernel'
else
  download_verified \
    "https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/$GUEST_KERNEL_SERIES/$HOST_ARCH/vmlinux-$GUEST_KERNEL_VERSION" \
    "$TMP_DIR/vmlinux" "$expected"
  install -o root -g root -m 0644 "$TMP_DIR/vmlinux" "$RC_STATE_DIR/kernels/vmlinux"
fi

step "Installing the privileged runtime and its thin-pool setup"
install -o root -g root -m 0755 "$RUNTIME_BINARY" "$RC_LIB_DIR/runner-center-runtime"
note "$("$RC_LIB_DIR/runner-center-runtime" version)"

if [ -n "$FILE_POOL_GIB" ]; then
  install -d -m 0700 "$POOL_IMAGE_DIR"
  cat > "$RC_ETC_DIR/thinpool.env" <<POOLENV
RC_THIN_POOL=$THIN_POOL
RC_POOL_BACKING=file
RC_POOL_DATA_IMAGE=$POOL_IMAGE_DIR/thinpool-data.img
RC_POOL_META_IMAGE=$POOL_IMAGE_DIR/thinpool-meta.img
RC_POOL_DATA_GIB=$FILE_POOL_GIB
POOLENV
  printf '\n'
  note "WARNING: this pool is backed by sparse files under $POOL_IMAGE_DIR."
  note 'It is an evaluation configuration. Filling that filesystem will fail every'
  note 'running job at once. Move to dedicated devices before production use.'
else
  cat > "$RC_ETC_DIR/thinpool.env" <<POOLENV
RC_THIN_POOL=$THIN_POOL
RC_POOL_BACKING=device
RC_POOL_DATA_DEVICE=$DATA_DEVICE
RC_POOL_META_DEVICE=$META_DEVICE
POOLENV
  install -d -m 0755 /etc/udev/rules.d
  configure_storage_queues "$UDEV_STORAGE_RULES" "$DATA_DEVICE" "$META_DEVICE"
  udevadm control --reload-rules >/dev/null 2>&1 || true
fi
if [ -n "$FILE_POOL_GIB" ] && [ -f "$UDEV_STORAGE_RULES" ]; then
  rm -f "$UDEV_STORAGE_RULES"
  udevadm control --reload-rules >/dev/null 2>&1 || true
fi
chmod 0600 "$RC_ETC_DIR/thinpool.env"

cat > "$RC_LIB_DIR/thinpool-setup.sh" <<'THINPOOL'
#!/usr/bin/env bash
# Bring up the EraInfra device-mapper thin-pool. Idempotent: it is a
# systemd oneshot that must survive reboots and repeated provisioning runs.
set -euo pipefail

. /etc/runner-center/thinpool.env

# 128 sectors (64 KiB) data blocks and a 32768-sector low-water mark are the
# values containerd's devmapper snapshotter documents. Its documented table also
# passes skip_block_zeroing; this one must not. Without zeroing, a guest that
# writes part of a newly provisioned block reads the rest of it, which can hold
# an earlier Attempt's data.
pool_table() {
  printf '0 %s thin-pool %s %s 128 32768 0' "$1" "$2" "$3"
}

# A pool brought up by an older version of this script skips zeroing. Reload its
# table in place: the kernel keeps the pool, its metadata and every open thin
# device, and zeroes blocks provisioned from then on.
if dmsetup info "$RC_THIN_POOL" >/dev/null 2>&1; then
  live=$(dmsetup table "$RC_THIN_POOL")
  case " $live " in
    *' skip_block_zeroing '*)
      read -r _ length _ meta data _ <<<"$live"
      dmsetup reload "$RC_THIN_POOL" --table "$(pool_table "$length" "$meta" "$data")"
      dmsetup suspend "$RC_THIN_POOL"
      dmsetup resume "$RC_THIN_POOL"
      ;;
  esac
  exit 0
fi

fail() {
  printf 'error: %s\n' "$1" >&2
  exit 1
}

command -v thin_check >/dev/null 2>&1 || fail 'install thin-provisioning-tools (thin_check) first'
command -v cmp >/dev/null 2>&1 || fail 'cmp is required to verify empty backing'

new_files=0
if [ "$RC_POOL_BACKING" = 'file' ]; then
  # Never replace half of an existing pool, follow a symlink, or resize files
  # during boot/reprovisioning. Only an exclusively created pair is known empty.
  for image in "$RC_POOL_DATA_IMAGE" "$RC_POOL_META_IMAGE"; do
    [ ! -L "$image" ] || fail "refusing symlink backing: $image"
  done
  if [ -e "$RC_POOL_DATA_IMAGE" ] || [ -e "$RC_POOL_META_IMAGE" ]; then
    [ -f "$RC_POOL_DATA_IMAGE" ] && [ -f "$RC_POOL_META_IMAGE" ] ||
      fail 'incomplete or non-regular thin-pool backing; restore the original file pair'
  else
    install -d -m 0700 "$(dirname "$RC_POOL_DATA_IMAGE")" "$(dirname "$RC_POOL_META_IMAGE")"
    (umask 077; set -o noclobber; : > "$RC_POOL_DATA_IMAGE"; : > "$RC_POOL_META_IMAGE")
    truncate -s "${RC_POOL_DATA_GIB}G" "$RC_POOL_DATA_IMAGE"
    truncate -s 2G "$RC_POOL_META_IMAGE"
    new_files=1
  fi
  [ ! "$RC_POOL_DATA_IMAGE" -ef "$RC_POOL_META_IMAGE" ] || fail 'data and metadata must be distinct'
  chmod 600 "$RC_POOL_DATA_IMAGE" "$RC_POOL_META_IMAGE"
  # Direct I/O keeps guest writes out of the host page cache. Without it every
  # guest's dirty pages pile up in one cache for the backing file, and a guest
  # that syncs flushes the others' writes too: with eight concurrent jobs one
  # sync took 17.7 s against 0.4 s alone, and none over 0.6 s with direct I/O.
  # A device attached before this line existed is switched in place, which the
  # kernel does under a frozen queue. A filesystem without O_DIRECT keeps
  # buffered I/O, with a warning.
  attach_loop() {
    local device
    device=$(losetup -j "$1" | cut -d: -f1 | head -n 1)
    [ -n "$device" ] || device=$(losetup --find --show --direct-io=on "$1") ||
      device=$(losetup --find --show "$1")
    losetup --direct-io=on "$device" 2>/dev/null ||
      echo "warning: $device has no direct I/O; guests share one write cache" >&2
    printf '%s\n' "$device"
  }
  data_device=$(attach_loop "$RC_POOL_DATA_IMAGE")
  meta_device=$(attach_loop "$RC_POOL_META_IMAGE")
elif [ "$RC_POOL_BACKING" = 'device' ]; then
  data_device=$RC_POOL_DATA_DEVICE
  meta_device=$RC_POOL_META_DEVICE
else
  fail "unknown thin-pool backing: $RC_POOL_BACKING"
fi
[ ! "$data_device" -ef "$meta_device" ] || fail 'data and metadata must be distinct'

is_zero_device() {
  local bytes
  bytes=$(blockdev --getsize64 "$1") || return 1
  [ "$bytes" -gt 0 ] && cmp -s -n "$bytes" "$1" /dev/zero
}

# The device-mapper table disappears on every reboot; it says nothing about
# persisted metadata. Validate it read-only and let the kernel reopen it as-is.
# The kernel also initializes zero metadata itself. Only permit that for a new
# file pair or a pair verified empty in FULL: a blank header/signature alone
# could belong to a damaged pool or an unrelated disk with data further in.
if [ "$new_files" -ne 1 ] && ! thin_check -q "$meta_device"; then
  if ! is_zero_device "$meta_device" || ! is_zero_device "$data_device"; then
    fail 'invalid thin-pool metadata or nonempty backing; refusing to initialize. Restore the original pool or explicitly prepare a new zero-filled pair.'
  fi
fi

sectors=$(blockdev --getsz "$data_device")
dmsetup create "$RC_THIN_POOL" --table "$(pool_table "$sectors" "$meta_device" "$data_device")"
THINPOOL
chmod 0755 "$RC_LIB_DIR/thinpool-setup.sh"

cat > "/etc/systemd/system/$THINPOOL_UNIT" <<UNIT
[Unit]
Description=EraInfra device-mapper thin-pool
Documentation=https://github.com/Fanzzzd/EraInfra
DefaultDependencies=no
After=local-fs.target
Before=$CONTAINERD_UNIT

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$RC_LIB_DIR/thinpool-setup.sh

[Install]
WantedBy=multi-user.target
UNIT

step 'Configuring host memory and CPU frequency defaults'
write_host_tune_script "$HOST_TUNE_SCRIPT" "$CPU_GOVERNOR" "$HUGEPAGES_GIB" "$TRANSPARENT_HUGEPAGES"
cat > "/etc/systemd/system/$HOST_TUNE_UNIT" <<UNIT
[Unit]
Description=EraInfra host memory and CPU tuning
Documentation=https://github.com/Fanzzzd/EraInfra
DefaultDependencies=no
After=local-fs.target
Before=$RUNTIME_UNIT

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$HOST_TUNE_SCRIPT

[Install]
WantedBy=multi-user.target
UNIT

step 'Limiting how long dmsetup waits for udev'
# After each device change dmsetup waits, without a limit, for udev to confirm it.
# When one confirmation was lost (ubuntu0, 2026-12-26), containerd's dmsetup waited
# for hours, every later snapshot waited behind it, and no job started.
#
# This removes the semaphore of a wait that saw no activity for a minute, if a
# process is blocked on it. The kernel has finished the change by then, and
# dmsetup returns success. A semaphore without a waiter stays: its owner may still
# be changing the device. dmsetup is never stopped: a stopped one can leave a
# device suspended, or a snapshot taken from a device in use.
# A timer does it because containerd runs dmsetup itself and has no setting for it.
cat > "$UDEV_WAIT_SCRIPT" <<'UDEVWAIT'
#!/bin/sh
# Installed by provision-firecracker-host.sh and run by runner-center-udev-wait.timer.
set -eu
export LC_ALL=C
# Columns: key id mode count uid gid cuid cgid last-operation created. libdevmapper
# makes one semaphore with mode 600 and a key 0x0d4dNNNN; root's are containerd's.
awk -v now="$(date +%s)" '
  int($1 / 65536) == 3405 && $3 == 600 && $4 == 1 && $5 == 0 && $7 == 0 &&
    now - $9 >= 60 && now - $10 >= 60 { print $1, $2 }' /proc/sysvipc/sem |
  while read -r key id; do
    waiting=$(ipcs -s -i "$id" | awk '$1 == "0" { print $4 }')
    [ "${waiting:-0}" -gt 0 ] || continue
    ipcrm -s "$id"
    logger -p daemon.err -t runner-center-udev-wait -- \
      "udev did not confirm the device-mapper change with cookie $(printf '0x%x' "$key") for a minute; ended the wait"
  done
UDEVWAIT
chmod 0755 "$UDEV_WAIT_SCRIPT"

cat > "/etc/systemd/system/$UDEV_WAIT_UNIT" <<UNIT
[Unit]
Description=EraInfra limit on dmsetup waits for udev
Documentation=https://github.com/Fanzzzd/EraInfra

[Service]
Type=oneshot
ExecStart=$UDEV_WAIT_SCRIPT
TimeoutStartSec=20s
UNIT

cat > "/etc/systemd/system/$UDEV_WAIT_TIMER" <<UNIT
[Unit]
Description=Run the EraInfra limit on dmsetup waits for udev every 30 seconds
Documentation=https://github.com/Fanzzzd/EraInfra

[Timer]
OnActiveSec=30s
OnUnitInactiveSec=30s
AccuracySec=1s

[Install]
WantedBy=timers.target
UNIT

step 'Configuring the dedicated containerd instance'
# A separate containerd keeps the devmapper snapshotter, the image content store
# and the namespace away from whatever else this host runs. Nothing here touches
# /etc/containerd/config.toml, so Docker on the same machine is unaffected.
#
# async_remove = true moves dmsetup remove/delete out of containerd's
# snapshotter lock and into Cleanup(). Verified against containerd v2.4.2:
# DB.GarbageCollect() still waits for Cleanup() before leases.SynchronousDelete
# returns, so Preflight sees freed thin-pool space immediately while concurrent
# VM snapshot Prepares do not stall behind teardown.
#
# discard_blocks stays off. Deleting a thin device already frees its blocks for
# the pool to reuse; a discard first only shrinks the sparse backing file. On a
# 96 GiB snapshot that blkdiscard ran long enough to stall the pool, and every
# Firecracker boot behind it failed to attach its root drive (ubuntu0,
# 2026-11-10, 17:31 to 18:33 UTC).
cat > "$RC_ETC_DIR/containerd.toml" <<CONTAINERD
version = 2
root = "$CONTAINERD_ROOT"
state = "$CONTAINERD_STATE"
disabled_plugins = ["io.containerd.grpc.v1.cri"]

[grpc]
  address = "$CONTAINERD_SOCKET"

[plugins."io.containerd.snapshotter.v1.devmapper"]
  pool_name = "$THIN_POOL"
  root_path = "$CONTAINERD_ROOT/devmapper"
  base_image_size = "$BASE_IMAGE_SIZE"
  async_remove = true
  discard_blocks = false
CONTAINERD
chmod 0600 "$RC_ETC_DIR/containerd.toml"

cat > "/etc/systemd/system/$CONTAINERD_UNIT" <<UNIT
[Unit]
Description=EraInfra containerd (devmapper snapshotter)
Documentation=https://github.com/Fanzzzd/EraInfra
After=network.target $THINPOOL_UNIT
Requires=$THINPOOL_UNIT

[Service]
Type=notify
ExecStart=$CONTAINERD_BIN --config $RC_ETC_DIR/containerd.toml
Restart=always
RestartSec=5s
Delegate=yes
KillMode=process
LimitNOFILE=1048576
LimitMEMLOCK=infinity
IOSchedulingClass=best-effort
IOSchedulingPriority=0
TasksMax=infinity
OOMScoreAdjust=-999

[Install]
WantedBy=multi-user.target
UNIT

step 'Writing the runtime environment'
{
  printf '# Generated by provision-firecracker-host.sh. Rerun it after editing.\n'
  printf 'RC_CONTAINERD_ADDRESS=%s\n' "$CONTAINERD_SOCKET"
  printf 'RC_CNI_BIN_DIR=%s\n' "$RC_CNI_BIN_DIR"
  printf 'RC_CNI_CONFIG_DIR=%s\n' "$RC_CNI_CONFIG_DIR"
  printf 'RC_THIN_POOL=%s\n' "$THIN_POOL"
  [ -n "$NETWORK_SUBNET" ] && printf 'RC_NETWORK_SUBNET=%s\n' "$NETWORK_SUBNET"
  [ -n "$EGRESS_MODE" ] && printf 'RC_EGRESS_MODE=%s\n' "$EGRESS_MODE"
  [ -n "$EGRESS_ALLOW" ] && printf 'RC_EGRESS_ALLOW=%s\n' "$EGRESS_ALLOW"
  [ -n "$NAMESERVERS" ] && printf 'RC_NAMESERVERS=%s\n' "$NAMESERVERS"
  [ -n "$MIN_POOL_FREE_MIB" ] && printf 'RC_MIN_POOL_FREE_MIB=%s\n' "$MIN_POOL_FREE_MIB"
  [ -n "$HUGEPAGES_GIB" ] && printf 'RC_HUGEPAGES=auto\n'
  true
} > "$RC_RUNTIME_ENV"
chmod 0644 "$RC_RUNTIME_ENV"

step 'Rendering and installing the job network policy'
# Both halves come from the runtime binary itself, which is also what verifies
# them during readiness. There is no second source of truth to drift from.
set -a
# shellcheck disable=SC1090
. "$RC_RUNTIME_ENV"
set +a
# The runtime reads ERAINFRA_CNI_NAME first too, so the conflist is named after
# the same network it will look for.
dual_env_resolve RC_CNI_NAME
network_name=${RC_CNI_NAME:-runner-center}
"$RC_LIB_DIR/runner-center-runtime" render-cni > "$TMP_DIR/conflist" ||
  fail 'the runtime could not render the CNI configuration'
install -o root -g root -m 0644 "$TMP_DIR/conflist" \
  "$RC_CNI_CONFIG_DIR/10-$network_name.conflist"
"$RC_LIB_DIR/runner-center-runtime" render-nftables > "$TMP_DIR/nftables" ||
  fail 'the runtime could not render the nftables ruleset'
install -o root -g root -m 0644 "$TMP_DIR/nftables" "$RC_ETC_DIR/nftables.rc.conf"
# This empties every per-guest set. refuse_reload_under_running_guests made sure
# no guest is running, unless --force-network-reload said to go ahead anyway.
nft -f "$RC_ETC_DIR/nftables.rc.conf" || fail 'could not load the nftables ruleset'
note "loaded table inet runner-center and $RC_CNI_CONFIG_DIR/10-$network_name.conflist"

# The table lives in the kernel, so it has to be reloaded on boot. A drop-in on
# the runtime unit keeps the policy and the service that depends on it together.
# The reload empties the per-guest sets, which is safe here and only here: the
# unit's KillMode=control-group means systemd has ended every guest of the
# previous runtime before it starts the next one.
install -d -m 0755 "/etc/systemd/system/$RUNTIME_UNIT.d"
cat > "/etc/systemd/system/$RUNTIME_UNIT.d/10-network-policy.conf" <<UNIT
[Service]
ExecStartPre=/usr/sbin/nft -f $RC_ETC_DIR/nftables.rc.conf
UNIT

step 'Installing the privileged runtime service'
unit_source=$RUNTIME_UNIT_FILE
if [ -z "$unit_source" ]; then
  unit_source=$(dirname "$0")/systemd/runner-center-runtime.service
fi
[ -f "$unit_source" ] || fail "could not find the runtime unit at $unit_source.
It ships beside this script in the repository and as its own release asset
(runner-center-runtime.service). Download it from the same release and pass
--runtime-unit ./runner-center-runtime.service."
install -o root -g root -m 0644 "$unit_source" "/etc/systemd/system/$RUNTIME_UNIT"
systemctl daemon-reload
systemctl enable "$HOST_TUNE_UNIT"
systemctl restart "$HOST_TUNE_UNIT"
if [ -n "$HUGEPAGES_GIB" ]; then
  wanted_pages=$((HUGEPAGES_GIB * 512))
  actual_pages=$(tr -d '[:space:]' < /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages 2>/dev/null || printf '0')
  case "$actual_pages" in
    ''|*[!0-9]*) actual_pages=0 ;;
  esac
  if [ "$actual_pages" -lt "$wanted_pages" ]; then
    note "allocated $actual_pages of $wanted_pages static 2 MiB HugePages (fragmented host RAM; reboot to allocate the full pool)"
  else
    note "reserved $actual_pages static 2 MiB HugePages (${HUGEPAGES_GIB} GiB)"
  fi
fi
systemctl enable --now "$UDEV_WAIT_TIMER"
systemctl enable --now "$THINPOOL_UNIT"
systemctl enable "$CONTAINERD_UNIT"
systemctl restart "$CONTAINERD_UNIT"
# containerd needs a moment before its introspection API answers.
for _ in 1 2 3 4 5 6 7 8 9 10; do
  [ -S "$CONTAINERD_SOCKET" ] && break
  sleep 1
done
systemctl restart "$RUNTIME_UNIT"
systemctl enable "$RUNTIME_UNIT" >/dev/null 2>&1 || true

if [ -n "$WORKER_USER" ]; then
  step "Granting $WORKER_USER access to the runtime socket"
  id "$WORKER_USER" >/dev/null 2>&1 || fail "user $WORKER_USER does not exist"
  usermod --append --groups "$RC_GROUP" "$WORKER_USER"
  note "$WORKER_USER must log out and back in before the new group takes effect"
fi

step 'Verifying readiness'
sleep 2
if "$RC_LIB_DIR/runner-center-runtime" preflight; then
  # This installation is the good one now; an older backup must not replace it.
  if [ -e "$STOPPED_AGENT_MARKER" ]; then
    note "an earlier update left $AGENT_UNIT of $(cat "$STOPPED_AGENT_MARKER") stopped; start it again"
  fi
  rm -rf "$RC_PREVIOUS_DIR"
  printf '\n✅ This host can run EraInfra Firecracker Profiles.\n'
else
  printf '\n❌ Readiness failed. The report above names every broken check.\n' >&2
  printf '   journalctl -u %s -n 50 --no-pager\n' "$RUNTIME_UNIT" >&2
  exit 1
fi
