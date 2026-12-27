---
"@erainfra/backend": patch
---

A job that ends before GitHub's JobStarted message arrives (7 to 38 seconds after it starts) keeps its repository, run link, name and duration. The control plane used to ignore the message once the executor had exited. An Attempt whose job GitHub reports as succeeded no longer shows an error or a failure cause, such as `Executor exited with code 1`; other results keep theirs.
