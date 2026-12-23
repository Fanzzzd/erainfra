import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, it } from "node:test";

import {
  architectureMismatch,
  CHECK_HOST_SYSCTLS,
  CHECK_JOB_RESOURCE_VISIBILITY,
  HOST_SYSCTLS,
  type HostSysctl,
  hostSysctlReadiness,
  jobResourceVisibility,
  probeInvocation,
  readHostSysctls,
  type CoreLease,
  HEALTHY_READINESS_REFRESH_MS,
  parseRuntimeReport,
  parsePreparedRunnerVersion,
  parseWarmPoolStatus,
  PIDS_LIMIT,
  prepareProfile,
  profileEgressEnvironment,
  processBound,
  readinessRefreshDelay,
  UNHEALTHY_READINESS_REFRESH_MS,
  usableHostCapacity,
  WARM_POOL_READINESS_REFRESH_MS,
  warmPoolCapacityError,
  warmPoolOwnsTarget,
} from "../readiness.ts";

const DIGEST = `@sha256:${"a".repeat(64)}`;

describe("parseRuntimeReport", () => {
  it("reads the readiness document the privileged runtime writes", () => {
    const report = parseRuntimeReport(
      JSON.stringify({
        isolation: "firecracker-microvm",
        boundary: "guest-kernel",
        checks: [{ name: "kvm-device", passed: true, detail: "/dev/kvm" }],
        storage: { snapshotter: "devmapper", poolName: "runner-center-thinpool" },
        network: {
          policyName: "runner-center",
          policyHash: `sha256:${"b".repeat(64)}`,
        },
        cache: { scope: "immutable-image", sharedWritable: false },
      }),
    );
    assert.equal(report.boundary, "guest-kernel");
    assert.equal(report.checks?.[0]?.name, "kvm-device");
    assert.equal(report.storage?.poolName, "runner-center-thinpool");
    assert.equal(report.network?.policyHash, `sha256:${"b".repeat(64)}`);
    assert.equal(report.cache?.sharedWritable, false);
  });

  it("survives a runtime that printed nothing usable", () => {
    // A crashed or truncated runtime must not take the Worker down with it; the
    // caller reports a failed check instead.
    assert.deepEqual(parseRuntimeReport(""), {});
    assert.deepEqual(parseRuntimeReport("panic: runtime error"), {});
    assert.deepEqual(parseRuntimeReport("null"), {});
  });
});

