# Security Policy — Allod

Security and data ownership are the primary design principles of Allod. We welcome responsible security vulnerability reports from researchers and community members.

## Supported Versions

Only the latest release tag on the `main` branch is supported with security patches and bugfixes. Prior to the first stable tag release, only the `main` branch is supported.

| Version | Supported          |
| :---    | :---               |
| Latest tag on `main` (or `main` branch pre-tag) | :white_check_mark: |
| Older releases     | :x:                |

## Privilege Boundary Architecture

Allod is designed with strict privilege separation:
1. **Unprivileged Web Panel (`allod-panel`)**: Runs entirely as a rootless systemd user service with zero direct block-device access. Self-updates compile the helper binary unprivileged; root installation requires explicit sudo.
2. **Root Helper Daemon (`allod-helperd`)**: Accepts only a closed 26-action whitelist (see [Root Helper Socket API](docs/en/reference/helper-api.md)) over a local UNIX socket (`/run/allod/helper.sock`, mode `0666`) authenticated via kernel peer credentials (`SO_PEERCRED`), where group `allod` contains strictly only the user running the panel (or root UID 0).
3. **System Groups**: `allod` grants access strictly to the root helper (panel user only); `allod-data` grants shared data storage access across services and shares.
4. **Immutable Federated Backups**: Remotely accepted backups run in append-only mode (`rest-server --append-only`), ensuring a compromised node cannot delete existing historical backups from peer nodes. *Note (Known Limitation)*: Currently, `rest-server` runs with `--append-only --no-auth`, with port binding restricted strictly to the WireGuard mesh interface (`wt0`) or loopback; automated scheduling, per-peer `htpasswd` credentials, and restore verification remain under development.

## Reporting a Vulnerability

If you discover a security vulnerability in Allod, please **do not open a public GitHub issue**.

Please report vulnerabilities privately via:
* **GitHub Security Advisories**: Navigate to the repository's **Security** tab and click **Report a vulnerability** to submit a confidential report.

### Response Timeline
* **Initial Acknowledgement**: Best effort by the maintainer (typically within 7 days).
* **Fix & Coordinated Disclosure**: Once a remediation is verified on `main`.

## Scope & Exclusions
* Denial of service attacks against personal nodes behind rate limits are out of scope unless they bypass the root privilege boundary.
* Physical access attacks against unencrypted local hardware are out of scope.
