// Runs the backend's test suite on the Cloudflare platform runtime instead of convex-test
// (ADR 0019). `pnpm test:platform`.
import { fileURLToPath } from "node:url";

import { configDefaults, defineConfig, mergeConfig } from "vitest/config";

import base from "./vitest.config.ts";

export default mergeConfig(
  base,
  defineConfig({
    test: {
      // node:sqlite needs Node, not the edge runtime.
      environment: "node",
      // These two run the rendered installers in bash and pwsh sandboxes and never load a Convex
      // runtime, so a second run says nothing about the platform. `pnpm test` runs them.
      exclude: [
        "tests/installScript.test.ts",
        "tests/installScriptPowerShell.test.ts",
        ...configDefaults.exclude,
      ],
      alias: {
        "convex-test": fileURLToPath(
          new URL("../platform/src/testing/convexTest.ts", import.meta.url),
        ),
      },
    },
  }),
);