describe("prepareProfile", () => {
  it("refuses a Profile whose image is not pinned by digest", async () => {
    const result = await prepareProfile({
      profile: "erainfra-4vcpu-ubuntu-2404",
      executor: "firecracker",
      imageRelease: "ghcr.io/fanzzzd/runner:latest",
      vcpus: 2,
      memoryMiB: 4096,
    });
    assert.equal(result.state, "failed");
    assert.match(result.state === "failed" ? result.error : "", /sha256 digest/);
    assert.ok(result.checks.some((check) => !check.passed));
  });

  it("never reports a guest-kernel boundary for the Docker executor", async () => {
    const result = await prepareProfile({
      profile: "erainfra-2vcpu-ubuntu-2404-docker",
      executor: "docker",
      // A digest that cannot be pulled: the point is the reported boundary, not
      // whether this host happens to have Docker.
      imageRelease: `ghcr.io/fanzzzd/does-not-exist${DIGEST}`,
      vcpus: 2,
      memoryMiB: 4096,
    });
    assert.equal(result.boundary, "shared-kernel");
    assert.equal(result.isolation, "docker-container");
    // Removing the Profile-wide pnpm volume is what makes this claim true.
    assert.equal(result.cacheSharedWritable, false);
    assert.equal(result.cacheScope, "immutable-image");
  });

  // Every Docker Attempt is pinned to its own disjoint core range, so a Profile
  // wider than the Worker is one no Attempt placed here could ever be given.
  // Refusing at run time forever is the alternative, and it is worse (#80).
  it("refuses a Docker Profile wider than the Worker's CPUs", async () => {
    const result = await prepareProfile(
      {
        profile: "erainfra-4vcpu-ubuntu-2404",
        executor: "docker",
        imageRelease: `ghcr.io/fanzzzd/runner${DIGEST}`,
        vcpus: 64,
        memoryMiB: 8192,
      },
      { hostCores: 8 },
    );

    assert.equal(result.state, "failed");
    assert.match(
      result.state === "failed" ? result.error : "",
      /8 CPUs but the Profile asks for 64/,
    );
    const check = result.checks.find((entry) => entry.name === "cpu-capacity");
    assert.equal(check?.passed, false);
    // Proved before the daemon and the image, neither of which can change it.
    assert.equal(result.checks.length, 1);
  });

  it("records the Profile fitting the Worker as a check of its own", async () => {
    const result = await prepareProfile(
      {
        profile: "erainfra-4vcpu-ubuntu-2404",
        executor: "docker",
        imageRelease: `ghcr.io/fanzzzd/does-not-exist${DIGEST}`,
        vcpus: 2,
        memoryMiB: 4096,
      },
      { hostCores: 8 },
    );

    const check = result.checks.find((entry) => entry.name === "cpu-capacity");
    assert.equal(check?.passed, true);
    assert.equal(check?.detail, "2 of 8 CPUs");
  });

  it("reports an unpinned Tart image as a failed readiness check", async () => {
    // The binary check still runs, but the mutable tag is never pulled.
    const previousTart = process.env.TART;
    process.env.TART = process.execPath;
    try {
      const result = await prepareProfile({
        profile: "erainfra-macos-15",
        executor: "tart",
        imageRelease: "ghcr.io/cirruslabs/macos-tahoe-base:latest",
        vcpus: 2,
        memoryMiB: 4096,
      });
      assert.equal(result.state, "failed");
      assert.match(result.state === "failed" ? result.error : "", /sha256 digest/);
      assert.deepEqual(result.checks, [
        { name: "tart-binary", passed: true, detail: process.version },
        {
          name: "image-release",
          passed: false,
          detail:
            "Image Release ghcr.io/cirruslabs/macos-tahoe-base:latest is not pinned by sha256 digest",
        },
      ]);
      assert.equal(result.isolation, "tart-vm");
      assert.equal(result.boundary, "guest-kernel");
    } finally {
      if (previousTart === undefined) delete process.env.TART;
      else process.env.TART = previousTart;
    }
  });

  it("lets a digest-pinned Tart image continue to host preflight", async () => {
    const previousTart = process.env.TART;
    process.env.TART = "/nonexistent/tart";
    try {
      const result = await prepareProfile({
        profile: "erainfra-macos-15",
        executor: "tart",
        imageRelease: `ghcr.io/cirruslabs/macos-sequoia-base${DIGEST}`,
        vcpus: 2,
        memoryMiB: 4096,
      });
      assert.equal(result.state, "failed");
      assert.doesNotMatch(result.state === "failed" ? result.error : "", /sha256 digest/);
      assert.ok(result.checks.some((check) => check.name === "tart-binary" && !check.passed));
    } finally {
      if (previousTart === undefined) delete process.env.TART;
      else process.env.TART = previousTart;
    }
  });

  it("fails Hyper-V readiness on a non-Windows host with a named check", async () => {
    // On a real Windows host the probe checks the Hyper-V module, the VM
    // switch, the parent VHDX and the machine-scope credential; this suite
    // runs on macOS/Linux CI, where readiness must still fail loudly instead
    // of pretending a Hyper-V Profile could run here.
    const result = await prepareProfile({
      profile: "erainfra-windows-2025",
      executor: "hyperv",
      imageRelease: "rc-win2025",
      vcpus: 2,
      memoryMiB: 4096,
    });
    assert.equal(result.state, "failed");
    assert.equal(result.isolation, "hyperv-vm");
    assert.equal(result.boundary, "guest-kernel");
    assert.ok(result.checks.some((check) => check.name === "hyperv-host" && !check.passed));
  });

  it("rejects a Hyper-V Image Release that is not a safe VHDX name", async () => {
    // The image name becomes %RC_HOME%\images\<name>.vhdx on the Worker; a
    // path-traversal name must die at readiness, not at provision time.
    const result = await prepareProfile({
      profile: "erainfra-windows-2025",
      executor: "hyperv",
      imageRelease: "..\\..\\evil",
      vcpus: 2,
      memoryMiB: 4096,
    });
    assert.equal(result.state, "failed");
    assert.ok(result.checks.some((check) => check.name === "parent-image" && !check.passed));
  });
});

const probe = (stdout: string, exitCode = 0, stderr = "") => ({ exitCode, stdout, stderr });

