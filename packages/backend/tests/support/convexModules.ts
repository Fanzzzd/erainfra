import { readdirSync } from "node:fs";

/** Every backend module under convex/, generated ones excepted, for tests that read their source. */
export function convexModules(
  directory = new URL("../../convex/", import.meta.url),
  prefix = "",
): Array<{ name: string; url: URL }> {
  return readdirSync(directory, { withFileTypes: true }).flatMap((entry) => {
    const name = `${prefix}${entry.name}`;
    if (entry.isDirectory()) {
      return entry.name === "_generated"
        ? []
        : convexModules(new URL(`${entry.name}/`, directory), `${name}/`);
    }
    return entry.isFile() && entry.name.endsWith(".ts")
      ? [{ name, url: new URL(entry.name, directory) }]
      : [];
  });
}
