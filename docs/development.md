# Developing Minimal Firmware Updates

The Go process serves authenticated requests over the PCL extension protocol. The browser registers the same Svelte component in `device_header` and `device_card` and reads the host’s reactive fleet. The server resolves the image again for every confirmed request. The browser never supplies a download URL, command or file path.

## Project layout

The entry point [main.go](../main.go) connects PCL’s standard input and output to the [firmware service](../internal/firmware). The service, its tests and the [OpenAPI schema](../internal/firmware/openapi.json) live together. The manifest points to that schema in the repository. Go embeds it in the binary, so the release needs no separate schema file. The [browser components](../ui/src) build into `dist/ui`.

## Build and install locally

Use Go 1.27.5, Node.js 22.12 or later, npm, Make and `shasum`. The [Prusa Connect SDK](https://github.com/prusa3d/prusa-connect/tree/v0.1.0-beta.4/sdk) is pinned to `0.1.0-beta.4`. From the repository root, on the same OS and architecture as your PCL demo server, run the following commands.

```sh
npm --prefix ui ci --ignore-scripts
make test
make build
```

`make test` runs the Go suite with the race detector and the browser tests with Node. `make build` writes the executable, browser bundle, manifest, license and checksums to `dist/`.

Use PCL’s own web app and simulator with an isolated demo configuration as described in [PCL’s module guide](https://github.com/prusa3d/prusa-connect/blob/v0.1.0-beta.4/docs/src/content/docs/writing-your-first-module.md). Keep physical printers disconnected from the demo. Review the permission checks in [module.yaml](../module.yaml) and the [network access requirements](#network-access) before approving the install. Replace the configuration path below with the demo server’s configuration.

```sh
prusa-connect module add firmware-updates.connect-minimal.nebhale.com@0.3.0 \
  -config /path/to/config.yaml -from "$PWD/dist" -approve
```

Reload PCL once the server picks up the configuration. In **Settings → Extensions**, check that **Minimal Firmware Updates** by **Connect Minimal** is running. The detail URL ends in `/settings/extensions/com.nebhale.connect-minimal.firmware-updates`. In the simulator, select **Upgrade** on a [supported printer](../README.md#supported-printers) and confirm the restart. Follow the [local verification steps](#local-verification) to check the upgrade.

## Firmware selection

[Model matching](../internal/firmware/releases.go) uses PCL’s [printer profiles](https://github.com/prusa3d/prusa-connect/blob/v0.1.0-beta.4/internal/printer/profile/profiles.json) and exact filenames from [Prusa’s Buddy releases](https://github.com/prusa3d/Prusa-Firmware-Buddy/releases). The SDK normalizes `COREONE`, `Core One` and `CoreOne` to the same model. Device type codes such as `7.1.0` must match exactly. The printer’s display name has no effect.

| PCL model | Official image family |
| --- | --- |
| `CoreOne` | `COREONE_COREONE+GEN2` |
| `CoreOne_INDX` | `COREONE_COREONE+GEN2_INDX` |
| `CoreOneL` | `COREONEL_COREONEL+` |
| `CoreOneL_INDX` | `COREONEL+_INDX` |
| `MK3.5`, `MK3.5S` | `MK3.5_MK3.5S` |
| `MK3.9`, `MK3.9S`, `MK4`, `MK4S` | `MK4_MK4S_MK3.9_MK3.9S` |
| `XL` | `XL_XL+` |

The installed firmware must be stable and at least 6.4.0. The extension searches the 30 most recent releases for the highest newer stable version for each family. An INDX-only release can’t displace a matching standard release. Build metadata such as `+17496` doesn’t affect version order. Drafts, prereleases, unrecognized versions, ambiguous matches and images without a verified source and digest are excluded. MINI firmware requires a language choice and iX has no verified image mapping.

## Network access

Allow outbound HTTPS from the PCL server to the two hosts declared in [module.yaml](../module.yaml).

- `api.github.com` provides the release list and accepts firmware requests by asset ID after confirmation.
- `release-assets.githubusercontent.com` delivers the file when GitHub redirects the download. Blocking this host can prevent upgrades even when hourly checks work.

GitHub sees the server’s IP address, extension version, release requests and cache validators. The public asset ID identifies a firmware file and can reveal the printer family. The extension sends no printer IDs, serial numbers, print files or PCL credentials to GitHub.

## Release checks and installation

All printers share a persistent [release cache](../internal/firmware/cache.go). PCL starts the hourly check when it configures the extension. The server uses conditional GitHub requests, honors rate limits and revalidates a confirmed selection when allowed. Readers can still use the current snapshot during a refresh. A failed revalidation stops the upgrade.

When a supported stable offer changes, the `catalog` endpoint emits `<namespace>.releases.changed` with an empty payload. Both views share a subscription through `host.client.events()`. Each browser reads `GET /updates` under the current user on load and after changes. The Go tests advance a virtual clock to check scheduling with no open pages. The UI tests cover missed events and changes during an in-flight read.

After confirmation, the [upgrade service](../internal/firmware/upgrade.go) rechecks the printer and selected release. Printers that need the same GitHub asset ID and SHA-256 digest share one download. The [image cache](../internal/firmware/images.go) keeps the verified file in the module’s private `images/` directory for 24 hours from download, including across restarts. Each attempt gets a separate file in `print/` so PCL can delete it after delivery. The service checks the size and SHA-256 as it writes each copy. A stale or corrupt image triggers a fresh download.

On startup and as files expire, the extension removes regular `buddy-*.bbf` files older than 24 hours from both directories. This also clears partial downloads and transfer files left behind by a crash.

For a new download, the server builds the [GitHub release asset request](https://docs.github.com/en/rest/releases/assets#get-a-release-asset) from the fixed Prusa Buddy repository and the numeric asset ID. Each download uses one API request with `Accept: application/octet-stream`. GitHub can stream the file directly or redirect once to `https://release-assets.githubusercontent.com`. The extension rejects redirects on release list requests and ignores download URLs in release metadata.

### One confirmation, short requests

PCL [limits ordinary module calls to ten seconds](https://github.com/prusa3d/prusa-connect/blob/v0.1.0-beta.4/internal/extension/supervisor/policy.go#L26-L27). The [host accepts device calls as a user only during their request](https://github.com/prusa3d/prusa-connect/blob/v0.1.0-beta.4/internal/app/resourcehost/modules.go#L687-L704). Each route has an eight-second budget. Release validation and image preparation run in a background worker. The module needs no standing device or storage permissions.

| Route | Behavior |
| --- | --- |
| `POST /upgrade/{id}` | Validate the selection, printer, permissions and USB drive. Reserve the printer and return `202`. Prepare a verified copy from the cache or a new download. |
| `GET /progress` | Read the caller’s attempts and reconcile the reported version after restart. This route never starts a copy or sends a command. |
| `POST /upgrade/{id}/copy` | Record a PCL event cursor, recheck the printer and ask PCL to send the private file to a fresh USB path. PCL returns a transfer ID and owns the copy. |
| `POST /upgrade/{id}/install` | Replay the matching PCL transfer receipt, check the USB file size and recheck the release, device and permissions. Claim the flash once and issue `core.command.flash`. |

The [service](../internal/firmware/progress.go) keeps one attempt per printer in memory. The browser supplies the attempt ID to advance a step. The server checks the original caller, printer, attempt ID, deadline and current phase before accepting it. Only one tab can claim each step. Closing every tab lets the current download or copy finish. The next device operation waits for the same user to reopen PCL. A pending confirmation expires ten minutes after it was accepted. Restarting the extension discards pending attempts and does not replay commands.

The `progress` endpoint emits `<namespace>.upgrade.changed` without any payload identifying the user or printer. Both slots share [one controller](../ui/src/progress.js). It restores state on load, consumes PCL’s transfer progress and settlement events, and reads transfer records on reconnect or lost continuity. Browsers show the bar without a numeric label. The spinner covers installation and reconnection. A receipt must confirm a successful transfer of the expected byte count. A missing receipt or lost replay cursor stops installation even if a file of the right length exists.

The five-minute verification window starts when the service issues the command. Device events trigger a fresh read. The row clears on a connected printer reporting the matching model and target version. Failures appear inline for 30 seconds.

After a lost response, the browser reads the attempt again. If the same step is still pending, the row says **Reload to continue**. Reloading can claim a pending step, but once the server has issued the flash command the browser can only observe the result.

Prusa’s [firmware guide](https://help.prusa3d.com/article/how-to-update-firmware-core-one-l-core-one-core-one-indx-mk4-s-mk3-9-s-mk3-5-s-xl_453086) describes both manual and remote updates. The remote flow still needs a USB drive in the printer. [PCL passes the selected path](https://github.com/prusa3d/prusa-connect/blob/v0.1.0-beta.4/internal/connector/xbuddy/flash.go) and [Buddy requests a restart](https://github.com/prusa3d/Prusa-Firmware-Buddy/blob/v9.2.0/src/marlin_stubs/M997.cpp). The simulator cannot establish which prompts a physical printer will show.

## Local verification

The review captures use PCL and its SDK at `0.1.0-beta.4`. The demo fleet uses two simulated `CoreOne` devices reporting `8.0.3+17231` and `9.2.0+17496`. The stock simulator records a flash request. For the end-to-end check, the temporary simulator also disconnected and reported the target firmware on its next connection. The web app and slot components were unchanged.

- Verify that the empty card outlet and its single-child parent measure zero pixels. PCL gives cards in a grid row equal heights. Filter to one printer to check its natural height.
- Compare the current printer’s tab position with PCL running without the extension. Its native firmware field must remain visible in **Printer → Details**.
- Check mouse clicks, Tab, Enter and cancellation on a [narrow card](screenshots/narrow.png). Confirm that the rest of the card still navigates and that [dark mode](screenshots/card-dark.png) uses PCL’s link color.
- Use a paced download and PCL’s `-transfer-rate` demo option to stretch each step beyond ten seconds. Close every tab during download and upload, then reopen PCL with the same account. Repeat with two tabs open. Verify one transfer, one simulated flash request and the exact USB path.
- Check that [Downloading](screenshots/downloading.png) and [Uploading](screenshots/uploading.png) use the native progress bar. [Installing](screenshots/installing.png) and [Waiting for printer](screenshots/waiting.png) use the native spinner. Check both slots on reconnect and verify that a matching version clears the row.

## Pull requests

Submit every change through a pull request. Wait for [CI](../.github/workflows/ci.yml) to pass before merging. Without branch protection, GitHub allows a merge even if checks fail. CI checks the three version declarations, Go formatting and dependencies, runs `go vet` and both test suites, builds the local package and verifies its checksums.

[Dependabot](../.github/dependabot.yml) checks Go modules, the UI’s npm dependencies and GitHub Actions at 3 a.m. Pacific on weekdays. It groups minor and patch updates by ecosystem and opens up to five version update PRs per ecosystem at a time. Review changes to the pinned Prusa workflow and action together.

## Marketplace releases

Use **Minimal Firmware Updates** as the display title and `minimal-firmware-updates` for the manifest name, executable prefix and SDK handshake. PCL derives the instance `sink:minimal-firmware-updates` and private directory `module-data/minimal-firmware-updates/` from the manifest name.

The Go module path is `firmware-updates.connect-minimal.nebhale.com`. PCL and the marketplace reverse its DNS labels to derive `com.nebhale.connect-minimal.firmware-updates`. Keep the path stable and free of slashes. A path after the host would add an `aux` label to the ID.

Keep `main.go` beside `module.yaml` so the [marketplace builder](https://github.com/prusa3d/prusa-connect-marketplace-publish/blob/main/.github/workflows/publish.yml) can build the root package with `go build .`.

### One-time setup

1. Follow [Prusa’s publishing guide](https://plugin-marketplace.prusa3d.com/docs/connect/github-actions) to register an RSA public signing key in the marketplace author console. Keep the private key outside the repository.
2. Create a GitHub environment named `release`. Allow deployments only from tags matching `v*` and configure required reviewers where available. Store the private PEM as the environment secret `PRUSA_CONNECT_EXTENSION_SIGNING_KEY`.
3. In **Trusted publishing**, register the Prusa Connect extension `com.nebhale.connect-minimal.firmware-updates` with repository `Connect-Minimal/firmware-updates`, workflow file `release.yml` and environment `release`.

### Cut a release

1. In a PR, set the same version in [module.yaml](../module.yaml), [module.go](../internal/firmware/module.go) and [openapi.json](../internal/firmware/openapi.json). Review the README, supported platforms, permissions and network access.
2. After merging, publish a GitHub release tagged `v<version>` at the reviewed commit. Describe the changes in the GitHub release notes. Prusa uses those notes for the marketplace release history. A GitHub prerelease selects the beta channel for the extension. Both channels offer only stable printer firmware.
3. The [release workflow](../.github/workflows/release.yml) reruns CI on the tag and checks that its commit belongs to the default branch. Prusa’s builder compiles every declared platform, bundles the UI, signs the package, records provenance and submits the package and source for [marketplace review](https://plugin-marketplace.prusa3d.com/docs/connect/what-is-an-extension).
4. The final job reuses the same binaries and UI to recreate `minimal-firmware-updates-<version>.tar.gz`. It attaches the file to the GitHub release only if its SHA-256 matches the submitted archive. Both signing jobs use the `release` environment and may need approval. If only the attachment fails, rerun the failed job within the builder’s three-day artifact retention window to avoid a second submission.

## Visual identity

Use the [Connect Minimal wordmark](brand/connect-minimal.svg) at 32 pixels high. Its orange accent is `#fa6831`. The wordmark and the [monochrome bolt and drive](brand/minimal-firmware-updates.svg) follow the reader’s color scheme in documentation and marketplace materials. In PCL, use only the native theme and controls.

On GitHub, the README and organization profile use the [square icon](brand/icon.png). Upload the [wide image](brand/social-preview.png) under **Settings → Social preview**. Both PNGs have editable SVGs beside them.
