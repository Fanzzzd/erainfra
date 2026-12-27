# Workers

A Worker is a machine that runs CI jobs. This page covers adding one, the commands on it, how it
measures itself, and what each platform needs before it can run jobs.

## Add Workers

From **Machines → Add machine**, pick the host's OS and run the generated command. The installer:

1. detects OS, architecture, CPU, memory, and a conservative slot count;
2. downloads the exact product release and verifies both published and deployment-pinned SHA-256;
3. registers once, installs a user service, and keeps the previous release for rollback;
4. starts the Worker, which discovers Profiles and prewarms their exact Image Releases;
5. advertises readiness only after the executor and image pass local checks.

The installer reports that prewarming continues in the background and points to `rc logs -f` and
the dashboard for live detail. A Profile that has never passed its exact executor/image contract is
`failed`; one that passed before but fails a later check is `degraded`. Both states withdraw that
Profile from scheduling. Failed and degraded checks retry every five minutes, while healthy
capacity keeps the six-hour verification cadence; the dashboard retains the last successful time.

Useful commands:

```bash
rc status
rc doctor
rc benchmark
rc logs -f
rc restart
rc update
```

Where the [`erainfra` CLI](cli.md) is installed on the Worker,
`erainfra worker <command>` runs the same commands: it runs `~/.runner-center/bin/rc` with the same
arguments, output and exit code. `rc` keeps working unchanged and stays the stable path for scripts.

### Updates roll back on their own

`rc update` installs the release this deployment pins, or `--version vX.Y.Z --sha256 HEX`. It
checks the new Action Runner Agent's health and puts the previous one back when the check fails.
The same installer serves Linux (systemd) and macOS (launchd) Workers. On Windows, `rc.ps1 update`
runs the same check, with `-ReadyTimeout SECONDS` in place of `--ready-timeout`.

1. Before it stops the running Agent, the installer asks the control plane which Profiles this
   Worker is `ready` for (`GET /agents/readiness`). It reads the state the scheduler acts on, so a
   ready report whose evidence fails admission counts as `degraded`. If the control plane does not
   answer, the update stops and the running Agent stays in place.
2. It replaces the Agent, keeps the old one in `~/.runner-center/agent.previous`, and starts the
   new one. If the new Agent does not connect within 20 seconds, the update rolls back.
3. It waits for each Profile that was ready to report `ready` again. Only reports made after the
   old Agent stopped count. The default deadline is 900 seconds; change it with
   `rc update --ready-timeout SECONDS`. A Profile with a cached Image Release prepares in about a
   second, but ubuntu0 took about 3 minutes after the v0.2.0-rc.22 update, and the runtime allows a
   warm-pool guest up to 15 minutes to boot.
4. If one of those Profiles reports `degraded` or `failed`, or the deadline passes, the installer
   stops the new Agent, restores `agent.previous`, starts it, and waits again for the same Profiles
   to report ready. It then exits non-zero. The message names the Profile and its failed checks, or
   the state it last reported, and says whether the restored Agent is ready again.

A Profile that was not ready before the update is not checked, and a Worker with no ready Profile
is updated without the check. A Profile the Worker stops serving during the update is not waited
for.

A Worker that stops reporting for 10 minutes during a job may only have lost its link to Convex,
so its job is not stopped. Its Attempt shows as `Retiring` in `erainfra jobs view`, and the
controller deletes the Runner from GitHub once the job ends. When the Worker reports again, the
retirement is called off and the job runs to its end as usual. The reconciler ends a retirement
on its own only after six hours, and only when nothing else can settle it: no controller reports
for the Profile, and the Attempt is not running on a Worker that reports.

