import assert from "node:assert/strict";
import { existsSync, globSync, readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { it } from "node:test";

import { VERSION_FILES } from "../src/product-version.ts";

const repoRoot = path.resolve(import.meta.dirname, "..", "..", "..");
const ROOT = "$TURBO_ROOT$/";

/** Every repository file the tests load through a runtime import, followed to the end. */
function importedFiles(): Set<string> {
  const queue = readdirSync(import.meta.dirname).map((name) =>
    path.join(import.meta.dirname, name),
  );
  const seen = new Set<string>();
  for (let file = queue.pop(); file !== undefined; file = queue.pop()) {
    if (seen.has(file)) continue;
    seen.add(file);
    const source = readFileSync(file, "utf8");
    for (const [, specifier] of source.matchAll(
      /^(?:import|export|\}) (?!type )(?:[^;"]*from )?"(\.[^"]+)";/gm,
    )) {
      const target = path.resolve(path.dirname(file), specifier);
      if (existsSync(target)) queue.push(target);
    }
  }
  return new Set([...seen].map((file) => path.relative(repoRoot, file)));
}

// A file missing from the inputs replays a cached green `test` run after it changes.
it("lists every file outside this package that the tests load as a turbo input", () => {
  const turbo = JSON.parse(
    readFileSync(path.join(repoRoot, "packages", "release", "turbo.json"), "utf8"),
  );
  const inputs: string[] = turbo.tasks.test.inputs;
  const covered = new Set(
    inputs
      .filter((input) => input.startsWith(ROOT))
      .flatMap((input) => globSync(input.slice(ROOT.length), { cwd: repoRoot })),
  );
  const imported = importedFiles();
  assert.ok(imported.has("packages/backend/convex/installScript.ts"), "the import walk works");
  const loaded = [...imported, ...VERSION_FILES].filter(
    (file) => !file.startsWith("packages/release/"),
  );
  assert.deepEqual(
    loaded.filter((file) => !covered.has(file)),
    [],
  );
});
