# Contributing to docker-nut-upsd

The [shared rules](https://github.com/cplieger/.github/blob/main/CONTRIBUTING.md) for commits, releases, synced files and checks apply here.

## Rules

- A setting is one line in `Load` in `internal/settings`: its name, its default and its checks. `TestSettingsAreDocumented` holds the names and the defaults against `docs/configuration.md`.
- A value that goes into a NUT file needs the checks for its place there: `quotable` between double quotes, `bareWord` without quotes, `identifier` for a section's name. A missing check lets a setting add lines to a NUT file.
- The files under `internal/nutconf/testdata` are what the image has always written for the same settings. Change them only for a change you want in NUT's files.
- `internal/lead` starts, watches and stops NUT, and asks the machine only through its `System` interface. Its tests run on a stand-in clock with stand-in programs, so a new wait gets a test that takes no time.
- NUT's programs are our own children and stay in the foreground. Never look for one through a PID file: the `nut` user can write those.
- Each file in `patches/` backports an upstream NUT commit. Never edit its diff. Report a defect in patched code upstream, because removing the patch later would drop a local change with no record of it.
- When a NUT update includes the upstream commit a patch backports, remove the patch rather than rebase it. Removing a patch touches its file, its `COPY` entry, `patch` line, comment and SBOM `patch=` list in the `Dockerfile`, the "What the image contains" section of `docs/hardening.md`, and the README's License section.
- Removing `cve-2026-54161-notifycmd-execvp.patch` also touches the `NOTIFYCMD` paragraph of `docs/monitoring.md`, the `NutUpsdNotifyExecFailed` section of `docs/alert-rules.md` and the `NutUpsdNotifyExecFailed` rule in `alerts/logql.yaml`. That rule matches the `execvp(` failure line the patch adds. No test checks that NUT still logs that line, so confirm it in the new release.
- When the build's source check reports that the `OFFDURATION`, `OBLBDURATION` or `ALARMCRITICAL` value in `internal/nutconf` differs from `clients/upsmon.c`, choose NUT's new default or keep the current value. Keeping it means changing that check in the `Dockerfile` too.
- Either way, update the `NutUpsdHardwareFault` and `NutUpsdProtectionUnavailable` descriptions in `alerts/logql.yaml` and the "Host shutdown" section of `docs/configuration.md`, which call the pins NUT's defaults. No test checks that wording.
- `grafana-dashboard.json` reads series names, labels and `ups.status` flags as text. A test fails when a panel reads one the exporter does not serve, or when a rule in `alerts/promql.yaml` has no Needs attention tile. Update the dashboard with any rename.
- Save a dashboard change made in the Grafana UI with Export, then Export as code, choosing the V2 Resource model.

## Releases

- A change to `grafana-dashboard.json` takes `fix:` or `feat:`. Under `chore:` or `docs:` it replaces the dashboard's OCI artifact at the current version tags, and the GitHub Release keeps the old file.