The Worker runs a bounded benchmark at enrollment and daily while idle: SHA-256 CPU throughput,
memory copy throughput, write/read/fsync plus a 512-file package-link fan-out on
`~/.runner-center/benchmarks`, and unauthenticated
GitHub/GHCR/npm latency and throughput. It downloads at most 1 MiB per target, uses no job slot or
credentials, and reports raw observations plus measurement metadata. `rc benchmark` reruns and
publishes the same transparent measurements on demand. The dashboard shows raw results, normalized
scores, configured/resource/recommended/effective slots, and each assigned run's selection reason.
For automatic capacity, a fresh benchmark reduces the resource slot ceiling to
`max(1, floor(resource slots × (0.25 + 0.75 × weakest measured score / 100)))`, where the weakest
score is taken over CPU, memory and disk only; at seven days old it is stale and no longer affects
slot reduction or candidate ranking. The network score ranks Workers for a `network` fit policy and
never reduces slots: one 1 MiB fetch per endpoint measures how far the Worker is from GitHub, not how
many jobs it can carry.

## Linux Worker prerequisites

For a trusted-only Docker Profile, Docker 28+, enough local image storage and the kernel settings
below are what a host needs. The Worker pulls the exact manifest digest before becoming schedulable;
jobs then use `--pull=never`, explicit CPU/memory/process limits, an unprivileged container user, and
no host mounts or volumes. This is the fastest path to add an existing Linux machine without
privileged host reconfiguration.

