---
"@erainfra/runtime": minor
---

A checkout through the git mirror no longer imports the repository's history. After a depth-limited checkout, the default of `actions/checkout`, the guest saves a seed with the tip of every branch only, so later jobs restore it in a fraction of the time. A `fetch-depth: 0` job still saves and uses whole history. It takes effect with the next Image Release, and a seed with history is replaced once it is a day old.