describe("job resource visibility", () => {
  const PROFILE = {
    profile: "erainfra-4vcpu-ubuntu-2404",
    executor: "docker" as const,
    imageRelease: `ghcr.io/fanzzzd/runner${DIGEST}`,
    vcpus: 8,
    memoryMiB: 8192,
  };
  const LEASE: CoreLease = { spec: "0-7", exclusive: true, release: () => {} };
  const GIB8 = String(8192 * 1024 * 1024);

  // The probe runs the limit flags a real Attempt gets, in the order
  // provision-docker.sh writes them, against the Profile's own image.
  it("starts the probe with the Attempt's own limit flags", () => {
    const args = probeInvocation(PROFILE, "8-15");
    const joined = args.join(" ");
    assert.match(joined, /--cpus 8 --cpuset-cpus 8-15 --memory 8192m --shm-size 4096m/);
    // The rlimits too (#96): a Docker that stops accepting one of these would
    // otherwise fail every Attempt at run time on a Profile already advertised
    // ready. The resolver flags are not here on purpose -- reaching a
    // nameserver is a network question, not a question about the job's size.
    assert.match(joined, /--pids-limit 4096/);
    assert.match(joined, /--ulimit core=0:0 --ulimit stack=16777216:-1/);
    assert.match(joined, /--ulimit nofile=65536:1048576 --ulimit memlock=8388608:8388608/);
    assert.match(joined, /--ulimit nproc=32768:32768/);
    assert.doesNotMatch(joined, /--dns/);
    assert.match(joined, /--env RC_VCPUS=8 --env RC_MEMORY_MIB=8192/);
    assert.match(joined, /--rm --pull=never/);
    assert.ok(args.includes(PROFILE.imageRelease));
    // A cpuset does not filter /proc/cpuinfo, so asserting on it would fail
    // forever; nproc is the affinity-derived count a cpuset actually corrects.
    assert.match(joined, /\$\(nproc\)/);
    assert.doesNotMatch(joined, /cpuinfo/);
    // cgroup v1 first: the production Workers are v1 hybrid and Docker uses
    // the v1 paths there.
    const v1 = joined.indexOf("/sys/fs/cgroup/memory/memory.limit_in_bytes");
    const v2 = joined.indexOf("/sys/fs/cgroup/memory.max");
    assert.ok(v1 > 0 && v2 > v1, "cgroup v2 is consulted before v1");
  });

  it("passes with the measured numbers in the detail, not a boolean", () => {
    const check = jobResourceVisibility(PROFILE, LEASE, probe(`8\n8\n8192\n${GIB8}\n`));
    assert.equal(check.name, CHECK_JOB_RESOURCE_VISIBILITY);
    assert.equal(check.passed, true);
    assert.match(check.detail ?? "", /nproc=8 on 0-7/);
    assert.match(check.detail ?? "", /RC_VCPUS=8, RC_MEMORY_MIB=8192, 8192 MiB enforced/);
  });

  // The regression this exists to catch: someone drops --cpuset-cpus and the
  // container goes back to reporting the Worker.
  it("fails when the container reports the host's core count", () => {
    const check = jobResourceVisibility(PROFILE, LEASE, probe(`64\n8\n8192\n${GIB8}\n`));
    assert.equal(check.passed, false);
    assert.match(check.detail ?? "", /reports 64 CPUs but the Profile grants 8/);
  });

  it("fails when the job's own limits are missing or wrong", () => {
    for (const stdout of [`8\nunset\nunset\n${GIB8}\n`, `8\n8\n4096\n${GIB8}\n`]) {
      const check = jobResourceVisibility(PROFILE, LEASE, probe(stdout));
      assert.equal(check.passed, false, stdout);
      assert.match(check.detail ?? "", /RC_VCPUS=|RC_MEMORY_MIB=/);
    }
  });

  // RC_MEMORY_MIB is the number a job has to trust, because free(1) will not
  // tell it. It is only worth trusting if the kernel enforces that number.
  it("fails when RC_MEMORY_MIB is not the limit the cgroup enforces", () => {
    const check = jobResourceVisibility(
      PROFILE,
      LEASE,
      probe(`8\n8\n8192\n${512 * 1024 * 1024}\n`),
    );
    assert.equal(check.passed, false);
    assert.match(check.detail ?? "", /enforces 512 MiB/);
  });

  it("tolerates a host whose memory cgroup cannot be read", () => {
    const check = jobResourceVisibility(PROFILE, LEASE, probe("8\n8\n8192\nunknown\n"));
    assert.equal(check.passed, true);
    assert.match(check.detail ?? "", /cgroup limit unreadable/);
  });

  it("reports a probe that could not run at all", () => {
    const check = jobResourceVisibility(PROFILE, LEASE, probe("", 125, "no such image"));
    assert.equal(check.passed, false);
    assert.match(check.detail ?? "", /exited 125: no such image/);
  });

  it("says so when the Worker was too busy to lend the probe a range", () => {
    const shared: CoreLease = { spec: "0-7", exclusive: false, release: () => {} };
    const check = jobResourceVisibility(PROFILE, shared, probe(`8\n8\n8192\n${GIB8}\n`));
    assert.match(check.detail ?? "", /shared: the Worker was busy/);
  });
});

describe("the process bound", () => {
  // The kernel derives RLIMIT_NPROC as RAM/256 KiB, which is four per MiB; that
  // is where ubuntu-latest's 63838 comes from on a 16 GiB runner. Applying it to
  // the Profile is what makes the bound scale with what the job was sold.
  it("is four per MiB of the Profile, as the kernel derives its own", () => {
    assert.equal(processBound(16384), 65536);
    assert.equal(processBound(8192), 32768);
  });

  // A small Profile must not land under the per-Attempt cgroup bound it exists
  // to backstop: RLIMIT_NPROC is counted per uid and shared with the other
  // Attempts on the Worker, so one saturating its own cgroup should not be what
  // fails its neighbours.
  it("never falls below four Attempts' worth of the cgroup bound", () => {
    assert.equal(processBound(2048), PIDS_LIMIT * 4);
    assert.equal(processBound(512), PIDS_LIMIT * 4);
  });
});

