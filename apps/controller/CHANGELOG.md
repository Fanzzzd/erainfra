# @erainfra/controller

## 0.2.0-rc.32

No changes in this release.

## 0.2.0-rc.31

No changes in this release.

## 0.2.0-rc.30

### Patch Changes

- [#427](https://github.com/Fanzzzd/erainfra/pull/427) [`1c6d6c8`](https://github.com/Fanzzzd/erainfra/commit/1c6d6c848353b1a82d3ee0ee208bb5a92da1f55b) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The controller finds a job's Runner in a workflow run with more than 100 jobs, so those jobs get their cache facts before JobStarted arrives too. A GitHub lookup shared by two jobs of one run no longer fails the second job when the first one's time limit ends; the second looks again within its own.

## 0.2.0-rc.29

No changes in this release.

## 0.2.0-rc.28

No changes in this release.

## 0.2.0-rc.27

No changes in this release.

## 0.2.0-rc.26

No changes in this release.

## 0.2.0-rc.25

### Patch Changes

- [#388](https://github.com/Fanzzzd/erainfra/pull/388) [`fc3bcfc`](https://github.com/Fanzzzd/erainfra/commit/fc3bcfca505c12d0484762f748acffccc1ecc6a7) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The controller logs GitHub's job counts for its scale set whenever they change: available, acquired, assigned and running jobs, and registered, busy and idle runners. A job that waits while `available` stays above zero was not offered to this listener; a job that never appears there was never queued for this scale set. The counts do not change while the fleet is idle, so an idle controller logs nothing new.

## 0.2.0-rc.24

No changes in this release.

## 0.2.0-rc.23

No changes in this release.

## 0.2.0-rc.22

No changes in this release.

## 0.2.0-rc.21

No changes in this release.

## 0.2.0-rc.20

### Patch Changes

- [#352](https://github.com/Fanzzzd/erainfra/pull/352) [`bbb2c96`](https://github.com/Fanzzzd/erainfra/commit/bbb2c96dbd315e7d7c68a3dd402ce9ac049b5555) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - The job cache no longer matches by repository name alone. The cache service refuses job facts without a GitHub repository ID unless they grant nothing, as the controller's cold facts do, and answers such a push `400 facts carry no repository ID`. An index entry without an ID belongs to no repository: no job restores it, the first save under the name removes it, and the next sweep evicts it with reason `no repository ID`. The controller publishes cold facts for a workflow run that names no repository ID. Every controller since v0.2.0-rc.11 pushes the ID.

## 0.2.0-rc.19

No changes in this release.

## 0.2.0-rc.18

No changes in this release.

## 0.2.0-rc.17

No changes in this release.

## 0.2.0-rc.16

### Patch Changes

- [#301](https://github.com/Fanzzzd/erainfra/pull/301) [`9538ddc`](https://github.com/Fanzzzd/erainfra/commit/9538ddce10f521c6dad33826f5ad7f1b2fb7c5b5) Thanks [@Fanzzzd](https://github.com/Fanzzzd)! - Setup and readiness messages, and the dashboard's alert and metrics notes, now point to the current docs pages instead of README sections that moved to `docs/`.
