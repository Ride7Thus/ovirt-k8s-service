# Maintainers

| Name | GitHub | Area |
|---|---|---|
| Ride7Thus | [@Ride7Thus](https://github.com/Ride7Thus) | everything: service, node agent, packaging, releases |

Contact details: [AUTHORS](AUTHORS).

## Contributing

- Bugs and feature requests: [GitHub issues](https://github.com/Ride7Thus/ovirt-k8s-service/issues).
- Changes: pull requests against `master` from a `feature/...` or `fix/...` branch; CI (lint,
  tests, RPMs, image) must pass. `make check` runs the lint and the tests locally.

## Releases

Versions `<major>.<minor>.<patch>`: fixes raise the patch version (`0.1.0` -> `0.1.1`), new
functionality the minor version (`0.1.x` -> `0.2.0`). A `.devN` version (`0.2.0.dev0`) builds
RPMs with the release `0.1.devN`.

1. In a `release/<version>` branch, set `VERSION` and add a `%changelog` entry to
   `packaging/ovirt-k8s-service.spec` (`* <date> <name> <<email>> - <version>-1`); commit as
   `build: ovirt-k8s-service-<version>-1`, pull request, merge.
2. Tag the merge commit on `master` with `<version>` and push the tag.
3. `ci.yml` (job `release`) creates the GitHub release with the RPMs (x86_64 and aarch64) and
   `SHA256SUMS`; a rerun replaces the files. `image.yml` pushes
   `ghcr.io/ride7thus/ovirt-k8s-service:<version>`, `:<major>.<minor>` and `:latest`. Both check
   that the tag matches `VERSION`. A new ghcr package starts private: make it public once in its
   package settings.
4. Write the release notes (`gh release edit <version> --notes-file ...`): what is new, the
   packages, upgrade steps.
