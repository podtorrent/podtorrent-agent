---
name: podtorrent-migrate-v0.9.0
description: Upgrades an existing PodTorrent node (podtorrent-agent, and podtorrent-comfy-video if used) to v0.9.0, which adds optional per-size video prices (price.per_video_second_by_size). No manifest changes needed unless the operator wants to price video by size. Runs end to end without questions, backs up first and rolls back if the node doesn't reconnect. Use when a node operator asks to update their node to v0.9.0 or to price video by size.
---

# Migrate a node to v0.9.0

v0.9.0 lets a video model be priced per output size: the manifest's `price`
may carry `per_video_second_by_size` (for example `{ "832x480": 0.04,
"1280x720": 0.08 }`), so clients can try cheap small drafts and then pay the
full rate for the final clip. It is opt-in: a node whose manifest has no such
map behaves as before, so upgrade the binaries and restart. Run all steps
yourself, in order, and report at the end. Stop only if a step fails and its
rollback doesn't fix it.

Details: `CHANGELOG.md` (0.9.0) and `docs/operator-guide.md` (`price`). Coming from before v0.7.1, do the earlier migrations first (list:
https://podtorrent.com/migrate/).
Get this file with
`curl -O https://raw.githubusercontent.com/podtorrent/podtorrent-agent/v0.9.0/skills/migrate-v0.9.0/SKILL.md`.

## Rules

- **Never print, log or ask for the node token.** The agent reads it from its
  existing environment or file; leave that as it is.
- Touch only the agent binaries (or image tag). Leave `manifest.json`, the
  price, the start flags and ComfyUI exactly as they are. Do **not** add a
  `per_video_second_by_size` map: pricing is the operator's decision, and the
  network must support it first.
- Upgrade the agent **before** any size map is ever added to a manifest.
- Don't log or keep prompts, answers, images or LoRA files.

## Steps

1. **Find the setup.** Locate how the node runs (systemd, launchd, Docker,
   a terminal or script), the agent binary or image, and whether
   `podtorrent-comfy-video` runs. Note the current version
   (`podtorrent-agent -version`, or the image tag). Already v0.9.0 → skip to 5.

2. **Back up.** Copy the start script or unit file and the old binaries next
   to the originals with a `.bak-<date>` suffix.

3. **Upgrade.** Take v0.9.0 from
   <https://github.com/podtorrent/podtorrent-agent/releases/tag/v0.9.0> (or
   the `v0.9.0` tag of the container image the node already uses). Pick the
   asset for this OS and architecture and check it against `SHA256SUMS`.
   Replace `podtorrent-agent`, and `podtorrent-comfy-video` if used.

4. **Restart.** Restart through the same mechanism the node already uses.
   If the node exposes metrics (`-metrics-listen`) and requests are in
   flight, wait up to 2 minutes for them to finish first.

5. **Verify.** Within 60 seconds the log shows the link connected and the
   models listed, and `podtorrent-agent -version` says v0.9.0. If it doesn't
   connect, restore the `.bak` files, restart, and tell the user what failed.

## Report

Finish with a short summary, no questions: old → new version, backup
location, whether the node is connected. Add one line: to price video by size, set `price.per_video_second_by_size`
in the manifest (the sizes must be ones the engine adapter allows, e.g. its
`-sizes` flag) or ask the user to request that as a separate task.