describe("architectureMismatch", () => {
  it("accepts a matching architecture in either vocabulary", () => {
    // Node says x64/arm64; docker image inspect says amd64/arm64.
    assert.equal(architectureMismatch("x64", "amd64"), null);
    assert.equal(architectureMismatch("arm64", "arm64"), null);
    // An architecture Node has no alias for still matches itself.
    assert.equal(architectureMismatch("riscv64", "riscv64"), null);
  });

  it("names both sides of a mismatch", () => {
    // docker pull of a wrong-architecture image succeeds with a warning and
    // the job fails at run time; readiness is where this must surface.
    const mismatch = architectureMismatch("arm64", "amd64");
    assert.ok(mismatch !== null);
    assert.match(mismatch, /arm64/);
    assert.match(mismatch, /amd64/);
  });
});

describe("warm pool readiness", () => {
  it("parses only non-negative integral pool accounting", () => {
    assert.deepEqual(parseWarmPoolStatus('{"target":2,"parked":1,"claimed":1,"healthy":true}'), {
      target: 2,
      parked: 1,
      claimed: 1,
    });
    assert.equal(parseWarmPoolStatus('{"target":2,"parked":-1,"claimed":3}'), undefined);
    assert.equal(parseWarmPoolStatus("not JSON"), undefined);
  });

  it("reads the image's runner version only when the runtime printed a valid one", () => {
    assert.equal(
      parsePreparedRunnerVersion('{"target":0,"parked":0,"claimed":0,"runnerVersion":"2.338.2"}'),
      "2.338.2",
    );
    // A runtime that predates the field, or an image that does not say.
    assert.equal(parsePreparedRunnerVersion('{"target":0,"parked":0,"claimed":0}'), undefined);
    assert.equal(parsePreparedRunnerVersion('{"runnerVersion":"latest"}'), undefined);
    assert.equal(parsePreparedRunnerVersion('{"runnerVersion":2}'), undefined);
    assert.equal(parsePreparedRunnerVersion("not JSON"), undefined);
  });

  it("rejects aggregate slot, CPU, and memory overcommit", () => {
    const profile = {
      profile: "warm",
      executor: "firecracker" as const,
      imageRelease: `ghcr.io/example/image${DIGEST}`,
      vcpus: 2,
      memoryMiB: 4096,
      warmPool: 2,
    };
    assert.match(warmPoolCapacityError([profile], 1, 8, 32_768) ?? "", /slots/);
    assert.match(warmPoolCapacityError([profile], 2, 2, 32_768) ?? "", /vCPUs/);
    assert.match(warmPoolCapacityError([profile], 2, 8, 4_096) ?? "", /MiB/);
    assert.equal(warmPoolCapacityError([profile], 2, 8, 32_768), undefined);
  });

  it("admits a warm guest sized exactly for the host, as placement does", () => {
    const whole = {
      profile: "whole-host",
      executor: "firecracker" as const,
      imageRelease: `ghcr.io/example/image${DIGEST}`,
      vcpus: 8,
      memoryMiB: 16_384,
      warmPool: 1,
    };
    assert.equal(warmPoolCapacityError([whole], 1, 8, 16_384), undefined);
    // Two half-host guests do not earn the exception: placement measures each against 90%.
    const half = { ...whole, profile: "half-host", vcpus: 4, memoryMiB: 4_096, warmPool: 2 };
    assert.match(warmPoolCapacityError([half], 2, 8, 32_768) ?? "", /vCPUs/);
  });
});

// The control plane runs the same file (packages/backend/tests/workerPolicy.test.ts), so a change
// to the envelope on one side alone turns one suite red.
const hostEnvelope = JSON.parse(
  readFileSync(new URL("../../../testdata/host-envelope-cases.json", import.meta.url), "utf8"),
) as { cases: { name: string; hostTotal: number; guestSize: number; usable: number }[] };

describe("usableHostCapacity", () => {
  for (const { name, hostTotal, guestSize, usable } of hostEnvelope.cases) {
    it(name, () => {
      assert.equal(usableHostCapacity(hostTotal, guestSize), usable);
    });
  }
});

// testdata/warm-pool-ready-cases.json owns which pool accounting is ready. The
// runtime and the control plane run the same cases, so a change to the rule on
// one side alone turns one suite red.
const warmPoolCases = JSON.parse(
  readFileSync(new URL("../../../testdata/warm-pool-ready-cases.json", import.meta.url), "utf8"),
) as {
  cases: { name: string; target: number; parked: number; claimed: number; ready: boolean }[];
};

describe("warmPoolOwnsTarget", () => {
  for (const { name, target, parked, claimed, ready } of warmPoolCases.cases) {
    it(name, () => {
      assert.equal(warmPoolOwnsTarget({ target, parked, claimed }), ready);
    });
  }
});

