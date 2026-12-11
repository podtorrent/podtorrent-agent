---
name: podtorrent-migrate-v0.7.0
description: Upgrades an existing PodTorrent node (podtorrent-agent, and podtorrent-comfy-video if used) to v0.7.0 and, where the node's models need it, declares reference images, extra request parameters and image models in manifest.json. Runs end to end without questions, backs up first and rolls back if the node doesn't reconnect. Use when a node operator asks to update their node to v0.7.0 or to support image inputs or richer video parameters.
---

# Migrate a node to v0.7.0

> **This migrates to v0.7.0 only.** Newer versions exist: after this one, continue
> with the next in the list at <https://podtorrent.com/migrate/> (the newest is
> <https://podtorrent.com/migrate/latest>), in order. Setting up a new node from
> scratch? Use <https://podtorrent.com/skills/install> instead, which installs
> the newest version.

v0.7.0 adds image inputs, extra model parameters and image models. Every
change is additive: a node that changes nothing keeps working. Run all steps
yourself, in order, and report at the end. Stop only if a step fails and its
rollback doesn't fix it.

Details: `CHANGELOG.md` (0.7.0), `spec/protocol-v0.md` ("Model parameters",
"Reference images", "Images"), `docs/comfyui-video.md`.
Get this file with
`curl -O https://raw.githubusercontent.com/podtorrent/podtorrent-agent/main/skills/migrate-v0.7.0/SKILL.md`.

## Rules

- **Never print, log or ask for the node token.** The agent reads it from its
  existing environment or file; leave that as it is.
- Touch only the agent binaries (or image tag), the manifest, and the comfy
  adapter's start flags. No system packages, drivers or ComfyUI changes.
- Keep every existing field. Add; don't rewrite or reorder.
- Don't log or keep prompts, answers or images.

## Steps

1. **Find the setup.** Locate how the node runs (systemd, launchd, Docker,
   a terminal or script), the agent binary or image, the manifest path, and
   whether `podtorrent-comfy-video` runs. Note the current version
   (`podtorrent-agent -version`, or the image tag). Already v0.7.0 → skip to 4.

2. **Back up.** Copy the manifest, the start script or unit file, and the old
   binaries next to the originals with a `.bak-<date>` suffix.

3. **Upgrade.** Take v0.7.0 from
   <https://github.com/podtorrent/podtorrent-agent/releases/tag/v0.7.0> (or
   the `v0.7.0` tag of the container image the node already uses). Pick the
   asset for this OS and architecture and check it against `SHA256SUMS`.
   Replace `podtorrent-agent`, and `podtorrent-comfy-video` if used.
   **Upgrade first:** an older agent silently drops the new manifest fields.

4. **Declare what each model takes** (skip models with no sign of these):
   - *Reference image:* the model's ComfyUI workflow contains `{{image}}`
     (or a `-image` variant is configured) → add `"inputs": ["image"]`, plus
     `"mask"` if it uses `{{mask}}`.
   - *Extra parameters:* a params file is passed with `-params`, or the
     workflow has `{{name}}` placeholders beyond the standard ones → copy the
     same list into `"params": [...]` (name, type, min/max, enum, default,
     required).
   - *Image model* (a workflow that saves an image, run with
     `-modality image`) → `"modality": "image"` and `price.per_image`
     (reuse the model's per-second price converted sensibly, or `0` if the
     node serves for free; say which in the report).
   - Text models and engines you can't inspect: change nothing.

5. **ComfyUI adapter.** If reference images are in use, start the adapter
   with `-input-dir <ComfyUI>/input` (uploads are deleted after the job) and
   `-params params.json` if there are extra parameters.

6. **Validate.** Check the JSON parses. Then start the new agent
   once with the same flags and the manifest in a scratch copy: it validates
   the manifest and checks the engine before connecting, and names any bad
   field. Fix what it names. Never leave an invalid manifest in place of the
   old one.

7. **Restart.** Restart through the same mechanism the node already uses.
   If the node exposes metrics (`-metrics-listen`) and requests are in
   flight, wait up to 2 minutes for them to finish first.

8. **Verify.** Within 60 seconds the log shows the link connected and the
   models listed. If it doesn't, restore the `.bak` files, restart, and
   tell the user what failed.

## Report

Finish with a short summary, no questions: old → new version, the manifest
diff (token never shown), what was added per model, backup location, and
whether the node is connected. If you left a model unchanged because you
couldn't tell what it accepts, name it and say how to add the field.
