# PodTorrent node protocol, v0

Status: draft, phase 1. Anything that implements this document is a valid
PodTorrent node; `podtorrent-agent` is the reference implementation, and
`podtorrent-conformance` checks any implementation against it.

## Transport

There are two ways to open the link. Everything after the WebSocket is open
is identical: the node always sends `hello` first.

**Outbound mode (default).**

- The node opens **one outbound WebSocket** to the network:
  `wss://<network>/v0/node/connect`. In production this is always TLS
  (`wss://`). Local test servers may use `ws://`.
- The node authenticates with its node token:
  `Authorization: Bearer <node token>`.

**Inbound mode.** For operators who don't allow outbound connections, or want
the link on their own network:

- The node listens on `https://<node>/v0/node/connect` and the network dials
  it, sending `Authorization: Bearer <node token>`. The node must reject any
  other token.
- Over the internet (`public`), the node should require the network's client
  certificate (mutual TLS). Over a private link (`cloudflare_tunnel`,
  `wireguard`), the link itself provides the protection and plain HTTP behind
  it is acceptable.
- The network re-dials within a minute after a disconnect. If a second
  connection arrives, the node should close the first.

**Both modes:**

- Every WebSocket message is one **text frame holding one JSON object** with a
  `type` field. Unknown `type`s must be ignored (forward compatibility).
- Keepalive: either side may send WebSocket pings; the node also sends a
  `status` message at least every 30 s. The network drops a node that has sent
  nothing for 90 s.
- On disconnect the node reconnects with exponential backoff (1 s up to 60 s).
  Requests in flight on a dropped link are failed by the network and may be
  retried elsewhere before any token reached the client.

## Messages

### node → network

`hello` — first message after connecting.

```json
{ "type": "hello", "protocol": 0, "agent": "podtorrent-agent/0.5.0",
  "manifest": { ...see Manifest... }, "receipt_key": "<base64 Ed25519 public key>" }
```

`receipt_key` is optional: a node that sends it signs receipts (see Receipts).

`status` — free capacity, in total and per model. Sent after `hello`, whenever
it changes, and every 30 s. The network routes on `free_by_model`.

```json
{ "type": "status", "free_slots": 31,
  "free_by_model": { "meta-llama/llama-3.3-70b": 31 } }
```

`loras` is optional: the sha256 of the LoRAs the node holds and will accept
requests for (see LoRAs), most recently used first, at most 256. A node that
holds none, or whose models do not declare `lora`, omits it. A node sends a
fresh `status` whenever the list changes, and after it refuses a request that
named a LoRA.

`manifest` — the node's manifest changed (for example the operator added a
model). Replaces the one from `hello`; followed by a `status`. Requests in
flight are unaffected.

```json
{ "type": "manifest", "manifest": { ...see Manifest... } }
```

`lora_ready` — the node holds a LoRA the network asked it to fetch (see
LoRAs). Sent in reply to `lora_put`, also when the node already held it.

```json
{ "type": "lora_ready", "sha256": "9c1e…" }
```

`lora_error` — the node could not take a LoRA. `message` is short and holds no
URL.

```json
{ "type": "lora_error", "sha256": "9c1e…", "message": "too large" }
```

`response_start` — the engine answered a request.

```json
{ "type": "response_start", "id": "req_123", "status": 200,
  "headers": { "content-type": "text/event-stream" } }
```

`response_chunk` — part of the engine's response body, in order. `data` is the
body bytes as a UTF-8 string (OpenAI responses are JSON or SSE text).

```json
{ "type": "response_chunk", "id": "req_123", "data": "data: {...}\n\n" }
```

For binary bodies (video content) the node sets `"encoding": "base64"` and
`data` is the bytes in standard base64. Each chunk is encoded on its own.
Without `encoding`, `data` is UTF-8 text as above.

`response_end` — the response finished.

```json
{ "type": "response_end", "id": "req_123" }
```

`response_error` — the request failed before or during the response.

```json
{ "type": "response_error", "id": "req_123", "message": "engine unreachable" }
```

`receipt` — the node's signed account of a finished request, sent after
`response_end`. Optional; see Receipts.

```json
{ "type": "receipt", "id": "req_123", "receipt": "{\"id\":\"req_123\",...}", "sig": "<base64>" }
```

### network → node

`welcome` — reply to `hello`.