// A stand-in runtime that reports what it was asked: the egress policy each
// command received, so the test sees exactly what the Agent hands over.
async function fakeEgressRuntime(
  directory: string,
  prepared = '{"target":0,"parked":0,"claimed":0,"healthy":true,"runnerVersion":"2.336.0"}',
  preflight = JSON.stringify({
    isolation: "firecracker-microvm",
    boundary: "guest-kernel",
    checks: [{ name: "egress-policy", passed: true, detail: "allowlist egress" }],
    network: {
      policyName: "runner-center",
      policyHash: `sha256:${"d".repeat(64)}`,
      subnet: "10.241.0.0/16",
      egressMode: "allowlist",
      allowedDestinations: ["192.168.50.10/32"],
      egress: {
        mode: "allowlist",
        hostMode: "public",
        profileMode: "allowlist",
        presets: ["github"],
        allowedDomainCount: 19,
      },
    },
    cache: { scope: "immutable-image", sharedWritable: false },
  }),
) {
  const script = join(directory, "runner-center-runtime");
  await writeFile(join(directory, "preflight.json"), `${preflight}\n`);
  await writeFile(join(directory, "prepare.json"), `${prepared}\n`);
  await writeFile(
    script,
    [
      "#!/bin/sh",
      `printf '%s\\n' "$1=$RC_PROFILE_EGRESS" >> "${join(directory, "calls")}"`,
      'if [ "$1" = preflight ]; then',
      `  cat "${join(directory, "preflight.json")}"`,
      "else",
      `  cat "${join(directory, "prepare.json")}"`,
      "fi",
    ].join("\n"),
    { mode: 0o755 },
  );
  return script;
}

describe("warm pool prepare", () => {
  async function prepareWarm(prepared: string, warmPool = 1) {
    const directory = await mkdtemp(join(tmpdir(), "rc-agent-warm-"));
    const previous = process.env.RC_RUNTIME_BINARY;
    process.env.RC_RUNTIME_BINARY = await fakeEgressRuntime(directory, prepared);
    try {
      return await prepareProfile({
        profile: "erainfra-2vcpu-ubuntu-2404",
        executor: "firecracker",
        imageRelease: `ghcr.io/fanzzzd/runner${DIGEST}`,
        vcpus: 2,
        memoryMiB: 4096,
        warmPool,
      });
    } finally {
      if (previous === undefined) delete process.env.RC_RUNTIME_BINARY;
      else process.env.RC_RUNTIME_BINARY = previous;
      await rm(directory, { recursive: true, force: true });
    }
  }

  it("keeps a Profile ready while its pool drains toward a lowered target", async () => {
    const result = await prepareWarm('{"target":1,"parked":0,"claimed":2,"healthy":true}');
    assert.equal(result.state, "ready", result.state === "failed" ? result.error : undefined);
    assert.deepEqual(result.warmPool, { target: 1, parked: 0, claimed: 2 });
  });

  it("fails a pool short of its target", async () => {
    const result = await prepareWarm(
      '{"target":1,"parked":0,"claimed":0,"healthy":false,"detail":"warm pool owns 0 of 1 microVMs"}',
    );
    assert.equal(result.state, "failed");
    assert.match(result.state === "failed" ? result.error : "", /owns 0 of 1/);
  });

  it("fails a pool whose runtime recorded an error, whatever its counts", async () => {
    const result = await prepareWarm(
      '{"target":1,"parked":1,"claimed":0,"healthy":false,"detail":"create parked microVM: thin pool is full"}',
    );
    assert.equal(result.state, "failed");
    assert.match(result.state === "failed" ? result.error : "", /thin pool is full/);
  });

  // The 2026-11-13 incident: the v0.2.0-rc.22 runtime prints this for every Profile without a pool.
  it("keeps a Profile without a pool ready when the runtime reports it unhealthy with no detail", async () => {
    const result = await prepareWarm('{"target":0,"parked":0,"claimed":0,"healthy":false}', 0);
    assert.equal(result.state, "ready", result.state === "failed" ? result.error : undefined);
  });

  it("still fails a pool with a target that the runtime reports unhealthy with no detail", async () => {
    const result = await prepareWarm('{"target":1,"parked":1,"claimed":0,"healthy":false}');
    assert.equal(result.state, "failed");
  });

  // The runtime writes what `prepare` prints for each warm-pool state, and names each file for the
  // readiness it intends (prepare_golden_test.go). Every file must yield that readiness here, from
  // stdout alone: the stand-in runtime exits zero even for the failed states.
  const goldenDirectory = new URL("../../runtime/internal/firecracker/testdata/", import.meta.url);
  const goldens = readdirSync(goldenDirectory).filter(
    (name) => name.startsWith("prepare-") && name.endsWith(".golden.json"),
  );

  it("reads a golden for every warm-pool state the runtime records", () => {
    assert.ok(goldens.length >= 6, `found ${goldens.join(", ")}`);
  });

  for (const name of goldens) {
    const intended = /^prepare-(ready|failed)-/.exec(name)?.[1];
    it(`turns ${name} into the readiness the runtime intends`, async () => {
      assert.ok(intended !== undefined, `${name} does not say ready or failed`);
      const prepared = readFileSync(new URL(name, goldenDirectory), "utf8").trim();
      const { target } = JSON.parse(prepared) as { target: number };
      const result = await prepareWarm(prepared, target);
      assert.equal(result.state, intended, result.state === "failed" ? result.error : undefined);
    });
  }
});

