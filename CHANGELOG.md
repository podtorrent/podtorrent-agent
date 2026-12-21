# Changelog

## Unreleased

- `podtorrent-comfy-video` reports real progress for running video jobs. It
  follows ComfyUI's websocket (`/ws`, `progress` and `executing` events for
  the prompts it queued) and turns them into 0–99 %: the sampler steps make up
  most of the bar, decode and save after them the rest, several sampler passes
  never move it back, and only `completed` is 100. Without the websocket (an
  older ComfyUI, or a proxy) a running job reports 50, as before. Prompts are
  now queued with a client id of the adapter's own. The spec says what
  `progress` means for video jobs (additive). Nothing about prompts or outputs
  is logged or stored.

## 0.9.0 (2026-12-14)

- Video pricing by size (spec: "Pricing by size"; additive). New optional
  `price.per_video_second_by_size`, a map of `WIDTHxHEIGHT` to USD per second;
  its keys are the sizes the model accepts, and `per_video_second` is then
  required as the rate for a request without a size. The manifest check
  validates it. A video receipt's `size` is `WIDTHxHEIGHT`, the size actually
  rendered. When a video request omits `seed` the network may add one; the
  node uses the one it gets. A node without the map is unaffected.
  **Declare the map only once the network you connect to supports it.**

## 0.8.0 (2026-12-11)

- Client-uploaded LoRAs for image and video models (spec: "LoRAs"; additive).
  New optional manifest block `models[].lora`; link messages `lora_put`,
  `lora_drop`, `lora_ready`, `lora_error`; `status.loras`, `welcome.lora_hosts`;
  a `loras` field on image and video requests and on receipts. A node offering
  it downloads each LoRA from a signed `https` URL on the network's host (the
  one URL the agent fetches) and streams it to the engine, which checks its hash
  and that it is a safetensors file. The agent keeps what the engine holds,
  evicts the least recently used within `cache_bytes`, and holds a LoRA while a
  request runs. `podtorrent-comfy-video` gains `-lora-dir`, `-lora-slots` and
  `-max-lora-bytes`, and the `{{lora1}}`, `{{lora1_scale}}`, … placeholders.
  **Upgrade the agent before adding `lora` to a manifest.** See
  `docs/comfyui-video.md`.
- Library LoRAs: an operator lists LoRAs of their own in `lora.library`, which
  every client may name without uploading (spec: "Library LoRAs").
- Refuse a LoRA that does not fit the model before any generation starts:
  optional `lora.match` in the manifest (`key_contains_any`,
  `key_contains_none`, `dims`; spec: "Does it fit?"). Only tensor names and
  shapes in the safetensors header are read. The agent checks each `lora_put`
  while it streams (stopping at the header, answering `lora_error`), and
  `podtorrent-comfy-video` (new flag `-lora-match`) checks again before it
  queues a request, so library files are covered; the request gets a 400 naming
  the LoRA's `sha256`. Absent `match` means no check; networks that do not know
  the field ignore it.

## 0.7.1 (2026-12-06)

- A video job that the engine never finishes now holds its slot for at most
  5 minutes (was 6 hours). On timeout the agent cancels the job on the
  engine (`DELETE /v1/videos/{id}`), reports it failed and frees the slot, so
  a hung render no longer makes the node look busy. Configurable with
  `agent.Config.MaxJobTime`.

## 0.7.0 (2026-12-05)