```json
{ "type": "welcome", "protocol": 0, "node": "example-node-01",
  "receipt_key": "<base64 Ed25519 public key>" }
```

`receipt_key` is optional: the network's key for its receipts.

`lora_hosts` is optional: hostnames, besides the network's own, that the node
may download LoRAs from (see LoRAs). Absent means the network's own host only.

`request` — one inference request to forward to the local engine.

```json
{ "type": "request", "id": "req_123", "method": "POST",
  "path": "/v1/chat/completions", "body": { ...OpenAI request JSON... } }
```

`method` and `path` are always one of the allowed requests:

| Method | Path | Body | Slot |
| --- | --- | --- | --- |
| `POST` | `/v1/chat/completions` | OpenAI chat request | held until `response_end` |
| `POST` | `/v1/videos` | video job (see Video) | held until the job ends |
| `POST` | `/v1/videos/{id}/remix` | remix job (see Video) | held until the job ends |
| `GET` | `/v1/videos` | none | none |
| `GET` | `/v1/videos/{id}` | none | none |
| `GET` | `/v1/videos/{id}/content` | none | none |
| `DELETE` | `/v1/videos/{id}` | none | none |
| `POST` | `/v1/images/generations` | image request (see Images) | held until `response_end` |
| `POST` | `/v1/images/edits` | image request (see Images) | held until `response_end` |

`{id}` is the engine's job id. The node forwards `body` unchanged. A `path` may
end in a query string of plain `name=value` pairs joined by `&` (letters,
digits, `_`, `-`, `.`), as in `GET /v1/videos?limit=10` and
`GET /v1/videos/{id}/content?variant=thumbnail`; a node refuses any other
query. `DELETE` and `GET` requests take no slot. The network never sends more concurrent
requests than the node's free slots, and a node may refuse extras with
`response_error`.

`cancel` — the client went away; the node should abort the request.

```json
{ "type": "cancel", "id": "req_123" }
```

`lora_put` — fetch a LoRA and keep it for later requests (see LoRAs). Only
sent to a node whose model declares `lora`.

```json
{ "type": "lora_put", "sha256": "9c1e…", "size": 123456789,
  "url": "https://<host>/…", "expires": 1761400000 }
```

`lora_drop` — delete a LoRA the node holds.

```json
{ "type": "lora_drop", "sha256": "9c1e…" }
```

`receipt` — the network's signed account of the same request, sent in reply
to the node's `receipt`. Same shape as the node's.

`error` — fatal; the network closes the link after sending it.

```json
{ "type": "error", "message": "bad token" }
```

## Manifest

Sent in `hello`. Extra fields are allowed and ignored.

```json
{
  "node": "example-node-01",
  "tiers": ["interactive", "batch"],
  "price": {
    "per_mtok_in": 0.05, "per_mtok_out": 0.40, "per_mtok_in_cached": 0.01,
    "batch": { "per_mtok_in": 0.02, "per_mtok_out": 0.20 }
  },
  "models": [
    { "id": "meta-llama/llama-3.3-70b", "quant": "fp8",
      "context_max": 32768, "slots": 32, "interactive_reserve": 4, "power_watts": 1400,
      "speed": { "single_tps": 20, "batch_tps": 250 },
      "cached_prompts": [
        { "name": "agent-system-v3", "sha256": "9c1e…", "tokens": 20480 }
      ] }
  ]
}
```

