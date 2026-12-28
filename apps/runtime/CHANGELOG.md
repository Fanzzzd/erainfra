# @erainfra/runtime

## 0.2.0-rc.32

### Minor Changes

- [#436](https://github.com/Fanzzzd/erainfra/pull/436) [`afa8742`](https://github.com/Fanzzzd/erainfra/commit/afa8742201a59f4c3c0b084c09724c202e5a126c) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A git seed saved after a depth-limited checkout holds only the tip of the default branch, not the tip of every branch. A repository with many branches gets a smaller seed, so its checkouts wait less for the import. This runs in the guest, so it needs a new Image Release.

### Patch Changes

- [#438](https://github.com/Fanzzzd/erainfra/pull/438) [`9fcd0c3`](https://github.com/Fanzzzd/erainfra/commit/9fcd0c39df502cfaf62796a482f2ab27f9209202) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Guests mount their root filesystem with `noauto_da_alloc`. ext4 otherwise flushes a file that replaces another by rename, or is rewritten after a truncate. On ubuntu0 a guest wrote 32 MiB instead of 96 to its disk from the start of a job through a checkout, cache restore and `pnpm install`; the install took the same time.

## 0.2.0-rc.31

### Minor Changes

- [#434](https://github.com/Fanzzzd/erainfra/pull/434) [`48a16fd`](https://github.com/Fanzzzd/erainfra/commit/48a16fd249f0343f674d48928ae4f4804fb6ebae) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A checkout through the git mirror no longer imports the repository's history. After a depth-limited checkout, the default of `actions/checkout`, the guest saves a seed with the tip of every branch only, so later jobs restore it in a fraction of the time. A `fetch-depth: 0` job still saves and uses whole history. It takes effect with the next Image Release, and a seed with history is replaced once it is a day old.

## 0.2.0-rc.30

### Minor Changes

- [#423](https://github.com/Fanzzzd/erainfra/pull/423) [`a308198`](https://github.com/Fanzzzd/erainfra/commit/a308198997b797d5f313d0855f57b142479499b7) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A newly provisioned Firecracker Worker boots guest kernel 6.1.188 instead of 6.1.141. It provides `/dev/fuse` and `/dev/net/tun`, so jobs can mount an AppImage or sshfs and open a VPN tunnel. An existing Worker keeps its old kernel until you drain it and run its host provisioner in full; `--update` does not change the guest kernel.

### Patch Changes

- [#428](https://github.com/Fanzzzd/erainfra/pull/428) [`10ca81d`](https://github.com/Fanzzzd/erainfra/commit/10ca81decdd775b2ad2f5f052e3384aa7707a8e4) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Stopping a `turbo` or `go` process in the middle of a cache request no longer switches the job's build cache off for up to 30 seconds. The proxy in the guest took the dropped request for a cache service that is down. A client that waited more than a second still counts as a sign of a service that hangs.

- [#427](https://github.com/Fanzzzd/erainfra/pull/427) [`1c6d6c8`](https://github.com/Fanzzzd/erainfra/commit/1c6d6c848353b1a82d3ee0ee208bb5a92da1f55b) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - An Experiment whose command a signal ended, such as the guest's out-of-memory killer, reports 128 plus the signal number (137 for SIGKILL). It used to end with exit code 1 and `Experiment returned an invalid exit code marker`. The fix is in the guest, so it needs an Image Release built from this version.

- [#426](https://github.com/Fanzzzd/erainfra/pull/426) [`fe24995`](https://github.com/Fanzzzd/erainfra/commit/fe2499574641fc6d85ad7225cda85f93d903e625) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A guest that ends during another guest's preflight no longer fails that Attempt as leaked network state. A guest that is slow to stop no longer keeps its containerd lease, which held its disk space until the next recovery.

- [#427](https://github.com/Fanzzzd/erainfra/pull/427) [`1c6d6c8`](https://github.com/Fanzzzd/erainfra/commit/1c6d6c848353b1a82d3ee0ee208bb5a92da1f55b) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Test reports keep two tests apart when their names or suites share their first 512 bytes. They were counted as one test, so a real failure beside a pass showed as flaky. The ids of tests whose name and suite are both at most 512 bytes do not change. A longer one gets a new id once: its earlier rows stay under the old id until the 30-day retention removes them, and its flaky count starts again. The guest writes the report, so this needs an Image Release built from this version.

- [#425](https://github.com/Fanzzzd/erainfra/pull/425) [`0cf673f`](https://github.com/Fanzzzd/erainfra/commit/0cf673fe17bc7ea53724dc22c0278112fa050c7f) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A Worker whose containerd stops answering no longer keeps taking jobs. The runtime waited without a limit for containerd to make a guest's root snapshot; it now gives up after 2 minutes and fails its `containerd-snapshotter` check until containerd answers. The Action Runner Agent checks readiness again as soon as a Firecracker Attempt fails, not at the next check up to 6 hours later. Independently, the control plane stops choosing a Worker on which Firecracker Attempts have been waiting or failing for more than 7 minutes with none started, so `/runs-on` answers the fallback, and stranded job recovery treats that Worker as gone. On 2026-12-26 a hung `dmsetup` stopped every start on ubuntu0 while the Worker still reported ready.

## 0.2.0-rc.29

### Patch Changes

- [#418](https://github.com/Fanzzzd/erainfra/pull/418) [`2d94c83`](https://github.com/Fanzzzd/erainfra/commit/2d94c83aab77bd1dfbb48e1ef29026c6ddea6583) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The start budget measures I/O pressure from the cgroups of the runtime and containerd, so only stalls of guests and image work hold new starts. Work on other disks of the host no longer does.

- [#417](https://github.com/Fanzzzd/erainfra/pull/417) [`87acbff`](https://github.com/Fanzzzd/erainfra/commit/87acbff80ed3a0b68d93f8d0698bc0960d7a119e) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The start window reopens in full once nothing is starting and the disk has stayed quiet. One busy burst no longer makes later bursts start one at a time.

## 0.2.0-rc.28

### Patch Changes

- [#414](https://github.com/Fanzzzd/erainfra/pull/414) [`0650b28`](https://github.com/Fanzzzd/erainfra/commit/0650b28774a913f4c49380b2cc448c459dd56760) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Guests are no longer pinned to CPUs, and no longer see SMT siblings. v0.2.0-rc.27 pinned a guest to its own hyperthread siblings whenever one NUMA node had enough free CPUs, so a 4 vCPU guest ran on two physical cores while the rest of the host idled. On ubuntu0 (32 cores, 64 threads) four pinned processes signed 9100 RSA-2048 signatures a second against 14300 unpinned, and payable's test shards used 60% more CPU time. The host scheduler places vCPU threads again, as it did up to v0.2.0-rc.26.

## 0.2.0-rc.27

### Minor Changes

- [#411](https://github.com/Fanzzzd/erainfra/pull/411) [`df00d41`](https://github.com/Fanzzzd/erainfra/commit/df00d41003112c506c81bab9b89bd7ea089bb8b6) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The cache service answers misses, batch queries and Go cache requests with parallel store calls, and shares one store read between concurrent requests for the same entry.

- [#411](https://github.com/Fanzzzd/erainfra/pull/411) [`df00d41`](https://github.com/Fanzzzd/erainfra/commit/df00d41003112c506c81bab9b89bd7ea089bb8b6) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The runtime can back guest memory with 2 MiB huge pages (`RC_HUGEPAGES=auto|2m|off`), places each guest on one NUMA node and on whole physical cores where they are free, and gives guests a VirtIO entropy device. The host provisioner tunes the network, memory and thin-pool device queues, and takes `--transparent-hugepages`, `--hugepages-gib` and `--cpu-governor`; each leaves the host as it is when unset. Without `--hugepages-gib` no memory is reserved. `--uninstall` removes every setting it wrote.

- [#411](https://github.com/Fanzzzd/erainfra/pull/411) [`df00d41`](https://github.com/Fanzzzd/erainfra/commit/df00d41003112c506c81bab9b89bd7ea089bb8b6) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A claimed warm guest starts its job sooner. The guest receives its claim within milliseconds, adds the cache proxy's certificate to the trust store directly instead of running `update-ca-certificates`, and runs its independent setup steps in parallel.

- [#411](https://github.com/Fanzzzd/erainfra/pull/411) [`df00d41`](https://github.com/Fanzzzd/erainfra/commit/df00d41003112c506c81bab9b89bd7ea089bb8b6) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - `/install --role worker-host --update` replaces the Firecracker runtime on a provisioned Worker in one command. It checks the new network policy against the host first, waits for running jobs, keeps every host setting, and rolls back a runtime that fails readiness. Re-provisioning a host also skips CNI plugins that are already at the pinned version.

### Patch Changes

- [#411](https://github.com/Fanzzzd/erainfra/pull/411) [`df00d41`](https://github.com/Fanzzzd/erainfra/commit/df00d41003112c506c81bab9b89bd7ea089bb8b6) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - EraInfra builds with Go 1.27.5 and `golang.org/x/net` 0.64.0, and the Node mesh updates `curve25519-dalek`, `serde_json` and `url`. These releases fix published security advisories in the versions used before.

## 0.2.0-rc.26

### Patch Changes

- [#394](https://github.com/Fanzzzd/erainfra/pull/394) [`16ed499`](https://github.com/Fanzzzd/erainfra/commit/16ed4993889e4cbfc0ad75ef3343a78b30feee85) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The start budget learns how many Attempts may start at once instead of allowing a fixed 2 per 60 seconds. The window opens at `MAX_STARTING` (now 8), halves when the host's I/O stall reaches `IO_PRESSURE_LIMIT` (at most once per start window), and grows by one for each start window that ends with no congestion. The stall is now measured from the kernel's cumulative counter between readings a second or more apart, so a burst's end shows within a second or two instead of the ten seconds avg10 trails by. On ubuntu0 the fixed window held 329 of 338 Attempts while io "some" averaged 3.7%, for a median wait of 61 seconds before each job. The state the Agent forwards keeps its shape: `maxStarting` reports the current window and `ioSomeAvg10` the measured stall.

- [#390](https://github.com/Fanzzzd/erainfra/pull/390) [`257b4ec`](https://github.com/Fanzzzd/erainfra/commit/257b4ec00525ab2bece2c5740b9356cd4d702562) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The runtime no longer logs the runner's diagnostic when the runner ran a job and exited 0. An ephemeral runner logs "SocketException (125): Operation canceled" as an error on every clean exit, so the line appeared on all 265 clean exits on ubuntu0 since 2026-11-15 and explained nothing. Unclean exits still log it.

## 0.2.0-rc.25

### Patch Changes

- [#386](https://github.com/Fanzzzd/erainfra/pull/386) [`0d88cda`](https://github.com/Fanzzzd/erainfra/commit/0d88cda2b4f47232bdb67afd99b3dcd22e844dae) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The warm-pool setup check no longer charges parked guests twice for thin-pool room. Their writes are already missing from the free space, so the check now credits them back before it requires a full reserve per target guest, as the control plane's placement rule does. The runtime knows how many guests are parked but not which live roots they own, so it credits the smallest writes among the live roots, which never exceeds what the parked guests wrote. The check can only pass more often than before.

## 0.2.0-rc.24

### Patch Changes

- [#378](https://github.com/Fanzzzd/erainfra/pull/378) [`1f54d55`](https://github.com/Fanzzzd/erainfra/commit/1f54d552867acc063c12519287564fb766a7da6e) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A Worker without `/etc/protocols` (no `netbase` package) is ready again. nft prints `meta l4proto { 6, 17 }` there instead of `{ tcp, udp }`, and the runtime's `job-network-policy` check failed readiness on `rc:record-flows`. The check now reads 6 and 17 as tcp and udp; any other number still fails. Worker-host provisioning now requires `iptables`, which the CNI plugins and guest address recovery use, instead of failing readiness after install.

## 0.2.0-rc.23

### Patch Changes

- [#374](https://github.com/Fanzzzd/erainfra/pull/374) [`523e587`](https://github.com/Fanzzzd/erainfra/commit/523e5870f1e4592f2573f010e26c3075c406d50f) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A Profile with `warmPool: 0` is ready again. In v0.2.0-rc.22 the runtime's `prepare` printed `"healthy": false` with no detail for every Profile without a warm pool, and the Action Runner Agent marked those Profiles degraded, so they took no jobs. The runtime now reports such a Profile healthy, and a failed `prepare` says why in `detail`. The Agent also accepts the rc.22 output for a target of zero, so a new Agent works with the rc.22 runtime. A warm-pool error the runtime records still fails readiness.

## 0.2.0-rc.22

### Patch Changes

- [#368](https://github.com/Fanzzzd/erainfra/pull/368) [`aa8534e`](https://github.com/Fanzzzd/erainfra/commit/aa8534ede2e4e1998faa880c70bb508d8442a5ed) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Placement no longer charges a guest twice for thin-pool space it already wrote. A Worker now reports `storage.poolReserveUsedMiB`: how much of their reserves the guests live at the pool sample had already written, at most one reserve each. Placement admits while `poolFreeMiB + poolReserveUsedMiB >= poolReserveMiB * guests`. Before, a sample taken while guests ran lowered a Worker's disk capacity until its next readiness report, up to 6 hours later for a Profile without a warm pool. A runtime that does not report the field gets no credit, which is the old rule. Deploy the control plane before rolling out this runtime: an older control plane rejects readiness that carries the new field.

- [#367](https://github.com/Fanzzzd/erainfra/pull/367) [`50b2488`](https://github.com/Fanzzzd/erainfra/commit/50b2488fae0e640ac66d6c38196c51ad41c61f81) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A job placed while its warm pool replaces a parked guest that exited now waits for the replacement instead of failing. If that replacement also exits before a job claims it, jobs fail until the next readiness check. Lowering `warmPool` below the number of running warm jobs no longer fails new jobs; they cold-boot while the pool drains. A job that reaches the runtime after it began shutting down now fails instead of cold-booting.

## 0.2.0-rc.21

### Patch Changes

- [#362](https://github.com/Fanzzzd/erainfra/pull/362) [`cb38ae4`](https://github.com/Fanzzzd/erainfra/commit/cb38ae4d6a7817bda6391d594457aad7d8508a0b) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A Worker now reports the thin-pool reserve it enforces for each guest as `storage.poolReserveMiB`, and placement uses that value. Before, the control plane hard-coded 8 GiB, so changing `RC_MIN_POOL_FREE_MIB` on a Worker changed its own preflight and warm-pool checks but not placement. A runtime that does not report the field is still placed against 8 GiB. Deploy the control plane before rolling out this runtime: an older control plane rejects readiness that carries the new field.

- [#361](https://github.com/Fanzzzd/erainfra/pull/361) [`e1731f4`](https://github.com/Fanzzzd/erainfra/commit/e1731f45def22c5dbda1c618e1a85bee50b1324a) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A job placed while its Profile's warm pool boots a replacement guest now waits for that guest. The runtime used to fail the job with `warm pool is unhealthy: warm pool owns N-1 of N microVMs`. A pool that has recorded a real failure still fails the job.

## 0.2.0-rc.20

### Minor Changes

- [#353](https://github.com/Fanzzzd/erainfra/pull/353) [`087d56e`](https://github.com/Fanzzzd/erainfra/commit/087d56e7719e62f4e8a38d7591ceed19ecca1be7) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The guest keeps a job's writes in memory (lazy writeback) and resets the VM without syncing, so a job no longer loads the Worker's shared disk with writes to a snapshot that is deleted after the Attempt.

### Patch Changes

- [#357](https://github.com/Fanzzzd/erainfra/pull/357) [`27df7a9`](https://github.com/Fanzzzd/erainfra/commit/27df7a920c1fc598fad72b433abea4dce0355cef) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Image Release pruning keeps the release a VM booted from most recently as the rollback, not the one pulled last.

## 0.2.0-rc.19

### Patch Changes

- [#337](https://github.com/Fanzzzd/erainfra/pull/337) [`7f3f275`](https://github.com/Fanzzzd/erainfra/commit/7f3f2756df008fcc6a31d5bdeb8192c009ecb724) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The runtime deletes Image Releases no Profile of its Worker uses. Once an hour the Agent sends the Image Releases of its Firecracker Profiles; the runtime keeps those, its warm pools' and the newest other one, and deletes the rest. ubuntu0 held seven, about 10 GiB each unpacked, with every Profile on one. `runner-center-runtime prune-images` runs it by hand.

- [#335](https://github.com/Fanzzzd/erainfra/pull/335) [`98fa05e`](https://github.com/Fanzzzd/erainfra/commit/98fa05ee1805550f6337fa0b082387361611d05a) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The runtime logs `held Attempt for the start budget` only for an Attempt that waited. It logged every start before, with `held=0s`.

## 0.2.0-rc.18

### Patch Changes

- [#330](https://github.com/Fanzzzd/erainfra/pull/330) [`874c13b`](https://github.com/Fanzzzd/erainfra/commit/874c13bf19beca8f6cfb1f640328f4487fbe7b8f) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Guests and Docker job containers ask the resolver with `options edns0 timeout:1 attempts:3`. glibc waits 5 s for a lost DNS answer by default, and the resolvers sit across the Worker's uplink. On ubuntu0, 2 of 360 sampled lookups to github.com took 5 s; with this change a lost answer costs 1 s. `testdata/resolver-options.json` holds the option list, and the Go and TypeScript tests both read it.

- [#333](https://github.com/Fanzzzd/erainfra/pull/333) [`cf3d1cb`](https://github.com/Fanzzzd/erainfra/commit/cf3d1cb34ab87aba4d1643035539922538b53c1d) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Firecracker Workers space Attempt starts out within a start budget. The runtime holds a start, warm claims included, while two Attempts are still in their first 60 seconds or the host's I/O pressure (io "some" avg10) is at 30% or more, for at most 120 seconds, in arrival order. The Agent forwards the state in its heartbeat, and `/runs-on` answers the fallback with reason `over-start-budget` while every ready Worker is over budget. On ubuntu0, six Attempts starting together held I/O stall at 40 to 60% for minutes and slowed tests on every job. `ERAINFRA_MAX_STARTING`, `ERAINFRA_START_WINDOW_S`, `ERAINFRA_IO_PRESSURE_LIMIT` and `ERAINFRA_MAX_START_HOLD_S` change the limits; `docs/workers.md` has the details. Deploy the control plane before the Agent. An older control plane rejects the new heartbeat field; the Agent then retries without it.

## 0.2.0-rc.17

### Patch Changes

- [#324](https://github.com/Fanzzzd/erainfra/pull/324) [`ee39c1c`](https://github.com/Fanzzzd/erainfra/commit/ee39c1c5833de876ba25093a9005af2074e20c0d) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Guests mount their root filesystem with `nobarrier,data=writeback,journal_async_commit,commit=30`, the root mount options of GitHub's hosted image. Our image dropped them together with GRUB. Each Attempt's root is a throwaway snapshot, so each small write saved also saves a 64 KiB copy-on-write or zeroing write in the Worker's thin pool. The image boot test now fails if the guest's root mount lacks any of them.

- [#323](https://github.com/Fanzzzd/erainfra/pull/323) [`3c87ca2`](https://github.com/Fanzzzd/erainfra/commit/3c87ca2b2b5d4acbbc36eef9fcc2dc5c91d173a2) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The thin pool now zeroes every new block. Before this change the pool was created with `skip_block_zeroing`, so a guest that wrote part of a fresh 64 KiB block could read the rest of it, which could hold an earlier Attempt's data. Host setup reloads an existing pool's table in place. A new readiness check, `snapshot-block-zeroing`, fails while the pool skips zeroing, and the control plane requires it on every Firecracker Worker. Update the runtime on each Worker before deploying the control plane, or Workers on an older runtime are refused.

## 0.2.0-rc.16

### Minor Changes

- [#316](https://github.com/Fanzzzd/erainfra/pull/316) [`1e4f95e`](https://github.com/Fanzzzd/erainfra/commit/1e4f95ed478055058dc1c2d112d7428d055d66da) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A save of a key another job is still uploading is skipped, as GitHub's own cache does. Before, a cold burst of jobs that all missed one key each uploaded the same bytes, and the newest commit won.

- [#306](https://github.com/Fanzzzd/erainfra/pull/306) [`da5ad28`](https://github.com/Fanzzzd/erainfra/commit/da5ad28abac6503cc92ea0da2eb0f0953986795d) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Firecracker guests can send apt's `http://` fetches through an apt mirror such as apt-cacher-ng. Set `RC_APT_MIRROR_URL=http://<host>:3142` on the runtime and allow the address in the egress list. A probe before each apt run sends apt direct when the mirror does not answer, so a mirror outage never fails a job. `https://` sources always go direct. See `docs/runbooks/operate-the-apt-mirror.md`.

### Patch Changes

- [#301](https://github.com/Fanzzzd/erainfra/pull/301) [`9538ddc`](https://github.com/Fanzzzd/erainfra/commit/9538ddce10f521c6dad33826f5ad7f1b2fb7c5b5) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Setup and readiness messages, and the dashboard's alert and metrics notes, now point to the current docs pages instead of README sections that moved to `docs/`.

- [#294](https://github.com/Fanzzzd/erainfra/pull/294) [`98ab6f3`](https://github.com/Fanzzzd/erainfra/commit/98ab6f319fce4a220374e034729f06e1a60997b9) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The Firecracker runtime's warnings in `journalctl -u runner-center-runtime` keep their `time=`, `level=` and `msg=` fields and their messages, but the level now reads `WARN` or `INFO` instead of `warning` or `info`, and the time carries milliseconds.