describe("Profile egress readiness", () => {
  it("asks the runtime about the Profile's egress and forwards only what the control plane stores", async () => {
    const directory = await mkdtemp(join(tmpdir(), "rc-agent-egress-"));
    const previous = process.env.RC_RUNTIME_BINARY;
    process.env.RC_RUNTIME_BINARY = await fakeEgressRuntime(directory);
    try {
      const egress = {
        mode: "allowlist" as const,
        presets: ["github"],
        domains: [],
        cidrs: [],
      };
      const result = await prepareProfile({
        profile: "erainfra-2vcpu-ubuntu-2404-locked",
        executor: "firecracker",
        imageRelease: `ghcr.io/fanzzzd/runner${DIGEST}`,
        vcpus: 2,
        memoryMiB: 4096,
        egress,
      });
      assert.equal(result.state, "ready");
      // Read off the prepared image and forwarded for the control plane's expiry warning.
      assert.equal(result.runnerVersion, "2.336.0");
      const calls = (await readFile(join(directory, "calls"), "utf8")).trim().split("\n");
      assert.deepEqual(
        calls.map((call) => call.split("=")[0]),
        ["preflight", "prepare"],
      );
      for (const call of calls) {
        assert.deepEqual(JSON.parse(call.slice(call.indexOf("=") + 1)), egress);
      }
      // The host's own destinations are runtime detail the control plane's
      // validator does not accept; forwarding them would fail every report.
      assert.equal("allowedDestinations" in (result.network ?? {}), false);
      assert.deepEqual(result.network?.egress, {
        mode: "allowlist",
        hostMode: "public",
        profileMode: "allowlist",
        presets: ["github"],
        domains: [],
        cidrs: [],
        allowedDomainCount: 19,
      });
    } finally {
      if (previous === undefined) delete process.env.RC_RUNTIME_BINARY;
      else process.env.RC_RUNTIME_BINARY = previous;
      await rm(directory, { recursive: true, force: true });
    }
  });

  // The runtime writes what `preflight` prints (apps/runtime/internal/runtimeapi/stdout_golden_test.go).
  it("forwards every fact of the report the runtime prints", async () => {
    const preflight = readFileSync(
      new URL("../../runtime/internal/runtimeapi/testdata/preflight.golden.json", import.meta.url),
      "utf8",
    ).trim();
    const report = JSON.parse(preflight) as Record<string, any>;
    const directory = await mkdtemp(join(tmpdir(), "rc-agent-preflight-"));
    const previous = process.env.RC_RUNTIME_BINARY;
    process.env.RC_RUNTIME_BINARY = await fakeEgressRuntime(directory, undefined, preflight);
    try {
      const result = await prepareProfile({
        profile: "erainfra-2vcpu-ubuntu-2404-locked",
        executor: "firecracker",
        imageRelease: `ghcr.io/fanzzzd/runner${DIGEST}`,
        vcpus: 2,
        memoryMiB: 4096,
        egress: { mode: "allowlist", presets: ["github"], domains: [], cidrs: [] },
      });
      assert.equal(result.state, "ready", result.state === "failed" ? result.error : undefined);
      assert.equal(result.isolation, report.isolation);
      assert.equal(result.boundary, report.boundary);
      assert.equal(result.cacheScope, report.cache.scope);
      assert.equal(result.cacheSharedWritable, report.cache.sharedWritable);
      assert.deepEqual(result.hardware, report.hardware);
      assert.deepEqual(result.storage, report.storage);
      const { allowedDestinations: _, ...network } = report.network;
      assert.deepEqual(result.network, network);
      assert.deepEqual(result.checks.slice(0, report.checks.length), report.checks);
    } finally {
      if (previous === undefined) delete process.env.RC_RUNTIME_BINARY;
      else process.env.RC_RUNTIME_BINARY = previous;
      await rm(directory, { recursive: true, force: true });
    }
  });

  it("sends public explicitly so an inherited value cannot stand in for the Profile's", () => {
    assert.deepEqual(profileEgressEnvironment(undefined), { RC_PROFILE_EGRESS: "" });
    assert.deepEqual(
      profileEgressEnvironment({ mode: "public", presets: [], domains: [], cidrs: [] }),
      { RC_PROFILE_EGRESS: "" },
    );
  });
});

