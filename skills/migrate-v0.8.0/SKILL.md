---
name: podtorrent-migrate-v0.8.0
description: Upgrades an existing PodTorrent node (podtorrent-agent, and podtorrent-comfy-video if used) to v0.8.0, which adds client-uploaded and library LoRAs for image and video models and an optional check that refuses a LoRA that does not fit the model. No manifest changes needed unless the operator wants LoRAs. Runs end to end without questions, backs up first and rolls back if the node doesn't reconnect. Use when a node operator asks to update their node to v0.8.0 or to offer LoRAs.
---

# Migrate a node to v0.8.0

v0.8.0 adds LoRAs for image and video models: clients upload them, operators
can also list LoRAs of their own (library), and a model can declare
`lora.match` so a LoRA that does not fit is refused before any generation.
Everything is opt-in: a node whose manifest has no `lora` block behaves as
before, so upgrade the binaries and restart. Run all steps yourself, in order,
and report at the end. Stop only if a step fails and its rollback doesn't fix
it.

Details: `CHANGELOG.md` (0.8.0) and `docs/comfyui-video.md` ("Client-uploaded
LoRAs"). Coming from before v0.7.1, do the earlier migrations first (list:
https://podtorrent.com/migrate/).
Get this file with
`curl -O https://raw.githubusercontent.com/podtorrent/podtorrent-agent/v0.8.0/skills/migrate-v0.8.0/SKILL.md`.

## Rules

- **Never print, log or ask for the node token.** The agent reads it from its
  existing environment or file; leave that as it is.
- Touch only the agent binaries (or image tag). Leave `manifest.json`, the
  price, the start flags and ComfyUI exactly as they are. Do **not** add a
  `lora` block or `-lora-*` flags: offering LoRAs is the operator's decision.
- Upgrade the agent **before** any `lora` block is ever added to a manifest.
- Don't log or keep prompts, answers, images or LoRA files.

## Steps

1. **Find the setup.** Locate how the node runs (systemd, launchd, Docker,
   a terminal or script), the agent binary or image, and whether
   `podtorrent-comfy-video` runs. Note the current version
   (`podtorrent-agent -version`, or the image tag). Already v0.8.0 → skip to 5.

2. **Back up.** Copy the start script or unit file and the old binaries next
   to the originals with a `.bak-<date>` suffix.

3. **Upgrade.** Take v0.8.0 from
   <https://github.com/podtorrent/podtorrent-agent/releases/tag/v0.8.0> (or
   the `v0.8.0` tag of the container image the node already uses). Pick the
   asset for this OS and architecture and check it against `SHA256SUMS`.
   Replace `podtorrent-agent`, and `podtorrent-comfy-video` if used.

4. **Restart.** Restart through the same mechanism the node already uses.
   If the node exposes metrics (`-metrics-listen`) and requests are in
   flight, wait up to 2 minutes for them to finish first.

5. **Verify.** Within 60 seconds the log shows the link connected and the
   models listed, and `podtorrent-agent -version` says v0.8.0. If it doesn't
   connect, restore the `.bak` files, restart, and tell the user what failed.

## Report

Finish with a short summary, no questions: old → new version, backup
location, whether the node is connected. Add one line: to offer LoRAs (and
optionally refuse ones that do not fit with `lora.match` and
`-lora-match`), see `docs/comfyui-video.md` or ask the user to request that
as a separate task.