A Docker Attempt is also given explicit resource limits and an explicit resolver, rather than the
Docker daemon's inherited ones: no core dumps into a writable layer the Worker's other Attempts share
a filesystem with, a 16 MiB stack, a 65536 soft descriptor limit with the daemon's million left as
the ceiling a job may raise itself to, an 8 MiB lock limit so a library holding key material in
unswappable pages works, and a process bound of four per MiB of the Profile's memory, which is the
kernel's own RLIMIT_NPROC rule applied to what the job was sold instead of to the Worker's RAM
(#96). The container's nameservers are named on the command line and `edns0` is asked for; no search
domain is set, so a bare name in a workflow cannot resolve through whatever suffix a Worker's network
happens to supply. `ERAINFRA_DNS_SERVERS` or `RC_DNS_SERVERS` (comma-separated) overrides the resolvers the Worker reads from
systemd-resolved or `/etc/resolv.conf`; a host where neither yields an address a container can reach
refuses the Attempt rather than letting the daemon guess one.

**Kernel settings a Docker Profile needs.** A container shares the Worker's kernel, and not one of
the sysctls a CI job cares about is namespaced (the daemon refuses
`docker run --sysctl vm.max_map_count=262144` outright), so what a job reads is what the host holds. Readiness measures them
per Profile as the `host-sysctls` check, publishes every number as evidence, and refuses to advertise
a Docker Profile on a host below what a job needs. Apply them once:

```bash
sudo tee /etc/sysctl.d/60-erainfra-worker.conf >/dev/null <<'EOF'
# Elasticsearch and OpenSearch refuse to start below 262144 and say so in a
# startup error; the JVM and mmap-heavy builds degrade more quietly. The 5.4
# kernel default is 65530 and ubuntu-latest ships 262144. Required.
vm.max_map_count = 262144
# Watch exhaustion in a bundler, a test watcher or a file-watching dev server
# surfaces as an opaque ENOSPC that has nothing to do with disk. The default is
# 128 and ubuntu-latest ships 1280. Required.
fs.inotify.max_user_instances = 1280
# The same subsystem one level up. Recommended, not required.
fs.inotify.max_user_watches = 655360
# ubuntu-latest's value. 100 makes the host readier to swap a job out under
# pressure, which costs latency rather than failing a job. Recommended.
vm.swappiness = 60
EOF
sudo sysctl --system
```

The two marked required are the two a job fails on rather than merely notices, so a Worker without
them reports `host-sysctls` failed and stops accepting Docker work until `sysctl --system` has run.

For repositories that run fork PRs or other untrusted code, use Firecracker. It needs system-level
provisioning, and `deploy/provision-firecracker-host.sh` does all of it. The host must have Linux
x64 or ARM64 with hardware virtualization and `/dev/kvm`, containerd 1.7+, `nft`, `dmsetup`, and a
dedicated block device pair for the device-mapper thin-pool. The Worker Agent itself stays
unprivileged: Firecracker, CNI and devmapper are owned by a separate root service.

The control plane serves this provisioner. Run it as root on the host, before the Worker install:

```bash
curl -fsSL https://<deployment>.convex.site/install | sudo bash -s -- --role worker-host \
  --data-device /dev/nvme1n1 --meta-device /dev/nvme2n1
```

The `worker-host` role downloads the runtime from the release this deployment pins, checks its
SHA-256 against the pin, and runs the same `deploy/provision-firecracker-host.sh` with it. The
account that ran `sudo` becomes the Worker account unless `--worker-user` names another. Without
`--data-device` and `--meta-device` it backs the thin-pool with a 200 GiB sparse file
(`--pool-gib`, `--pool-dir`), which is for evaluation only, for the reason under the flags below.
`--uninstall` reverses it.

`--data-device` and `--meta-device` belong to the thin-pool from then on, so never name a partition
holding data. A new pair must be zero-filled in full before the first provision.
Thin-pool setup never erases either device: it reopens valid metadata, initializes a pair it has
read back as entirely zero, and refuses anything else.

To run the script from a checkout instead, download the matching
`runner-center-runtime-linux-<arch>` release asset, verify its `.sha256` sidecar, then:

```bash
sudo deploy/provision-firecracker-host.sh \
  --runtime-binary ./runner-center-runtime-linux-x86_64 \
  --data-device /dev/nvme1n1 --meta-device /dev/nvme2n1 \
  --worker-user "$USER"
```

It installs a checksum-pinned Firecracker, the CNI plugins, a pinned guest kernel, the thin-pool, a
containerd instance dedicated to EraInfra, the rendered job network policy, and the privileged
runtime service, then runs readiness and prints the report. Everything lands under
`/opt/runner-center`, `/etc/runner-center` and `/var/lib/runner-center`, so a host that also runs
Docker or Kubernetes keeps its own containerd configuration, CNI directory and firewall tables.
`sudo deploy/provision-firecracker-host.sh --uninstall` reverses it.

Useful flags: `--file-backed-pool GIB` (32 minimum) backs the thin-pool with sparse files for
evaluation only (never in production: a full backing filesystem then fails every running job at
once), and `--pool-dir PATH` puts those files on a data filesystem when the root filesystem is
nearly full;
`--hugepages-gib GIB` reserves static 2 MiB HugePages (capped at 80% of host MemTotal) through
`/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages` via `runner-center-host-tune.service` and
sets `RC_HUGEPAGES=auto` in `runtime.env`;
`--transparent-hugepages always|madvise` sets the host's transparent huge page mode;
`--cpu-governor performance|schedutil|powersave` sets the cpufreq governor on hosts that expose
`/sys/devices/system/cpu/cpu*/cpufreq/scaling_governor`;
`--force-network-reload` provisions even with Firecracker VMs running, which the script otherwise
refuses because reloading the table strips their per-guest sets and restarting the runtime ends
them;
`--egress-mode public|audit|allowlist` and `--egress-allow CIDR,CIDR` set the host operator's
override for every guest on this Worker, on top of each Profile's own egress (see
[Egress policy](job-isolation.md#egress-policy)); `--network-subnet` moves the guest range if it collides with the
host's.

### Host tuning

`deploy/provision-firecracker-host.sh` applies standard Linux KVM host settings in separate files
that `--uninstall` removes:

- **Kernel sysctls (`/etc/sysctl.d/99-runner-center.conf` and `/etc/sysctl.d/99-runner-center-tuning.conf`)**:
  enables mandatory IPv4 forwarding in `99-runner-center.conf` while leaving host IPv6 untouched,
  and applies optional host tuning in `99-runner-center-tuning.conf` (TCP/socket buffers and listen
  backlogs with `rmem_max`/`wmem_max` at 32 MiB, `somaxconn`/`tcp_max_syn_backlog` at 8192,
  `netdev_max_backlog` at 16384, TCP Fast Open, `tcp_tw_reuse`, `tcp_slow_start_after_idle=0`,
  `sched_autogroup_enabled=0`, `vm.vfs_cache_pressure=50`, `vm.max_map_count=262144`,
  `fs.inotify.max_user_watches=655360`, and `fs.inotify.max_user_instances=1280`). Each optional
  key is written only when its `/proc/sys` entry exists and is dropped if the kernel rejects it.
  When `tcp_bbr` loads and appears in `tcp_available_congestion_control`, it enables `bbr` (and
  `fq` when `sch_fq` is available) and persists the loaded module names in
  `/etc/modules-load.d/runner-center.conf`. When conntrack is loaded, it raises
  `net.netfilter.nf_conntrack_max` to 262144. The buffers, backlogs and limits above are floors: a
  host that already allows more keeps its own value.
- **Huge pages and CPU governor (`runner-center-host-tune.service`)**: applies
  `--transparent-hugepages`, `--hugepages-gib` (`GIB * 512` pages in
  `/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages`, independent of `default_hugepagesz`)
  and `--cpu-governor` at boot and on provisioning. Each stays as the host has it when its flag is
  unset. Firecracker does not ask for huge pages itself, so guest memory gets transparent huge pages
  only in `always` mode, which applies to every process on the host. Static huge pages need
  contiguous free memory: a host that has run for a while often cannot allocate them until a reboot.
- **Dedicated thin-pool block queues (`/etc/udev/rules.d/60-runner-center-storage.rules`)**: for
  `--data-device` and `--meta-device` (skipped for `--file-backed-pool`), resolves the backing
  block disks and sets `queue/scheduler` to `none` on NVMe or `mq-deadline` on non-rotational
  SATA/SCSI SSDs, `rq_affinity=2`, `add_random=0`, `read_ahead_kb=256`, and `nr_requests=1024`
  where the device accepts it. A higher `read_ahead_kb` or `nr_requests` the host already has stays.
- **Services and devmapper**: `runner-center-runtime.service` and `runner-center-containerd.service`
  run with `LimitMEMLOCK=infinity` (for `io_uring` and HugePages/KVM memory pinning) and
  `IOSchedulingClass=best-effort` (`IOSchedulingPriority=0`). `containerd.toml` enables
  `async_remove = true` so snapshot teardown does not hold the snapshotter lock during `dmsetup`
  removal while keeping `discard_blocks = false`.
- **Limit on `dmsetup` waits (`runner-center-udev-wait.timer`)**: `dmsetup` waits for udev to confirm
  each device change, and a lost confirmation would block every later snapshot. Every 30 seconds the
  timer ends a blocked wait that saw no activity for a minute, on the whole host. It logs each one:
  `journalctl -t runner-center-udev-wait`.

Log out and back in after the group change, then run `rc doctor`. The user-owned release binary is
only a socket client; the systemd service never executes files from `~/.runner-center`. Two operator
commands are worth knowing:

```bash
# after any host firewall change, and whenever readiness reports job-network-policy
sudo /usr/local/lib/runner-center/runner-center-runtime verify-network
# the full readiness report, one line per prerequisite
/usr/local/lib/runner-center/runner-center-runtime preflight
```

### Update the runtime

```bash
curl -fsSL https://<deployment>.convex.site/install | sudo bash -s -- --role worker-host --update --worker-user <account>
```

It replaces the runtime binary, its systemd unit, the CNI configuration and the job network policy,
and keeps every setting the host already has, drop-ins included. In order, it:

1. Renders the new policy and checks that this host's kernel and nftables can load it. A policy
   they refuse stops the update before anything changes.
2. Stops the account's Action Runner Agent, which waits for its running jobs. When that Agent is
   already stopped, it refuses while any Firecracker VM runs. Without a Worker account it refuses
   unless the runtime is stopped too, since it cannot tell whether an Agent is still claiming jobs.
3. Copies the installed files to `/usr/local/lib/runner-center/previous`, swaps in the new ones and
   restarts the runtime.
4. Runs `preflight`. If the runtime is not ready, it puts the previous files back.
5. Starts the Agent again, after a rollback too, and fails if the Agent does not come up. Only when
   the previous files cannot be put back do the runtime and the Agent stay stopped. The next
   `--update` for the account starts the Agent again.

From step 2 on, everything it prints also goes to `/run/runner-center-update.log`. A lost terminal
does not lose the report.

It does not change the thin-pool, containerd, Firecracker, the guest kernel or the host tuning.
Re-provision for those.

### Re-provision a live Worker

Re-running the `worker-host` role without `--update`, or the provisioner, on a live Worker refuses while any Firecracker VM runs on the
host. That includes the idle warm VMs the runtime keeps parked for the next job, so a Worker with no
jobs still refuses. Provisioning reloads the job network policy and restarts the runtime, which
would end those VMs. Drain first, as the refusal lists:

1. Wait until the dashboard's Attempts page shows nothing running on the Worker. For a Profile's
   only Worker, follow [take the only Worker out of service](runbooks/take-the-only-worker-away.md).
2. `sudo systemctl stop runner-center-runtime`, which ends the idle warm VMs.
3. `pgrep -x firecracker` must print nothing. Then re-run.

`deploy/provision-firecracker-host.sh --force-network-reload` provisions anyway, and every running
job ends when it restarts the runtime. The `worker-host` role has no such option.

### Old Image Releases

Each repin pulls a new Image Release into the runtime's containerd, about 10 GiB unpacked for the
full image. Once an hour, after a readiness pass, the Agent sends the runtime the Image Releases
of this Worker's Firecracker Profiles. The runtime keeps those, its warm pools' and the other
one a VM booted from most recently, so a rollback to the previous release needs no pull, and
deletes the rest. Each boot stamps `erainfra.io/last-used` on the image record. An image no VM
booted counts from its pull, so a canary candidate pulled after the release the other Profiles ran
does not take the rollback slot. It logs each
deletion as `deleted an Image Release no Profile uses`. A running Attempt or parked guest holds
a containerd lease on its own snapshot, so deleting its image's name never breaks it.
`runner-center-runtime prune-images` does the same by hand; it reads the Image Releases to keep
as a JSON array on stdin and refuses an empty one.

### Start budget

Every guest on a Worker shares its disk. ubuntu0's thin pool sits on a RAID1 of two SATA SSDs
behind a RAID controller with write-through cache. Six Attempts starting together there held the
host's I/O stall (io "some") at 40 to 60% for minutes, and every job on the Worker slowed. The
runtime therefore holds the head of the line in `Start`, warm claims included, while either limit
is reached:

- **The start window**: how many Attempts may be in their first `START_WINDOW_S` at once. The
  runtime learns it the way TCP learns its congestion window. It opens at `MAX_STARTING`. It halves
  when the stall share reaches `IO_PRESSURE_LIMIT`, at most once per start window. It grows by one
  each time an Attempt finishes its start window with no congestion seen since it was admitted.
  It reopens at `MAX_STARTING` once nothing is starting and a start window has passed since the
  runtime last observed congestion. An idle runtime measures only when the Agent reads its state,
  every 30 seconds.
  On a disk with headroom a burst of up to `MAX_STARTING` starts at once.
- **I/O pressure**: the io "some" stall share of two cgroups added up: the runtime's, which holds its
  guests, and containerd's, which pulls and unpacks images. It is measured from the kernel's
  cumulative stall counter (`total=` in each cgroup's `io.pressure`) between readings at least a
  second apart. Other work on the host does not count until it stalls one of these. Without the
  unified cgroup hierarchy the runtime falls back to `/proc/pressure/io`. The kernel's
  avg10 trails a burst by about ten seconds, so the runtime uses it only when it has no reading
  from the last ten seconds to measure against.

| Setting (`ERAINFRA_` or `RC_`) | Default | Meaning                                                              |
| ------------------------------ | ------- | -------------------------------------------------------------------- |
| `MAX_STARTING`                 | 8       | Largest start window, the one used while the disk is quiet           |
| `START_WINDOW_S`               | 60      | Seconds an admitted Attempt counts as starting                       |
| `IO_PRESSURE_LIMIT`            | 30      | Stall percentage at or above which starts wait and the window halves |
| `MAX_START_HOLD_S`             | 120     | Longest wait; the Attempt then starts anyway                         |

Attempts start in arrival order. A 0 turns that limit off. Set them on
`runner-center-runtime.service` and restart it. The wait counts against `RC_BOOT_TIMEOUT_S`
(300 seconds), so keep `MAX_START_HOLD_S` well below it. The runtime logs each hold as
`held Attempt for the start budget`. `runner-center-runtime admission` prints the current state:
`maxStarting` is the start window now and `ioSomeAvg10` the stall share last measured. The Agent
forwards it every 30 seconds; [workflows](workflows.md#fall-back-to-github-hosted-runners)
says when `/runs-on` answers the fallback because of it.

Until 2026-11-16 the window was a fixed 2 per 60 seconds. After guests began keeping job writes in
memory ([Guest writeback](#guest-writeback)) that held 329 of 338 Attempts on ubuntu0 for
`starting` while io "some" averaged 3.7%, and the wait from claim to job start had a median of
61 seconds against a median job of 74 seconds.

EraInfra does not silently create or wipe a dedicated thin-pool device: selecting that device
is an explicit operator storage decision, and the provisioner destroys only the devices you name.
The official Fireactions installation guide remains a compatible reference for the same components.

### Overcommit a Worker

Guests may reserve 90% of a Worker's CPUs and memory. Most jobs use far less than their Profile, so
a Worker can be full on paper while half its CPUs are idle. An admin can raise the limit per Worker:

```bash
cd packages/backend
npx convex run --prod machines:setOvercommit '{"name":"worker-01","factor":1.4}'
```

The factor is between 1 and 2, with at most two decimals, and applies to CPUs and memory together. 1 turns it off, which is the
default. It covers Firecracker guests only: a Docker Attempt is placed as if the factor were 1. On a
Worker that serves both, overcommitted guests compete for the CPUs of its Docker Attempts. A guest
that takes the whole host still runs alone, and warm pools must fit the plain 90%. The Worker's slot
limit and each Profile's `maxRunners` still apply, so raise those as well.

Choose the factor from measurements, not from the average alone. Add up `cpuP95Vcpus` and
`memoryPeakBytes` of the guests that ran together in the busiest minutes, scale them by the factor,
and leave room for the host's own processes. A guest keeps the memory it has touched until it ends.
If the host runs out of memory, the kernel stops a process to free some. That is likely a guest, whose
job then fails, but it can be a host service.

Lowering the factor stops no running guest. New Attempts wait until enough guests have ended. Set the
factor to 1 before you roll the control plane back to a release without this command: the older
functions ignore the stored factor, and no command there can clear it.

### Guest writeback

A guest's root drive is a snapshot the runtime deletes when the Attempt ends, so the guest keeps
a job's writes in memory instead of sending them to the shared disk. `runner-center-guest` sets
`vm.dirty_background_ratio=50`, `vm.dirty_ratio=80`, `vm.dirty_expire_centisecs=360000` and
`vm.dirty_writeback_centisecs=6000` at boot. When the runner exits, it resets the VM without the
sync and unmount. On ubuntu0 a job writing about 2.5 GiB of small files sent 102 MiB to its drive
instead of 9015 MiB, and the host's io "some" stayed under 5% instead of reaching 42%
([#351](https://github.com/Fanzzzd/erainfra/pull/351)). Memory pressure still writes pages back,
so a job that writes more than the guest's memory holds runs as before; nothing caps its space.
A job that calls `sync` pays for its own dirty pages.

## macOS Worker prerequisites

```bash
brew install cirruslabs/cli/tart cirruslabs/cli/sshpass
```

The Worker pulls the digest-pinned Tart base before it reports ready. Every job clones it with
copy-on-write, pins the attested guest SSH host key, streams a checksum-verified runner tarball into
the guest, and deletes the VM on exit, timeout, signal, or cancellation. The default two-slot limit
matches Apple's macOS virtualization license constraint. Host-key pinning prefers out-of-band
attestation over Tart's guest-agent vsock; if that channel does not answer and this Image Release has
no earlier pin, the first connection uses trust on first use (`accept-new`) and saves the presented
key, so later runs are strict. That fallback exposes only the first boot to a local attacker on the
Tart bridge and is not used when an earlier pin is available. An attacker present on that first boot
can poison the persisted pin, and later strict checks do not authenticate it; verify the file under
`~/.runner-center/known_hosts.d` through a trusted guest console or working vsock, and if it is wrong,
restore attestation, remove the pin, and rerun the job to enroll the attested key.

## Windows Worker prerequisites

Windows cannot run the bash installer, so the same command comes from `/install.ps1` instead. The
dashboard's OS toggle renders it; run it on an x64 Windows Server host:

```powershell
& ([scriptblock]::Create((irm https://<site>/install.ps1))) -Role worker -Token rcreg_xxx
```

`-Role worker` is explicit because that URL also serves the Node installer and defaults to it. The
supply chain is the bash installer's, unchanged: the pinned `erainfra-agent-<version>.tar.gz`, its
published SHA-256, and this deployment's own pin as the trust root. An archive that matches the
release but not the pin is refused and nothing is installed. `npm ci` runs against the lockfile the
release shipped; nothing is compiled on the machine.

A fresh Windows Server has no Node.js, so the installer fetches the official Node 22 `win-x64`
build from nodejs.org and verifies it against nodejs.org's own `SHASUMS256.txt` before running it.
This is the same source and the same check the POSIX installer already uses when a host has no runtime.
Everything lands under `%USERPROFILE%\.runner-center`, which is the `ERAINFRA_HOME` (or `RC_HOME`) the Hyper-V
provisioner and `build-image.ps1` already default to. `-Update`, `-Version`, `-Sha256`,
`-ReadyTimeout`, and rollback through `agent.previous` work as they do on POSIX, including the
Profile readiness check described under
[Updates roll back on their own](#updates-roll-back-on-their-own). `rc.ps1` under
`%USERPROFILE%\.runner-center\bin` is the `rc` equivalent.

Persistence is a Scheduled Task registered **for the installing account, at logon**, not a Windows
service. The task runs as the account whose `%USERPROFILE%` holds `RC_HOME` and the images. The
cost is that the Worker starts at logon: on a dedicated Worker box, enable automatic logon.

`build-image.ps1` stores the guest credential machine-scope DPAPI in `<name>.cred.json`, ACLed to
SYSTEM and Administrators, so the agent does not have to run as the account that built the image
(#89). An image built before that change carries a user-scope `<name>.cred.xml`; `provision-win.ps1`
and the readiness probe still read it, and readiness decrypts it as the agent's own account so a
credential written by a different account fails there with its true cause. Rebuild the image to get
the machine-scope file.

Hyper-V and its PowerShell module have to be enabled, and a parent VHDX has to exist under
`%RC_HOME%\images\<name>.vhdx`; `provisioners/build-image.ps1` produces one. The control plane
advertises a Hyper-V Profile ready once the Worker's readiness probe has proved the module, the VM
switch, the parent VHDX and the guest credential; a Worker missing any of them enrols and reports the
failed check but is not scheduled onto.