- Video and image APIs follow OpenAI's, with the fields models actually
  take. Protocol changes are additive (see `spec/protocol-v0.md`: "Model
  parameters", "Reference images", "Images", "Video requests"); nodes and
  networks that don't know them keep working.
- Manifest: optional `models[].inputs` (`image`, `mask`) and
  `models[].params` (extra request fields a model accepts, with type,
  bounds, enum and default), `modality: image` and `price.per_image`.
  **Upgrade the agent before adding these fields**: an older agent drops
  them.
- New requests the agent forwards: `POST /v1/images/generations` and
  `/v1/images/edits` (receipts count `images`), `GET /v1/videos` (list),
  `DELETE /v1/videos/{id}`, `POST /v1/videos/{id}/remix`, and plain
  `name=value` queries such as `?variant=thumbnail`.
- A video job the engine no longer knows (deleted or expired) now ends as
  failed at once and frees its slot, instead of holding it for hours.
- `podtorrent-comfy-video`: reference images and masks (`{{image}}`,
  `{{mask}}`, inline `data:` URLs only, deleted after the job with
  `-input-dir`), extra parameters (`-params`, `{{name}}` placeholders),
  a client's `seed`, image models (`-modality image`), video list and
  delete. Request fields nobody declared now get a 400 that names them
  instead of being dropped. `<mode>-image` workflows serve requests that
  carry an image.
- `pkg/manifest`: `Param` type and validation (additive).

## 0.6.0 (2026-11-21)

- Breaking for Go importers: the module path and container image moved to
  the `podtorrent` org (`github.com/podtorrent/podtorrent-agent`).
- Manifest: optional `pipeline` field for layer-split models.
- exo clusters (`-engine-kind exo`, `node.Config.Engine`): a whole exo
  cluster serves as one node. The agent offers only the models exo has
  loaded (read from `GET /state/instances` and `/state/runners` every 5 s),
  refuses requests with remote `url`/`image_url` values (exo would fetch
  them from the operator's network), and fails a stream that sends no event
  within `-first-event` (default 1 min) so the network can retry it.
  `scripts/exo-port-guard.sh` closes exo's port to all but the cluster's
  Macs. See `docs/exo.md`. No protocol change.

## 0.5.0 (2026-10-31)

- Public Go API in `pkg/` for programs built on the agent, such as a
  desktop app: `pkg/manifest` (load, validate, save), `pkg/engine` (check
  the engine's models, test a streamed chat, mock engine), `pkg/node` (run
  the agent in-process, status as values) and `pkg/selftest` (conformance
  checks of a setup on loopback). No new dependencies.
- Fixed: a manifest change made while the agent was connecting (between
  `hello` and the first `status`) was not sent to the network until the next
  reconnect.

## 0.4.0 (2026-10-27)

- `podtorrent-comfy-video`: serves the video job API in front of a ComfyUI
  workflow (exported in API format, with placeholders for prompt, size,
  frames and seed), so ComfyUI video models can join without an adapter of
  their own. Quality modes as named workflows, jobs kept across restarts,
  clips deleted after `-keep` when given the output folder, and frame
  grids of n×multiple+offset (`-frame-multiple`, `-frame-offset`). See
  `docs/comfyui-video.md`.
- Video generation (spec: Video): models may set `modality: "video"` and
  `price.per_video_second`. The agent forwards `POST /v1/videos`, holds the
  slot until the engine finishes the job (checked every `JobPoll`, 2 s), then
  sends a receipt with `video_seconds` and `size`. Job status and content
  (`GET /v1/videos/{id}`, `/content`) take no slot; content goes as base64
  `response_chunk`s (`encoding: "base64"`).
- Mock engine runs fake video jobs; mock network routes `/v1/videos`.
- `docs/agent-prompts.md`: prompts for an operator's coding agent to survey
  the engine, write a video job adapter, and test the node locally.

## 0.3.0 (2026-10-25)

- Manifest: optional declared `power_watts`, node-wide or per model, passed
  to the network for tokens per watt on the operator dashboard.

## 0.2.0 (2026-10-25)

- Signed receipts: the agent makes an Ed25519 key at start, sends it in
  `hello`, signs a `receipt` (token counts only) after each response, and
  checks the network's countersigned receipt. New metric
  `podtorrent_agent_network_receipts_total`. The mock network countersigns.

## 0.1.0 (2026-10-24)

- Outbound WebSocket link with reconnect and status heartbeat.
- Forwarding of `/v1/chat/completions`, streaming and cancel.
- Manifest with per-model slots; engine check at start.
- Protocol spec v0.
- Mock engine and mock network.
- Inbound mode (`-listen`), with TLS and mutual TLS.
- Manifest reload without restart (file change or SIGHUP), sent as a
  `manifest` message.
- Prometheus metrics (`-metrics-listen`).
- `podtorrent-conformance` tool for checking any node implementation.
- Default network: `wss://api.podtorrent.com/v0/node/connect`.
- Manifest: tiers, batch and cached-input prices, per-model prices,
  `interactive_reserve`, `cached_prompts`.
