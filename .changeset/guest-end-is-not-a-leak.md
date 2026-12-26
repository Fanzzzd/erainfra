---
"@erainfra/runtime": patch
---

A guest that ends during another guest's preflight no longer fails that Attempt as leaked network state. A guest that is slow to stop no longer keeps its containerd lease, which held its disk space until the next recovery.