| Field | Meaning |
| --- | --- |
| `tiers` | Work the node accepts: `interactive` (one person waiting), `batch` (throughput, can queue). Default both. |
| `price` | USD per million tokens. `per_mtok_in_cached` applies to input tokens served from cache (default `per_mtok_in`). `batch` is the batch-tier price (default the main price). |
| `models[].price` | Same shape; overrides `price` for that model. |
| `models[].interactive_reserve` | Slots that batch work may not use, kept free for interactive requests. |
| `power_watts` | Optional, declared by the operator: typical power draw in watts while serving at full load. Node-wide, or per model in `models[].power_watts`. Used for tokens per watt on the operator dashboard; not used for routing. |
| `models[].cached_prompts` | Openings of the conversation the engine keeps processed (see below). |
| `models[].modality` | `text` (default), `video` or `image`. Video models get only the video requests, image models only the image requests, text models only chat. |
| `models[].inputs` | Optional. Reference inputs the model accepts besides the prompt: `image` (a first frame or reference image for video; the picture to edit for images) and `mask` (image edits). A request that sends an input the model does not list is refused by the network with a 400. Default none. |
| `models[].params` | Optional. Extra request fields the model accepts beyond the OpenAI ones (see Model parameters). |
| `models[].pipeline` | Optional. The engine serves this model as the head of a layer-split pipeline (see below). |
| `models[].lora` | Optional. The model takes LoRAs that clients upload (see LoRAs). Image and video models only. Default: not offered. |
| `per_video_second` | In `price` (node-wide or per model, and in `batch`): USD per second of generated video. Used for `video` models instead of the token prices, which may then be omitted. |
| `per_video_second_by_size` | Optional, in `price` (same places as `per_video_second`): USD per second of generated video for each `size` the model accepts. Keys are `WIDTHxHEIGHT` (positive integers, lowercase `x`), written as a request's `size` is; values are numbers >= 0. The keys are the sizes the node accepts. When the map is present, `per_video_second` is required and is the rate for a request that omits `size`. A `batch` price may carry its own map; without one it uses the main map. See Video. |
| `per_image` | In `price` (same places): USD per generated image. Used for `image` models instead of the token prices, which may then be omitted. |

- `models[].id` is matched exactly against the client's `model`.
- `slots` is the most concurrent requests the node accepts for that model.
  Each model has its own pool; a request for a model not in the manifest, or
  whose pool is full, gets `response_error`.

### Layer-split pipelines

A node may serve a model that no single machine holds: its engine keeps the
tokenizer, embeddings and output head and runs the layers on other machines,
each holding a range of layers. The agent, the request and the response are
unchanged; `models[].pipeline` only tells the network how the model is served.

```json
"pipeline": { "layers": 48,
              "hops": [ { "peer": "example-node-02", "lo": 0, "hi": 24 },
                        { "peer": "example-node-03", "lo": 24, "hi": 48 } ] }
```

| Field | Meaning |
| --- | --- |
| `layers` | The model's layer count. |
| `hops` | Optional. The current route: in order, each machine's name (or node id) and layers `[lo, hi)`. Together they cover `[0, layers)` exactly. |

The node's operator sees the prompt, as for any node, and every machine on
the route sees the model's intermediate state for it. Billing and receipts
are those of the node; the machines on the route are not separate parties
to the request.

## Video

Video generation is an asynchronous job, shaped after OpenAI's videos API.
The network sends `POST /v1/videos` with a body such as

```json
{ "model": "example/video-1", "prompt": "…", "seconds": "6", "size": "1280x720" }
```

and the engine answers with a job object:

```json
{ "id": "video_abc", "object": "video", "model": "example/video-1", "status": "queued",
  "progress": 0, "seconds": "6", "size": "1280x720", "created_at": 1761400000 }
```

`status` is `queued`, `in_progress`, `completed` or `failed`; `seconds` may be
a string or a number. `progress` is an integer from 0 to 100: an engine that
cannot tell how far a running job is may report a fixed value (such as 50);
one that can should report values that only rise, and 100 only with
`completed`. Clients should treat it as an estimate. The network later asks for `GET /v1/videos/{id}` (same
object) and, once `completed`, `GET /v1/videos/{id}/content` (the clip,
usually `video/mp4`, sent as base64 chunks).

- The job holds its slot from the `POST` until the engine reports `completed`
  or `failed`; the node watches the job itself and shows the slot as busy in
  `status` until then. Status and content requests take no slot.