describe("readiness refresh cadence", () => {
  it("keeps ready Profiles on the low-frequency refresh", () => {
    assert.equal(readinessRefreshDelay([]), HEALTHY_READINESS_REFRESH_MS);
    assert.equal(readinessRefreshDelay(["ready", "preparing"]), HEALTHY_READINESS_REFRESH_MS);
  });

  it("rechecks failed and degraded capacity within five minutes", () => {
    assert.equal(readinessRefreshDelay(["ready", "failed"]), UNHEALTHY_READINESS_REFRESH_MS);
    assert.equal(readinessRefreshDelay(["degraded"]), UNHEALTHY_READINESS_REFRESH_MS);
    assert.ok(UNHEALTHY_READINESS_REFRESH_MS < HEALTHY_READINESS_REFRESH_MS);
  });

  it("polls healthy warm pools every minute", () => {
    assert.equal(readinessRefreshDelay(["ready"], true), WARM_POOL_READINESS_REFRESH_MS);
  });
});

/** What a Worker holding exactly `ubuntu-latest`'s values would read. */
function hostedSysctls(overrides: Record<string, number | undefined> = {}) {
  const readings = new Map<string, number | undefined>();
  for (const sysctl of HOST_SYSCTLS) readings.set(sysctl.key, sysctl.hosted);
  for (const [key, value] of Object.entries(overrides)) readings.set(key, value);
  return readings;
}

