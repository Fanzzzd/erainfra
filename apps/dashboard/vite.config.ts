import path from "node:path";

import tailwindcss from "@tailwindcss/vite";
import { tanstackRouter } from "@tanstack/router-plugin/vite";
import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

export default defineConfig({
  plugins: [
    tanstackRouter({
      target: "react",
      autoCodeSplitting: true,
    }),
    react(),
    tailwindcss(),
  ],
  resolve: {
    alias: {
      "@": path.resolve(import.meta.dirname, "./src"),
    },
  },
  build: {
    rolldownOptions: {
      output: {
        // Coalesce shared vendor and small dashboard utility/UI chunks to prevent <3 KB
        // micro-chunk fragmentation while keeping lazy routes and the authenticated AppShell
        // isolated from the initial /login bundle.
        codeSplitting: {
          includeDependenciesRecursively: false,
          groups: [
            {
              name: "vendor-react",
              test: /node_modules\/(react|react-dom|scheduler)\//,
              priority: 40,
            },
            {
              name: "vendor-convex",
              test: (id) =>
                /node_modules\/(convex|@convex-dev\/auth)\//.test(id) ||
                id.endsWith("/packages/backend/convex/_generated/api.js"),
              priority: 35,
            },
            {
              name: "vendor-router",
              test: /node_modules\/(@tanstack\/|use-sync-external-store\/)/,
              priority: 30,
            },
            {
              name: "vendor-icons",
              test: /node_modules\/lucide-react\//,
              priority: 25,
            },
            {
              name: "ui-overlays",
              test: (id) =>
                /node_modules\/@ui-sdk\/core\/dist\/components\/(dialog|menu|toast|tooltip)\//.test(
                  id,
                ) ||
                /node_modules\/@ui-sdk\/core\/dist\/foundation\/popups\/(?!sheet|theme-color)/.test(
                  id,
                ) ||
                /node_modules\/@ui-sdk\/core\/dist\/foundation\/platform\/(announce|layers|position|scrollbar|sides)\./.test(
                  id,
                ) ||
                /node_modules\/@ui-sdk\/core\/dist\/foundation\/(drag-and-drop|shortcuts)\//.test(
                  id,
                ) ||
                /node_modules\/@ui-sdk\/core\/dist\/foundation\/text\/(?!name-check-stub)/.test(
                  id,
                ) ||
                /node_modules\/@ui-sdk\/core\/dist\/page\/overlays\//.test(id) ||
                /node_modules\/@ui-sdk\/react\/dist\/(alert-dialog|children|controller-target|dialog|dialog-parts|menu|menubar-context|popup|toast-parts|tooltip)\./.test(
                  id,
                ) ||
                /\/apps\/dashboard\/src\/components\/ui\/(confirm|dialog|dropdown-menu|toast|tooltip)\.tsx$/.test(
                  id,
                ),
              priority: 20,
            },
            {
              name: "ui-core",
              test: (id) =>
                /node_modules\/@ui-sdk\/core\/dist\/components\/(label|separator|tabs)\//.test(
                  id,
                ) ||
                /node_modules\/@ui-sdk\/core\/dist\/foundation\/(focus|forms|kernel|lists|selection)\//.test(
                  id,
                ) ||
                /node_modules\/@ui-sdk\/core\/dist\/foundation\/motion\/(panel|presence)\./.test(
                  id,
                ) ||
                /node_modules\/@ui-sdk\/core\/dist\/foundation\/platform\/(button|env|keyboard|layout|moves|platform|style)\./.test(
                  id,
                ) ||
                /node_modules\/@ui-sdk\/core\/dist\/foundation\/text\/name-check-stub\./.test(id) ||
                /node_modules\/@ui-sdk\/react\/dist\/(label|render-element|separator|tabs|use-primitive)\./.test(
                  id,
                ) ||
                id.endsWith("/apps/dashboard/src/components/ui/tabs.tsx"),
              priority: 19,
            },
            {
              name: "dashboard-shared",
              test: (id) =>
                id.includes("/apps/dashboard/src/lib/") ||
                id.includes("/apps/dashboard/src/hooks/") ||
                id.includes("/apps/dashboard/src/components/empty-state") ||
                id.includes("/apps/dashboard/src/components/page-header") ||
                id.includes("/apps/dashboard/src/components/relative-time") ||
                id.includes("/apps/dashboard/src/components/status") ||
                id.includes("/apps/dashboard/src/components/table-skeleton") ||
                id.includes("/apps/dashboard/src/components/test-results") ||
                id.includes("/apps/dashboard/src/components/wordmark") ||
                id.includes("/apps/dashboard/src/components/ui/alert") ||
                id.includes("/apps/dashboard/src/components/ui/badge") ||
                id.includes("/apps/dashboard/src/components/ui/button") ||
                id.includes("/apps/dashboard/src/components/ui/card") ||
                id.includes("/apps/dashboard/src/components/ui/input") ||
                id.includes("/apps/dashboard/src/components/ui/label") ||
                id.includes("/apps/dashboard/src/components/ui/separator") ||
                id.includes("/apps/dashboard/src/components/ui/skeleton") ||
                id.includes("/apps/dashboard/src/components/ui/slot") ||
                id.includes("/apps/dashboard/src/components/ui/table") ||
                id.endsWith("/packages/backend/convex/infra/policy.ts") ||
                id.includes("node_modules/tailwind-merge/") ||
                id.includes("node_modules/clsx/") ||
                id.includes("node_modules/class-variance-authority/"),
              priority: 15,
            },
          ],
        },
      },
    },
  },
  server: {
    // The backend package is a workspace symlink outside this app's root.
    fs: {
      allow: [path.resolve(import.meta.dirname, "../..")],
    },
  },
});
