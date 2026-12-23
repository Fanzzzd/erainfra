import { clsx, type ClassValue } from "clsx";
import { twMerge } from "tailwind-merge";

/**
 * Joins class names and resolves Tailwind conflicts. Skips `twMerge` when zero or one truthy
 * string input is passed, which covers most static table cells and badges.
 */
export function cn(...inputs: ClassValue[]) {
  let single: string | undefined;
  for (const input of inputs) {
    if (!input) continue;
    if (typeof input !== "string" || single !== undefined) {
      return twMerge(clsx(inputs));
    }
    single = input;
  }
  return single ?? "";
}