describe("host sysctls", () => {
  // Docker refuses `--sysctl` for all six -- none is namespaced -- so this
  // check exists because the flag cannot. If one of them ever becomes settable
  // per container the fix belongs in provision-docker.sh, not here.
  it("covers exactly the keys #96 measured", () => {
    assert.deepEqual(HOST_SYSCTLS.map((sysctl) => sysctl.key).toSorted(), [
      "fs.inotify.max_user_instances",
      "fs.inotify.max_user_watches",
      "kernel.threads-max",
      "user.max_user_namespaces",
      "vm.max_map_count",
      "vm.swappiness",
    ]);
    for (const sysctl of HOST_SYSCTLS) {
      assert.match(sysctl.path, /^\/proc\/sys\//, sysctl.key);
      assert.ok(sysctl.because.length > 0, sysctl.key);
    }
  });

  it("passes with every measured number in the detail, not a boolean", () => {
    const check = hostSysctlReadiness(hostedSysctls());
    assert.equal(check.name, CHECK_HOST_SYSCTLS);
    assert.equal(check.passed, true);
    for (const sysctl of HOST_SYSCTLS) {
      assert.match(check.detail ?? "", new RegExp(`${sysctl.key.replace(/\./g, "\\.")}=`));
    }
  });

  // A Worker that is merely different keeps working and says how it differs.
  // Withdrawing capacity over a swap-latency gap would be the wish this check
  // exists to replace, pointing the other way.
  it("shows the gap against hosted without gating on it", () => {
    const check = hostSysctlReadiness(
      hostedSysctls({ "vm.swappiness": 100, "fs.inotify.max_user_watches": 524288 }),
    );
    assert.equal(check.passed, true);
    assert.match(check.detail ?? "", /vm\.swappiness=100 \(hosted 60\)/);
    assert.match(check.detail ?? "", /fs\.inotify\.max_user_watches=524288 \(hosted 655360\)/);
  });

  // The fleet's measured value. Elasticsearch and OpenSearch refuse to start
  // below 262144 and say so, so a workflow that brings one up as a service
  // fails here and passes on hosted -- which is a job breaking, not a job
  // being different.
  it("refuses a Worker whose vm.max_map_count would break a search container", () => {
    const check = hostSysctlReadiness(hostedSysctls({ "vm.max_map_count": 65530 }));
    assert.equal(check.passed, false);
    assert.match(check.detail ?? "", /vm\.max_map_count is 65530 but a job needs 262144/);
    assert.match(check.detail ?? "", /Elasticsearch/);
    // The way out is in the message, not only in the issue.
    assert.match(check.detail ?? "", /sysctl\.d/);
    // And the evidence survives the failure.
    assert.match(check.detail ?? "", /kernel\.threads-max=/);
  });

  it("refuses a Worker whose inotify instances would exhaust a watcher", () => {
    const check = hostSysctlReadiness(hostedSysctls({ "fs.inotify.max_user_instances": 128 }));
    assert.equal(check.passed, false);
    assert.match(check.detail ?? "", /fs\.inotify\.max_user_instances is 128 but a job needs 1280/);
    assert.match(check.detail ?? "", /ENOSPC/);
  });

  // Preflight does not stop at the first failure, and neither does this: an
  // operator fixing a host should see both lines of the sysctl.d file at once.
  it("names every broken key rather than the first", () => {
    const check = hostSysctlReadiness(
      hostedSysctls({ "vm.max_map_count": 65530, "fs.inotify.max_user_instances": 128 }),
    );
    assert.equal(check.passed, false);
    assert.match(check.detail ?? "", /vm\.max_map_count/);
    assert.match(check.detail ?? "", /fs\.inotify\.max_user_instances/);
  });

  // A host with no /proc/sys is not a Linux Worker, and refusing one is a
  // different problem than a job being broken by a kernel setting -- the same
  // tolerance the unreadable memory cgroup gets.
  it("tolerates a setting it cannot read", () => {
    const check = hostSysctlReadiness(hostedSysctls({ "vm.max_map_count": undefined }));
    assert.equal(check.passed, true);
    assert.match(check.detail ?? "", /vm\.max_map_count=unreadable/);
  });

  it("reads a value from /proc/sys and reports a missing one as unreadable", async () => {
    const dir = await mkdtemp(join(tmpdir(), "rc-sysctl-"));
    try {
      const path = join(dir, "max_map_count");
      await writeFile(path, "262144\n");
      const table: HostSysctl[] = [
        { key: "vm.max_map_count", path, hosted: 262144, because: "test" },
        { key: "vm.swappiness", path: join(dir, "absent"), hosted: 60, because: "test" },
      ];
      const readings = await readHostSysctls(table);
      assert.equal(readings.get("vm.max_map_count"), 262144);
      assert.equal(readings.get("vm.swappiness"), undefined);
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });
});

describe("digest-pinned local image cache skip", () => {
  it("skips docker pull when the exact @sha256: digest is already present locally", async () => {
    const calls: string[][] = [];
    const expectedArch = process.arch === "arm64" ? "arm64" : "amd64";
    const result = await prepareProfile(
      {
        profile: "erainfra-2vcpu-docker",
        executor: "docker",
        imageRelease: `ghcr.io/fanzzzd/runner${DIGEST}`,
        vcpus: 2,
        memoryMiB: 4096,
      },
      {
        hostCores: 8,
        runCommand: async (file, args) => {
          calls.push([file, ...args]);
          if (args[0] === "info") return { exitCode: 0, stdout: "28.1.0\n", stderr: "" };
          if (args[0] === "image" && args[1] === "inspect") {
            return { exitCode: 0, stdout: `${expectedArch}\n`, stderr: "" };
          }
          throw new Error(`unexpected command: ${file} ${args.join(" ")}`);
        },
        runProbe: async () => ({
          exitCode: 0,
          stdout: "2\n2\n4096\n4294967296\n",
          stderr: "",
        }),
      },
    );
    assert.equal(result.state, "ready", result.state === "failed" ? result.error : undefined);
    assert.ok(!calls.some((args) => args[0] === "docker" && args[1] === "pull"));
    assert.ok(
      calls.some((args) => args[0] === "docker" && args[1] === "image" && args[2] === "inspect"),
    );
  });

  it("runs docker pull when the exact @sha256: digest is missing locally", async () => {
    const calls: string[][] = [];
    const expectedArch = process.arch === "arm64" ? "arm64" : "amd64";
    let pulled = false;
    const result = await prepareProfile(
      {
        profile: "erainfra-2vcpu-docker",
        executor: "docker",
        imageRelease: `ghcr.io/fanzzzd/runner${DIGEST}`,
        vcpus: 2,
        memoryMiB: 4096,
      },
      {
        hostCores: 8,
        runCommand: async (file, args) => {
          calls.push([file, ...args]);
          if (args[0] === "info") return { exitCode: 0, stdout: "28.1.0\n", stderr: "" };
          if (args[0] === "image" && args[1] === "inspect") {
            return pulled
              ? { exitCode: 0, stdout: `${expectedArch}\n`, stderr: "" }
              : { exitCode: 1, stdout: "", stderr: "No such image" };
          }
          if (args[0] === "pull") {
            pulled = true;
            return { exitCode: 0, stdout: "", stderr: "" };
          }
          throw new Error(`unexpected command: ${file} ${args.join(" ")}`);
        },
        runProbe: async () => ({
          exitCode: 0,
          stdout: "2\n2\n4096\n4294967296\n",
          stderr: "",
        }),
      },
    );
    assert.equal(result.state, "ready", result.state === "failed" ? result.error : undefined);
    assert.ok(calls.some((args) => args[0] === "docker" && args[1] === "pull"));
  });

  it("skips tart pull when the exact @sha256: digest is already in tart list --quiet", async () => {
    const image = `ghcr.io/cirruslabs/macos-sequoia-base${DIGEST}`;
    const calls: string[][] = [];
    const result = await prepareProfile(
      {
        profile: "erainfra-mac",
        executor: "tart",
        imageRelease: image,
        vcpus: 4,
        memoryMiB: 8192,
      },
      {
        runCommand: async (file, args) => {
          calls.push([file, ...args]);
          if (args[0] === "--version") return { exitCode: 0, stdout: "2.24.0\n", stderr: "" };
          if (args[0] === "list")
            return { exitCode: 0, stdout: `other-vm\n${image}\n`, stderr: "" };
          throw new Error(`unexpected command: ${file} ${args.join(" ")}`);
        },
      },
    );
    assert.equal(result.state, "ready", result.state === "failed" ? result.error : undefined);
    assert.ok(!calls.some((args) => args[1] === "pull"));
  });
});
