# @erainfra/agent

## 0.2.0-rc.32

No changes in this release.

## 0.2.0-rc.31

### Minor Changes

- [#430](https://github.com/Fanzzzd/erainfra/pull/430) [`a1fe8da`](https://github.com/Fanzzzd/erainfra/commit/a1fe8dac8dbf4ad7145e7470532555b9d228b76f) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - An admin can let a Worker's Firecracker guests reserve more than 90% of its CPUs and memory with `machines:setOvercommit`. The default does not change. On ubuntu0, guests that reserved 53 or more vCPUs used 24 on average, and jobs then went to the slower hosted fallback. The Action Runner Agent no longer holds a CPU range for a Firecracker guest: the guest was never pinned to it, and an Attempt could fail with `CoreExhaustedError` after the control plane had placed it.

## 0.2.0-rc.30

### Patch Changes

- [#426](https://github.com/Fanzzzd/erainfra/pull/426) [`fe24995`](https://github.com/Fanzzzd/erainfra/commit/fe2499574641fc6d85ad7225cda85f93d903e625) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A Worker keeps taking jobs for a ready Profile while it checks that Profile again, and prepares a new Image Release at once when it is pinned during a check. On a Docker Worker, a readiness probe no longer holds cores an Attempt needs, and an Attempt ends when the docker client exits before it reads the job's configuration.

- [#425](https://github.com/Fanzzzd/erainfra/pull/425) [`0cf673f`](https://github.com/Fanzzzd/erainfra/commit/0cf673fe17bc7ea53724dc22c0278112fa050c7f) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A Worker whose containerd stops answering no longer keeps taking jobs. The runtime waited without a limit for containerd to make a guest's root snapshot; it now gives up after 2 minutes and fails its `containerd-snapshotter` check until containerd answers. The Action Runner Agent checks readiness again as soon as a Firecracker Attempt fails, not at the next check up to 6 hours later. Independently, the control plane stops choosing a Worker on which Firecracker Attempts have been waiting or failing for more than 7 minutes with none started, so `/runs-on` answers the fallback, and stranded job recovery treats that Worker as gone. On 2026-12-26 a hung `dmsetup` stopped every start on ubuntu0 while the Worker still reported ready.

## 0.2.0-rc.29

### Patch Changes

- [#416](https://github.com/Fanzzzd/erainfra/pull/416) [`72b257b`](https://github.com/Fanzzzd/erainfra/commit/72b257b81b520f06de3388ec375d96fcf8591d86) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The Windows image builder installs Node.js 24.24.0, the security release of 2026-12-07.

## 0.2.0-rc.28

No changes in this release.

## 0.2.0-rc.27

### Minor Changes

- [#411](https://github.com/Fanzzzd/erainfra/pull/411) [`df00d41`](https://github.com/Fanzzzd/erainfra/commit/df00d41003112c506c81bab9b89bd7ea089bb8b6) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Worker, Node and controller operations run in parallel where they are independent: readiness probes, mesh reconciliation and scale-up. The Docker executor assigns each job CPUs from one NUMA node and keeps hyperthread pairs together. Node mesh changes revoke removed gateway routes before they apply.

## 0.2.0-rc.26

No changes in this release.

## 0.2.0-rc.25

No changes in this release.

## 0.2.0-rc.24

No changes in this release.

## 0.2.0-rc.23

### Patch Changes

- [#374](https://github.com/Fanzzzd/erainfra/pull/374) [`523e587`](https://github.com/Fanzzzd/erainfra/commit/523e5870f1e4592f2573f010e26c3075c406d50f) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A Profile with `warmPool: 0` is ready again. In v0.2.0-rc.22 the runtime's `prepare` printed `"healthy": false` with no detail for every Profile without a warm pool, and the Action Runner Agent marked those Profiles degraded, so they took no jobs. The runtime now reports such a Profile healthy, and a failed `prepare` says why in `detail`. The Agent also accepts the rc.22 output for a target of zero, so a new Agent works with the rc.22 runtime. A warm-pool error the runtime records still fails readiness.

## 0.2.0-rc.22

### Patch Changes

- [#368](https://github.com/Fanzzzd/erainfra/pull/368) [`aa8534e`](https://github.com/Fanzzzd/erainfra/commit/aa8534ede2e4e1998faa880c70bb508d8442a5ed) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Placement no longer charges a guest twice for thin-pool space it already wrote. A Worker now reports `storage.poolReserveUsedMiB`: how much of their reserves the guests live at the pool sample had already written, at most one reserve each. Placement admits while `poolFreeMiB + poolReserveUsedMiB >= poolReserveMiB * guests`. Before, a sample taken while guests ran lowered a Worker's disk capacity until its next readiness report, up to 6 hours later for a Profile without a warm pool. A runtime that does not report the field gets no credit, which is the old rule. Deploy the control plane before rolling out this runtime: an older control plane rejects readiness that carries the new field.

- [#369](https://github.com/Fanzzzd/erainfra/pull/369) [`3785b21`](https://github.com/Fanzzzd/erainfra/commit/3785b21dbb30e6683be381c43b820f70c070a285) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A Firecracker Profile whose `warmPool` was lowered below the number of running warm jobs now stays ready while the pool drains. The Action Runner Agent and the control plane used to mark it failed until enough jobs finished. A pool short of its target still fails readiness, and so does a pool the runtime reports unhealthy, such as one whose replacement guest failed to boot.

## 0.2.0-rc.21

### Patch Changes

- [#362](https://github.com/Fanzzzd/erainfra/pull/362) [`cb38ae4`](https://github.com/Fanzzzd/erainfra/commit/cb38ae4d6a7817bda6391d594457aad7d8508a0b) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The Action Runner Agent's warm-pool capacity check now uses the same CPU and memory envelope as placement, including the whole-host exception: a warm guest that needs all of a Worker's CPUs or memory is measured against the whole host instead of 90%. Before, a Worker sized exactly for its warm pool passed placement but failed the warm-pool check. `testdata/host-envelope-cases.json` owns the rule, and both test suites run its cases.

- [#362](https://github.com/Fanzzzd/erainfra/pull/362) [`cb38ae4`](https://github.com/Fanzzzd/erainfra/commit/cb38ae4d6a7817bda6391d594457aad7d8508a0b) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - A Worker now reports the thin-pool reserve it enforces for each guest as `storage.poolReserveMiB`, and placement uses that value. Before, the control plane hard-coded 8 GiB, so changing `RC_MIN_POOL_FREE_MIB` on a Worker changed its own preflight and warm-pool checks but not placement. A runtime that does not report the field is still placed against 8 GiB. Deploy the control plane before rolling out this runtime: an older control plane rejects readiness that carries the new field.

## 0.2.0-rc.20

### Minor Changes

- [#350](https://github.com/Fanzzzd/erainfra/pull/350) [`6130f39`](https://github.com/Fanzzzd/erainfra/commit/6130f390d4406db4aeddeedbd2a1196a70428db4) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The retired Hub leaves the product (ADR 0020). The Infra Agent drops its Hub mode (`connect`) and its dumbpipe links, and runs only `connect-convex`. `/install --role node` installs only Convex mode and refuses `--token`, `--hub` and `--name`, and `/install.ps1` has no Node role. `erainfra nodes list` loses its TRANSPORT column, and the `hub` App status and the `legacy` link transport are gone. The Hub, its web UI, the `portless` CLI and the Hub-era installers are no longer built. To run a Hub again, use the `v0.2.0-rc.19` release.

### Patch Changes

- [#347](https://github.com/Fanzzzd/erainfra/pull/347) [`90c88a1`](https://github.com/Fanzzzd/erainfra/commit/90c88a1ddd16875b121a8958a5b5535a6b00479a) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The Action Runner Agent no longer subscribes to `agentApi:pendingCommands` or calls `agentApi:claim` and `agentApi:report`. Those served the pre-Profile webhook job path, which has created no command in production. It still sends `agentApi:heartbeat`.

## 0.2.0-rc.19

### Patch Changes

- [#337](https://github.com/Fanzzzd/erainfra/pull/337) [`7f3f275`](https://github.com/Fanzzzd/erainfra/commit/7f3f2756df008fcc6a31d5bdeb8192c009ecb724) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The runtime deletes Image Releases no Profile of its Worker uses. Once an hour the Agent sends the Image Releases of its Firecracker Profiles; the runtime keeps those, its warm pools' and the newest other one, and deletes the rest. ubuntu0 held seven, about 10 GiB each unpacked, with every Profile on one. `runner-center-runtime prune-images` runs it by hand.

## 0.2.0-rc.18

### Patch Changes

- [#330](https://github.com/Fanzzzd/erainfra/pull/330) [`874c13b`](https://github.com/Fanzzzd/erainfra/commit/874c13bf19beca8f6cfb1f640328f4487fbe7b8f) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Guests and Docker job containers ask the resolver with `options edns0 timeout:1 attempts:3`. glibc waits 5 s for a lost DNS answer by default, and the resolvers sit across the Worker's uplink. On ubuntu0, 2 of 360 sampled lookups to github.com took 5 s; with this change a lost answer costs 1 s. `testdata/resolver-options.json` holds the option list, and the Go and TypeScript tests both read it.

- [#333](https://github.com/Fanzzzd/erainfra/pull/333) [`cf3d1cb`](https://github.com/Fanzzzd/erainfra/commit/cf3d1cb34ab87aba4d1643035539922538b53c1d) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Firecracker Workers space Attempt starts out within a start budget. The runtime holds a start, warm claims included, while two Attempts are still in their first 60 seconds or the host's I/O pressure (io "some" avg10) is at 30% or more, for at most 120 seconds, in arrival order. The Agent forwards the state in its heartbeat, and `/runs-on` answers the fallback with reason `over-start-budget` while every ready Worker is over budget. On ubuntu0, six Attempts starting together held I/O stall at 40 to 60% for minutes and slowed tests on every job. `ERAINFRA_MAX_STARTING`, `ERAINFRA_START_WINDOW_S`, `ERAINFRA_IO_PRESSURE_LIMIT` and `ERAINFRA_MAX_START_HOLD_S` change the limits; `docs/workers.md` has the details. Deploy the control plane before the Agent. An older control plane rejects the new heartbeat field; the Agent then retries without it.

## 0.2.0-rc.17

No changes in this release.

## 0.2.0-rc.16

### Patch Changes

- [#301](https://github.com/Fanzzzd/erainfra/pull/301) [`9538ddc`](https://github.com/Fanzzzd/erainfra/commit/9538ddce10f521c6dad33826f5ad7f1b2fb7c5b5) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Setup and readiness messages, and the dashboard's alert and metrics notes, now point to the current docs pages instead of README sections that moved to `docs/`.

- [#294](https://github.com/Fanzzzd/erainfra/pull/294) [`98ab6f3`](https://github.com/Fanzzzd/erainfra/commit/98ab6f319fce4a220374e034729f06e1a60997b9) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Each Infra Agent log line now names its level (`INFO`, `WARN` or `ERROR`) between the timestamp and the message. The message text is unchanged, so a `journalctl | grep` for a message still matches.
