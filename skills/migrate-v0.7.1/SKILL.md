---
name: podtorrent-migrate-v0.7.1
description: Upgrades an existing PodTorrent node (podtorrent-agent, and podtorrent-comfy-video if used) to v0.7.1, which cancels a video job the engine never finishes after 5 minutes instead of holding its slot for 6 hours. No manifest changes needed. Runs end to end without questions, backs up first and rolls back if the node doesn't reconnect. Use when a node operator asks to update their node to v0.7.1 or when a video node looks permanently busy.
---

# Migrate a node to v0.7.1

> **This migrates to v0.7.1 only.** Newer versions exist: after this one, continue
> with the next in the list at <https://podtorrent.com/migrate/> (the newest is
> <https://podtorrent.com/migrate/latest>), in order. Setting up a new node from
> scratch? Use <https://podtorrent.com/skills/install> instead, which installs
> the newest version.

v0.7.1 is a small patch. A video job that the engine never finishes now holds
its slot for at most 5 minutes (it was 6 hours). On timeout the agent cancels
the job on the engine (`DELETE /v1/videos/{id}`), reports it failed and frees
the slot, so a hung render no longer makes the node look busy. There are no
manifest or flag changes: upgrade the binaries and restart. Run all steps
yourself, in order, and report at the end. Stop only if a step fails and its
rollback doesn't fix it.

Details: `CHANGELOG.md` (0.7.1). Coming from before v0.7.0, do the
[v0.7.0 migration](https://podtorrent.com/migrate/v0.7.0) first.
Get this file with
`curl -O https://raw.githubusercontent.com/podtorrent/podtorrent-agent/main/skills/migrate-v0.7.1/SKILL.md`.

## Rules

- **Never print, log or ask for the node token.** The agent reads it from its
  existing environment or file; leave that as it is.
- Touch only the agent binaries (or image tag). Leave `manifest.json`, the
  price, the start flags and ComfyUI exactly as they are. No system packages
  or drivers.
- Don't log or keep prompts, answers or images.

## Steps

1. **Find the setup.** Locate how the node runs (systemd, launchd, Docker,
   a terminal or script), the agent binary or image, and whether
   `podtorrent-comfy-video` runs. Note the current version
   (`podtorrent-agent -version`, or the image tag). Already v0.7.1 → skip to 5.

2. **Back up.** Copy the start script or unit file and the old binaries next
   to the originals with a `.bak-<date>` suffix.

3. **Upgrade.** Take v0.7.1 from
   <https://github.com/podtorrent/podtorrent-agent/releases/tag/v0.7.1> (or
   the `v0.7.1` tag of the container image the node already uses). Pick the
   asset for this OS and architecture and check it against `SHA256SUMS`.
   Replace `podtorrent-agent`, and `podtorrent-comfy-video` if used.

4. **Restart.** Restart through the same mechanism the node already uses.
   If the node exposes metrics (`-metrics-listen`) and requests are in
   flight, wait up to 2 minutes for them to finish first.

5. **Verify.** Within 60 seconds the log shows the link connected and the
   models listed, and `podtorrent-agent -version` says v0.7.1. If it doesn't
   connect, restore the `.bak` files, restart, and tell the user what failed.

## Check the render time

A video job now fails if the engine takes more than 5 minutes. Look at how
long the node's recent renders take (the engine's own logs or history). If a
normal clip takes close to or more than 5 minutes (for example a long clip on
the highest quality mode), tell the user: those jobs would be cancelled. Don't
change anything yourself; the limit is `agent.Config.MaxJobTime` in the agent
library and isn't a manifest setting.

## Report

Finish with a short summary, no questions: old → new version, backup
location, whether the node is connected, and the longest recent render time
if you could find it.