- The clip stays on the node; the network passes it through and never stores
  it. A node keeps finished clips for at least one hour and may delete them
  after that (content requests then get the engine's 404).
- When the job ends, the node sends its `receipt` with the `id` of the `POST`
  request, `status` 200 for `completed` or 500 for `failed`, the token counts
  `null`, and `video_seconds` (the engine's `seconds` as a number) and `size`.
  The network compares `video_seconds` too, and prices it at
  `per_video_second`.
- `size` in the receipt is written `WIDTHxHEIGHT` and is the size the engine
  actually rendered, which may differ from the requested one if the engine
  rounds to a grid of its own.

### Pricing by size

A node may declare `price.per_video_second_by_size` (see the manifest table).
A node without the map is priced at `per_video_second` for every request, as
before.

- A request whose `size` is in the map is priced at that entry. A request
  without `size` (or with `auto`) is priced at `per_video_second`. A request
  whose `size` is not in the map is not sent to the node.
- The network fixes the rate when it picks the node, from the requested size,
  and bills `video_seconds` at that rate. If the receipt's `size` is in the map
  with a lower rate, the network bills that lower rate. It never bills above
  the rate it quoted. A receipt `size` that is higher or not in the map is
  billed at the quoted rate.
- A `price_extra.per_video_second` for LoRAs is a flat per-second addition at
  every size.
- The network may send a `seed` the client did not choose; see Model
  parameters.

## Model parameters

OpenAI's video and image requests carry a fixed set of fields. Models take
more (a seed, a negative prompt, a guidance scale, frame rate, …), and they
differ from model to model. A node declares what its model takes in
`models[].params`:

```json
"params": [
  { "name": "negative_prompt", "type": "string", "default": "" },
  { "name": "guidance", "type": "number", "min": 1, "max": 20, "default": 7 },
  { "name": "style", "type": "string", "enum": ["film", "anime"], "required": true }
]
```

| Field | Meaning |
| --- | --- |
| `name` | The request field: lowercase letters, digits and `_`. Not one of the standard fields below. |
| `type` | `string`, `integer`, `number` or `boolean`. |
| `min`, `max` | Optional bounds for `integer` and `number`. |
| `enum` | Optional allowed values for `string`. |
| `default` | Used when the request omits the field. Informational for the network, binding for the engine. The network does not fill in declared parameters; the one field it may add itself is a video request's `seed` (below). |
| `required` | The request must set it. |

- **Standard fields** need no declaration. Video: `model`, `prompt`, `seconds`,
  `size`, `quality`, `seed`, `input_reference`, `user`. Images: `model`,
  `prompt`, `n`, `size`, `quality`, `seed`, `response_format`, `output_format`,
  `user`, `image`, `mask`. The network adds `podtorrent` options itself and
  removes them before it sends the request.
- The network passes declared fields to the node unchanged, after checking
  their type, bounds and `enum`. A field that is neither standard nor declared
  gets a 400 from the network that names it. A node never silently drops a
  field, and an engine that gets one it does not know also answers 400 with
  its name.
- `seed` is a whole number from 0 to 2^53. When a video request omits it, the
  network may add a random one before sending, so that the clip can be
  reproduced; the node uses the `seed` it receives. `quality` picks a quality mode the
  node offers, `auto` meaning its default.
- `loras` is a standard field, for models that declare `lora` (see LoRAs). For
  any other model it is not accepted and gets the same 400 as an unknown
  field.

### Reference images

Reference images and masks are sent inline in the JSON body as `data:` URLs
with base64 data (`data:image/png;base64,…`), as a string or as OpenAI's
`{"image_url": "data:…"}` object. PNG, JPEG and WebP are allowed, 20 MB each
at most (the whole request must fit one 32 MB frame). A node **never fetches a
URL from a request** (its one download is a LoRA, which the network names in a
`lora_put` message, never in a request body): the network turns `http(s)` URLs, and multipart uploads, into `data:`
URLs before it sends the request. Nodes delete reference images when the job
or request ends.

## Images

An image request is answered in one response, as with chat. The network sends
`POST /v1/images/generations` with a body such as

```json
{ "model": "example/image-1", "prompt": "…", "n": 2, "size": "1024x1024", "seed": 7 }
```

or `POST /v1/images/edits` with `image` (one image or a list of up to four) and
optionally `mask`, in the form described under Reference images. The engine
answers

```json
{ "created": 1761400000, "data": [ { "b64_json": "…" }, { "b64_json": "…" } ], "size": "1024x1024" }
```

Nodes return `b64_json` only (a `response_format` of `url` is refused) and PNG
(`output_format` other than `png` is refused). `n` defaults to 1.

- The request holds its slot until `response_end`, as chat does.
- After `response_end` the node sends its `receipt`, with `status`, token
  counts `null`, and, when the status is 200, `images` (the request's `n`) and
  `size`. The network compares `images` and prices it at `per_image`.

### Video requests

`POST /v1/videos` takes the standard video fields and the model's declared
params. `input_reference` (a first frame, in the form described under
Reference images) is accepted by models that list `image` in `inputs`. The
other video requests follow OpenAI's:

- `GET /v1/videos` lists the node's jobs: `limit` (1 to 100, default 20),
  `after` (a job id) and `order` (`asc` or `desc`, default `desc`), answered as
  `{ "object": "list", "data": […], "has_more": false }`. The network shows a
  client only its own jobs.
- `DELETE /v1/videos/{id}` stops the job if it is still running, deletes its
  clip, and answers `{ "id": …, "object": "video.deleted", "deleted": true }`.
  A node whose engine no longer knows a job ends it as `failed` at once,
  freeing its slot.
- `POST /v1/videos/{id}/remix` starts a new job from a finished one, with a new
  `prompt`; the network adds the job's `model` to the body. Engines that cannot
  do this answer 501.
- `GET /v1/videos/{id}/content` may carry `?variant=thumbnail` or
  `?variant=spritesheet`; engines without those answer 404.

## LoRAs

A LoRA is a small add-on file that changes an image or video model's output
without a new copy of the model. A client uploads one to the network, which
keeps it private to the client's account. A node that offers the feature gets
the file from the network, keeps it, and applies it to requests that name it.
How clients upload and name LoRAs is the network's business; this section is
what nodes see.

A node offers LoRAs per model, in the manifest:

```json
{ "id": "example/image-1", "modality": "image",
  "lora": { "base": "example-image-1", "slots": 2, "max_bytes": 2147483648,
            "cache_bytes": 20000000000,
            "price_extra": { "per_image": 0.002 } } }
```

| Field | Meaning |
| --- | --- |
| `base` | A label for the base model family, 1 to 64 characters. The network only sends a LoRA to a model whose `base` equals the one the client declared for it. It cannot check more than that: a LoRA made for another base model gives bad results. |
| `slots` | The most LoRAs one request may use, 1 to 4. The engine's workflow must have a place for each. |
| `max_bytes` | The largest file the node accepts, at least 1. A node keeps one store of LoRAs for all its models, so if models differ it accepts the largest `max_bytes`. |
| `cache_bytes` | Disk the node keeps for LoRAs, node-wide, at least `max_bytes` (the smallest value if models differ). When a new one does not fit, the node deletes the least recently used ones that no request in flight is using. A node that cannot make room answers `lora_error`. |
| `price_extra` | Optional. Added to the model's unit price (`per_image` or `per_video_second`) for a request that uses at least one LoRA. |
| `library` | Optional. LoRAs the operator provides, selectable by every client by name (see Library LoRAs). Up to 32 entries. |
| `match` | Optional. What a LoRA's tensor names and shapes must look like to fit this model (see Does it fit?). Absent: no check. |

### Does it fit?

`base` is only a label, so on its own it cannot tell that a file was made for
another model. A node may add `match` to `lora`, so a file that cannot work is
refused before any generation starts:

```json
"lora": { "base": "example-image-1", "slots": 2, "max_bytes": 2147483648,
          "cache_bytes": 20000000000,
          "match": { "key_contains_any": ["transformer_blocks"],
                     "key_contains_none": ["double_blocks", "single_blocks"],
                     "dims": [2048, 4096] } }
```

| Field | Meaning |
| --- | --- |
| `key_contains_any` | Up to 32 strings of 1 to 64 characters. At least one tensor name in the file contains one of them. |
| `key_contains_none` | Up to 32 strings of 1 to 64 characters. No tensor name contains any of them. |
| `dims` | Up to 32 integers, each at least 1: the model's hidden sizes. At least one tensor of two or more dimensions has a dimension equal to one of them (a LoRA's two small matrices have the model's size on one side and the rank on the other). |

- Every field that is set must hold; a field that is absent, or empty, checks
  nothing. An absent or empty `match` accepts every file.
- The check reads **only the tensor names and shapes** from the safetensors
  header, never the weights. Names are compared as plain, case-sensitive
  substrings.
- Trainers name the same layers differently (a diffusers-style `transformer.`
  prefix, ComfyUI's `diffusion_model.`, kohya's `lora_unet_` with underscores
  instead of dots). A declaration should therefore use stems that all of them
  share (`transformer_blocks`, not `transformer.transformer_blocks.`), and
  avoid separators and layer numbers. Declare only what is certain: when in
  doubt, leave it out, because a wrong refusal costs a client a good file.
- A node holding several models that declare `lora` has one store, and a
  `lora_put` does not say which model the file is for: the node refuses it
  only if it fits none of the models' matches, and takes any file if one of
  those models declares no `match`.
- The node checks when it receives a LoRA, by reading the header as it passes
  through, and stops the download at the header: `lora_error` with a short
  `message` (for example `does not fit the model: no tensor name contains any
  of ["transformer_blocks"]`). Adapters for the engine check again when a
  request names a LoRA, which also covers library files, and refuse a
  request that names a file that does not fit with 400 naming the LoRA's
  `sha256`; they queue nothing.
- A network that reads the manifest may run the same check at upload, from the
  header it already parses, and answer the client at once. A network that does
  not know `match` ignores it; nodes still refuse.

### Library LoRAs

An operator can also offer LoRAs of their own, which any client may name
without uploading. The operator puts each file into the engine's LoRA store
(by the same means the engine uses for a `PUT`, or by placing the file
there), and lists it in the model's `lora` block:

```json
"lora": { "base": "example-image-1", "slots": 2, "max_bytes": 2147483648,
          "cache_bytes": 20000000000,
          "library": [ { "name": "cinematic", "sha256": "9c1e…", "size": 123456789,
                         "label": "Cinematic", "default_scale": 0.8 } ] }
```

| Field | Meaning |
| --- | --- |
| `name` | 1 to 64 characters from `a-z`, `0-9`, `-` and `_`, unique within the node. How a client names it. |
| `sha256` | Hex hash of the file. This is its identity; requests reach the node as `{ "sha256", "scale" }` like any other LoRA. |
| `size` | The file's size in bytes. |
| `label` | Optional. A short name for people, up to 64 characters. Default `name`. |
| `default_scale` | Optional. The scale used when a client names the entry without one, 0 to 2. Default 0.8. |

- An entry is offered only while the engine lists its `sha256` in
  `GET /v1/loras` (see Engine requests). The node checks when the link opens
  and lists in `status.loras`, like any held LoRA, only the files the engine
  holds; the network offers an entry only while its `sha256` is in
  `status.loras`. A file added to the engine later is noticed at the next
  link.
- A library file is **pinned**: it is never evicted to make room, never counts
  against `cache_bytes`, and a `lora_drop` for its `sha256` is ignored. It
  does count against `slots`, like any LoRA in a request.
- The entry's price is the model's `price_extra`; there is no per-entry price in
  this version.
- Entries come only from the manifest. The network never fetches a library
  file, so `lora_put` is not sent for one. A client's own upload of the same
  file keeps working and is treated as the same file (same `sha256`).
- The node never learns whether a request used a library entry or an
  upload: the request is the same.

### Getting a LoRA onto the node

The network sends `lora_put` with the file's `sha256` (hex), its `size` in
bytes, a `url`, and `expires` (Unix seconds). The node:

1. Answers `lora_ready` at once if it already holds that `sha256`.
2. Otherwise refuses with `lora_error` if `size` is over `max_bytes`, `expires`
   has passed, or any rule below is not met.
3. Downloads `url` with a `GET`, sends no credentials (the URL is signed), and
   hands the bytes to the engine as they arrive. It does not write the file
   itself.
4. Checks that the bytes it received are `size` long and hash to `sha256`, and
   answers `lora_ready`; otherwise `lora_error`. The engine checks the same
   (see Engine requests), so a wrong file is never kept.
5. If the model declares `lora.match` (see Does it fit?), refuses a file whose
   header does not fit it with `lora_error`.

The download is the **only** URL a node fetches, and it is limited:

- The scheme is `https`, on port 443 (the default) and with no user name or
  password in the URL.
- The host is the network's own host (outbound mode: the host the node
  connected to; inbound mode has none) or one in `lora_hosts` from `welcome`.
  The node follows no redirect to any other host, and refuses a URL whose
  host is an IP address or `localhost`, or resolves to an address that is not
  public (loopback, private, link-local, shared or reserved ranges). The node
  checks the address it dials, not only the name.
- The node stops reading at `size` bytes (and at `max_bytes`), however much
  the server sends, and gives up when the transfer stalls.

`lora_drop` deletes a LoRA. A node that has requests using it deletes it when
they end, and stops listing it in `status` at once; a `lora_put` for it in the
meantime simply keeps it. A node may also delete a LoRA at any time to make room; the network
learns what it holds from `status.loras` and sends `lora_put` again when it
needs one the node no longer has.

### Engine requests

The agent hands a LoRA to its engine with three requests of its own. They are
not network requests, and the network cannot send them. They go only to an
engine that serves LoRAs (the ComfyUI adapter), and no other engine path is
added.

| Method | Path | Body | Meaning |
| --- | --- | --- | --- |
| `GET` | `/v1/loras` | none | List what the engine holds: `{ "object": "list", "data": [ { "sha256": "…", "size": 123 } ] }`. The agent reads it when the link opens, so a restarted node neither downloads again what is there nor forgets what to delete. |
| `PUT` | `/v1/loras/{sha256}` | the file's bytes | Store the LoRA. `Content-Length` is its size. The engine answers 200 at once if it already holds it. Otherwise it writes the bytes to a temporary file and keeps it only if the length is `Content-Length`, the bytes hash to `{sha256}`, and it is a safetensors file (an 8-byte length, a JSON header that fits the file, every tensor's offsets inside the file); anything else is refused with 400 and nothing is kept. 413 for a file over the engine's limit. Answers 201 when stored. |
| `DELETE` | `/v1/loras/{sha256}` | none | Delete it. Answers 204, also if it was not held, and 409 while a queued or running job uses it. |

An engine answering 404 or 405 to `PUT` does not take LoRAs; the node then
answers `lora_error`. The agent never keeps the file itself, and never writes
or reads any file for this.

### Requests that use LoRAs

For a model that declares `lora`, the request body (image or video) may carry
`loras`: a list of up to `slots` objects, in the order to apply them.

```json
{ "model": "example/image-1", "prompt": "…",
  "loras": [ { "sha256": "9c1e…", "scale": 0.8 } ] }
```

`scale` is a number, 0.8 if absent; the network accepts 0 to 2 in this
version. The node forwards the body unchanged. The network only sends a
request whose LoRAs the node has reported ready (and still lists in
`status.loras`). An engine that does not hold a `sha256` it is given answers
400 naming it. A request holds its LoRAs, so they cannot be deleted while it
runs.

The node never sees which account a LoRA belongs to or how the client named
it. The operator, like the machine running the model, can read the file: a
LoRA is private from other accounts, not from the node serving it.

## Cached prompts

A cached prompt is a fixed opening of a conversation: the first *k* messages
(for example a long system prompt). Its id is

```
sha256_hex( JSON.stringify( messages[0:k].map(m => ({ role: m.role, content: m.content })) ) )
```

using JSON with no spaces and keys in the order `role`, `content`. The
network matches openings of up to 8 messages. Clients can get the id from
the network (`POST /v1/prompts`). A node that advertises an id gets requests
that open with those messages, and should keep them processed in its engine's
prefix cache.

## Receipts

Both sides sign what they saw of each finished request, so neither can claim
tokens the other did not see. Payment is made only for requests whose two
receipts agree. Receipts hold counts only, never prompt or response content.

- Keys are Ed25519. A node sends its public key as `receipt_key` in `hello`
  (raw 32 bytes, standard base64); the network sends its own in `welcome`
  and also publishes it at `GET /v0/network/keys`. A node may use a new key
  on each start.
- `receipt` is a JSON object serialised to a string; `sig` is the Ed25519
  signature of that string's UTF-8 bytes, in standard base64. Verify the
  string exactly as received, then parse it.
- After `response_end`, the node sends its receipt:

  | Field | Meaning |
  | --- | --- |
  | `id` | Request id. |
  | `node` | Node id from `welcome`. |
  | `model` | `model` from the request body. |
  | `status` | Engine HTTP status. |
  | `prompt_tokens`, `completion_tokens`, `cached_tokens` | From the engine's `usage` (`prompt_tokens_details.cached_tokens`), or `null` if it reported none. |
  | `video_seconds`, `size` | Video jobs only (see Video); absent otherwise. |
  | `images`, `size` | Image requests only (see Images); absent otherwise. |
  | `loras` | The number of LoRAs the request used (see LoRAs); absent when it used none. |
  | `ts` | Unix milliseconds when the response ended. Informational. |

- The network compares `id`, `node`, `model`, `status`, the three token
  counts, `video_seconds` and `images`, and `loras` when both receipts have
  it, with its own reading of the response. It replies with its own
  receipt: the same fields with its own values, plus `tier` and `cost_usd`
  (at the node's manifest price; `null` for error statuses or missing
  counts), and `node_sig`, the node's signature it accepted (or `null`).
- A request whose receipts differ, or whose node sent none, is recorded
  but not paid. Nodes that send no `receipt_key` keep working as before.
- Extra fields are allowed in either receipt and are ignored when comparing.
