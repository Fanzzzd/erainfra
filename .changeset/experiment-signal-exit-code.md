---
"@erainfra/runtime": patch
---

An Experiment whose command a signal ended, such as the guest's out-of-memory killer, reports 128 plus the signal number (137 for SIGKILL). It used to end with exit code 1 and `Experiment returned an invalid exit code marker`. The fix is in the guest, so it needs an Image Release built from this version.
