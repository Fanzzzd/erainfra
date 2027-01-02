---
"@erainfra/backend": patch
"@erainfra/dashboard": patch
---

The control plane uses `@convex-dev/auth` 0.0.100, which includes the upstream security fixes released since 0.0.96. Existing accounts, passwords and sessions keep working. Repeated wrong passwords now lock an account for a while in every password flow.
