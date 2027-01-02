---
"@erainfra/backend": patch
---

Installing or updating a Worker on a host whose own Node.js is 20 or 21 now uses the official Node.js 22, and downloads it when the Worker does not have it yet. The installer used to pick the host's own Node.js, and the Action Runner Agent crashed at startup.

On Windows PowerShell 5.1 the installer can now read the version of an installed Node.js. Before, the check always failed there and the installer downloaded Node.js again on every run. It also passes over a Node.js that has no npm beside it, instead of stopping.
