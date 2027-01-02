---
"@erainfra/runtime": patch
---

On a cold microVM the GitHub runner connects about 0.6 s sooner, because the guest kernel no longer waits for a keyboard or writes its routine boot log to the console log. A Worker that sets `ERAINFRA_KERNEL_ARGS` keeps its own arguments; to see a guest's whole boot log, set it to the default arguments without `quiet`.
