# AutoRipper

Compiled Go web service that automatically detects inserted DVDs and Blu-rays, identifies movies and TV episodes via [TheDiscDB](https://thediscdb.com/) (with local caching), presents editable Plex naming suggestions in a lightweight HTML UI, extracts selected titles via MakeMKV with live progress, verifies outputs with `ffprobe`, and auto-ejects when finished.

## Features

- **Auto-scan on disc insert** via Linux `CDROM_DRIVE_STATUS` polling + `udevadm`/`blkid` fallback.
- **Pure-Go DVD IFO parser** (`VIDEO_TS.IFO` / `VTS_XX_0.IFO`) with exact chapter-timing `Play All` decomposition and duplicate-title aliasing (no `cgo` / `libdvdnav` required).
- **Smart catalog matching:**
  - Exact `globalDiscId` and playlist+size matches (`[catalog match]`).
  - Cross-edition Blu-ray/4K disc matching (e.g., 1080p discs matched against 4K Steelbook entries with distinct episode runtimes + extra corroboration).
  - Automatic all-season fallback when disc volume labels contain studio typos.
  - Local JSON disk cache so TheDiscDB outages don't block ripping.
- **Interactive HTML UI (embedded single binary, zero frontend build step):**
  - Live SSE updates for disc insertion, scanning, and real-time MakeMKV progress (`PRGV`).
  - Re-match against TheDiscDB with a custom show/movie title or season without re-scanning the optical disc.
  - Edit media type (`Episode` / `Movie`), show/movie name, season, episode/range, and episode title with live Plex path preview before clicking **Extract**.
  - Auto-eject on completion (configurable in UI or CLI).
- **Optional bonus features:** Direct TheDiscDB matches for extras and deleted scenes start unchecked on each scan. Use **Include Bonus Features (N)** or check individual titles, then choose **Extract Selected**. You can rip bonuses alone or with a movie or episodes. The button skips existing files, conflicting paths, ambiguous matches and runtime guesses. Bonuses use the catalog title under the movie or show’s `Behind The Scenes`, `Deleted Scenes` or `Other` folder. If all matched primary titles use the same edited show or movie name, new bonuses follow that folder.
- **Optional Gotify push notifications** when a disc rip finishes or fails.

## Container Deployment (Docker / Podman)

1. Copy `.env.example` to `.env` and set your MakeMKV license key and Plex output folder:
   ```bash
   cp .env.example .env
   # Edit .env and set MAKEMKV_KEY, PLEX_OUTPUT_DIR, OPTICAL_SR_DEVICE, OPTICAL_SG_DEVICE
   ```
2. Find the matching `/dev/sr*` and `/dev/sg*` nodes on your server (MakeMKV requires both):
   ```bash
   lsscsi -g   # or: ls -l /sys/class/scsi_generic/sg*/device/block
   ```
   *(Optional: install [`deploy/99-autoripper-optical.rules`](deploy/99-autoripper-optical.rules) on the host for stable `/dev/autoripper-sr` and `/dev/autoripper-sg` symlinks across reboots and USB replugs.)*
3. Build and start:
   ```bash
   docker compose up -d --build
   # or with Podman:
   podman build -t autoripper:latest .
   podman run -d --name autoripper -p 8080:8080 \
     -e MAKEMKV_KEY="T-your-key-here" \
     --device /dev/sr0:/dev/sr0 \
     --device /dev/sg0:/dev/sg0 \
     -v /mnt/media/Videos:/output \
     -v ./data/config:/config \
     -v ./data/state:/state \
     autoripper:latest
   ```
4. Open `http://<server-ip>:8080`.

### Environment Variables

| Variable | Default | Description |
|---|---|---|
| `MAKEMKV_KEY` | *(unset)* | MakeMKV license/beta key written to `settings.conf` (`app_Key`) at startup |
| `MAKEMKV_SDF_STOP` | *(unset)* | Optional LibreDrive exclusion (`*` or drive ID) written to `settings.conf` (`sdf_Stop`) |
| `MAKEMKV_CONFIG_DIR` | `$HOME/.MakeMKV` | Directory where MakeMKV `settings.conf` is stored (`/config/.MakeMKV` in container; custom paths must end with `/.MakeMKV`) |
| `AUTORIPPER_ADDR` | `:8080` | HTTP listen address |
| `AUTORIPPER_ALLOWED_HOSTS` | *(empty)* | Extra trusted `Host` names (comma-separated, e.g. reverse-proxy FQDN); literal IPs, `localhost`, and OS hostname are always allowed |
| `AUTORIPPER_OUTPUT` | `~/Videos` (`/output` in container) | Plex media library root |
| `AUTORIPPER_STAGING` | *(same as output)* | Temporary MakeMKV staging directory. For Compose, use a writable path inside the container, such as `/state/staging`. |
| `AUTORIPPER_DRIVE` | *(auto)* | Optional device path (e.g., `/dev/sr0`) |
| `AUTORIPPER_CACHE` | `~/.cache/autoripper/thediscdb` (`/state/cache` in container) | Local TheDiscDB response cache directory |
| `AUTORIPPER_AUTO_SCAN` | `true` | Automatically scan newly inserted discs |
| `AUTORIPPER_AUTO_EJECT` | `true` | Automatically eject disc after a successful extraction |
| `AUTORIPPER_POLL` | `3s` | Optical drive polling interval |
| `AUTORIPPER_GOTIFY_URL` | *(unset)* | Optional Gotify server base URL (e.g., `https://gotify.example.com`) for rip completion and failure notifications |
| `AUTORIPPER_GOTIFY_TOKEN` | *(unset)* | Gotify application token sent via `X-Gotify-Key` header (required with `AUTORIPPER_GOTIFY_URL`; prefer env var over `-gotify-token` CLI flag) |
| `AUTORIPPER_GOTIFY_PRIORITY` | `5` | Gotify notification priority (`>= 0`) |

## DurpDeploy releases

After a protected `vX.Y.Z` tag publishes its container image, `update-deployment` uses
`CI_JOB_TOKEN` to push a version branch to the [AutoRipper deployment project](https://gitlab.durp.info/durfy/homelab/apps/autoripper).
It requests auto-merge of the image pin after the deployment project's MR checks pass.
The project must allow cross-project job-token pushes from this app, and the user
who started the tag pipeline must be able to merge into its `main` branch.

The app job waits up to 12 minutes for a `vX.Y.Z-rN` deployment tag. If it times
out, check the deployment MR and the deployment project's `main` pipeline.
The deployment tag pipeline creates the DurpDeploy release. Check its
`durpdeploy-release` job if the tag exists but the release is missing.

## Build & Run Locally

```bash
go build -o autoripper ./cmd/autoripper
MAKEMKV_KEY="T-your-key-here" ./autoripper -addr :8080 -output ~/Videos
```

## Test

```bash
go test -race -v ./...
```

## Renovate (Automatic MakeMKV Updates)

`renovate.json` tracks `MAKEMKV_OSS_VERSION` and `MAKEMKV_BIN_VERSION` in `Dockerfile` independently using a custom datasource (`custom.makemkv`). Add this block to your self-hosted Renovate global configuration:

```json
{
  "customDatasources": {
    "makemkv": {
      "defaultRegistryUrlTemplate": "https://forum.makemkv.com/forum/viewtopic.php?f=3&t=224",
      "format": "plain",
      "transformTemplates": [
        "{\"releases\": [$distinct($match($join([releases.version], \"\\n\"), /{{packageName}}-([0-9]+\\.[0-9]+\\.[0-9]+)\\.tar\\.gz/).groups[0]).{\"version\": $}]}"
      ]
    }
  }
}
```

## License

This project is licensed under the [MIT License](LICENSE).
