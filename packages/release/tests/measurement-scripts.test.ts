import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { globSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { it } from "node:test";

const repoRoot = path.resolve(import.meta.dirname, "..", "..", "..");
const read = (file: string) => readFileSync(path.join(repoRoot, file), "utf8");

it("keeps every package whose test or typecheck needs Go out of the bench workload", () => {
  const goPackages = globSync("{apps,packages}/*/package.json", { cwd: repoRoot })
    .map((file): { name: string; scripts?: Record<string, string> } => JSON.parse(read(file)))
    .filter(({ scripts }) =>
      [scripts?.test, scripts?.typecheck].some((script) => script?.startsWith("go ")),
    )
    .map(({ name }) => name);
  const excluded = [...read(".github/bench/bench.sh").matchAll(/--filter='!([^']+)'/g)];
  assert.deepEqual(excluded.map(([, name]) => name).toSorted(), goPackages.toSorted());
});

// curl writes its -w line for a connect that failed too, with 0 for every time.
const CURL = `#!/bin/bash
echo x >> calls
case $(wc -l < calls | tr -d ' ') in
  3) echo "0.000000 0.000000 000 0.000100"; exit 7 ;;
  7) echo "0.000000 0.000000 000 0.000000"; exit 28 ;;
  *) echo "0.0$(wc -l < calls | tr -d ' ')0000 0.100000 200 0.001000" ;;
esac
`;

it("counts each egress probe connect once, a failed one as over the limit", () => {
  const scratch = mkdtempSync(path.join(tmpdir(), "egress-probe-"));
  try {
    for (const [name, script] of [
      ["curl", CURL],
      ["ip", "#!/bin/sh\n"],
      ["sleep", "#!/bin/sh\n"],
    ]) {
      writeFileSync(path.join(scratch, name), script, { mode: 0o755 });
    }
    const [, step] = read(".github/workflows/egress-probe.yml").split("        run: |\n");
    const run = spawnSync("bash", ["-e", "-c", step], {
      cwd: scratch,
      encoding: "utf8",
      env: {
        PATH: `${scratch}:${process.env.PATH}`,
        COUNT: "8",
        LIMIT: "3",
        GITHUB_STEP_SUMMARY: path.join(scratch, "summary"),
      },
    });
    assert.equal(run.status, 1, run.stderr);
    assert.match(
      run.stdout,
      /^connects=8 p50=0\.040000 p90=0\.060000 max=0\.080000 over_limit=2$/m,
    );
    assert.match(run.stdout, /^slowest name lookup 0\.001000 s$/m);
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
});
