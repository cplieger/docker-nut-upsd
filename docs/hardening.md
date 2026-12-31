# Security

This page covers how docker-nut-upsd protects its ports and credentials, how TLS works, what runs with which privileges, and what the image contains. Read it before you expose the server beyond one trusted network.

## Exposure and credentials

NUT clients decide when to shut down from the status that `upsd` serves. Anyone who can reach port 3493 can read the UPS status without a password, and the `admin` account can force a shutdown of every client. Protect port 3493 with strong `API_PASSWORD` and `ADMIN_PASSWORD` values, and restrict who can reach the port. A Synology NAS logs in only as `monuser` with `secret`, so where one follows this server, restricting the port is the protection that remains.

The exporter on `METRICS_PORT`, `9199` by default, serves `/metrics`, `/healthz` and `/readyz` with no login. It answers whoever reaches the port, and refuses a request for a host name that `ALLOWED_HOSTS` does not list. It is read-only. It shows the UPS state port 3493 already gives anyone, plus the watchdog, `upsmon` and poweroff check state, and it accepts no command. The compose example does not publish it. Publish it only to your monitoring network, or set `METRICS_PORT=0` to run no exporter. After it binds its port, the exporter runs as the `nut` user.

The generated `admin` password and the internal monitor password are kept in `/var/run/nut-secrets`, a directory only root can read. They are written to a temporary file and renamed into place.

## Input checks

The program refuses control characters and NUT config delimiters before it writes any setting into a config file. Credential fields also reject the bytes listed in [Configuration](configuration.md#names-passwords-and-descriptions). Password fields refuse values longer than 501 bytes and values that NUT would store as an empty word.

## Privileges

The container starts as root to set config file ownership and give the `nut` group access to USB devices. With the generated configuration, the UPS driver and `upsd` then drop to the `nut` user. `upsmon` keeps a privileged parent process so it can run the shutdown command, and its monitoring child runs as `nut`. The container works with `no-new-privileges`. It does not run with a read-only root filesystem, because each start writes the generated NUT configuration into `/etc/nut` and runtime state under `/var/run`. Host shutdown is off by default and needs both `SHUTDOWN_ON_BATTERY_CRITICAL=true` and the host D-Bus socket mount.

The live `/dev/bus/usb` bind lets the container give every host USB device node to its `nut` group ID. If a host group uses that same numeric group ID, its members get read and write access to those devices. Run `docker exec nut-upsd id -g nut` to see the ID. Use a user-namespace remap in Docker, or keep that group ID for a dedicated group on the host.

A user-namespace remap also changes host shutdown. Without the remap, the power-off request comes from root, which `systemd-logind` accepts without asking. With it, logind's default policy asks for admin authentication, which the container cannot provide, so `SHUTDOWN_ON_BATTERY_CRITICAL=true` fails.

## TLS (STARTTLS)

By default (`API_TLS=true`) the server offers TLS through the NUT protocol's `STARTTLS` command, with `DISABLE_WEAK_SSL` set so only TLS 1.2 or later is accepted. A client that sends `STARTTLS` gets an encrypted session. A client that never asks keeps talking without encryption, so turning TLS on breaks no existing client.

The server uses the first of these certificates that applies.

1. Your own certificate. Mount one PEM file holding the certificate followed by its private key at `/etc/nut/upsd.pem`. The container never changes the mount, so a `600 root:root` read-only mount works. At every start it copies the file to `/etc/nut/upsd-mounted.pem`, which `upsd` can read after it drops privileges. A certificate you replace on the host is used from the next restart, so restart the container whenever you renew it.
2. A self-signed certificate. With nothing mounted, the container creates an EC P-256 certificate named `CN=nut-upsd`, valid for 825 days, at the first start and logs its path and SHA-256 fingerprint. It survives restarts until the last third of its life, when a restart creates and logs a new one. A recreate of the container always does. A client that trusts the old one then needs the new one, exported as below.

Once a day the container looks at the certificate `upsd` read when it started, whichever file it came from. From 30 days before the end, or from the last quarter of its life for a certificate that lives for less than 120 days, it logs an error that names the certificate and its end. `NutUpsdContainerError` alerts on that line, once a day. Restart the container to give `upsd` a new certificate.

Whether a client checks the certificate is the client's choice. The [NUT user manual](https://networkupstools.org/documentation.html) describes `upsmon`'s `FORCESSL` and `CERTVERIFY` directives. A client that checks must trust the certificate the server presents. The PEM file inside the container holds the private key and must not leave it, so export only the certificate. The second command runs on your own machine:

```sh
docker exec nut-upsd nut-upsd certificate > upsd.crt
openssl x509 -noout -fingerprint -sha256 -in upsd.crt
```

Compare the SHA-256 fingerprint the second command prints with the one in the container log. You can also mount your own certificate and key from a certificate authority at `/etc/nut/upsd.pem`. A client that skips the check, which is the default for `upsc` and `upsmon`, gets encryption against someone listening on the network, but no protection from someone who impersonates the server.

Set `API_TLS=false` to serve without encryption. No certificate is created, and the server answers `STARTTLS` with an error.

A mounted `upsd.conf.user` owns the TLS directives, and its `LISTEN` line must match as [Configuration](configuration.md#your-own-nut-config-files) says. With `API_TLS=true` the container still creates the certificate, but `upsd` serves it only when your file names it in `CERTFILE`. Without `CERTFILE`, `upsd` serves without encryption and logs no warning at start. Name the copy the container creates at that boot. That is `/etc/nut/upsd-mounted.pem` when you mount `/etc/nut/upsd.pem`, and `/etc/nut/upsd-selfsigned.pem` otherwise. Only one exists per boot, and the other is removed, so a file that names the wrong path fails when `upsd` starts instead of serving an old key.

## What the image contains

NUT, libmodbus and Net-SNMP are built from pinned upstream sources on an Alpine Linux base. `nut-upsd`, which leads them and serves the metrics, is a Go program built from this repository. The Alpine base image, the Go toolchain image, the Go modules and those three source releases are pinned, and [Renovate](https://github.com/renovatebot/renovate) updates the pins. The Alpine packages the image installs are not pinned, and each image build takes their current versions.

| Dependency | Source |
| --- | --- |
| alpine | [Alpine](https://hub.docker.com/_/alpine) |
| github.com/cplieger/go | [GitHub](https://github.com/cplieger/go) |
| golang | [Docker Hub](https://hub.docker.com/_/golang) |
| libmodbus | [GitHub](https://github.com/stephane/libmodbus) |
| netsnmp | [GitHub](https://github.com/net-snmp/net-snmp) |
| nut | [GitHub](https://github.com/networkupstools/nut) |

Four [checked-in backports](../patches/) fix a `NOTIFYCMD` command injection, a USB descriptor out-of-bounds read, and two USB reconnect deadlocks. Each patch header names its upstream commit, and all four go away with NUT v2.8.6. The image embeds a CycloneDX fragment for these source-built components, so scanners include them in the signed release SBOM.

## Accepted scanner findings

- Grype reports CVE-2025-60876 in BusyBox's `wget` applet, which has no fix and which the image does not use.
- hadolint reports unpinned `apk` packages.
- semgrep reports the root user the image needs.

Current results are in the repository's Security tab.
