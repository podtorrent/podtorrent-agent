# ComfyUI video models

`podtorrent-comfy-video` lets a video model that runs as a ComfyUI workflow
serve the network's video job API (spec: "Video") with no change to ComfyUI.
It sits between the agent and ComfyUI on the same machine:

```
network ⇄ podtorrent-agent ⇄ podtorrent-comfy-video (127.0.0.1:8100) ⇄ ComfyUI (127.0.0.1:8188)
```

Each job queues your workflow with ComfyUI's `POST /prompt`; status comes from
`/history` and `/queue`, and the clip from `/view`. A running job's
`progress` follows ComfyUI's websocket (`/ws`): the sampler steps make up most
of the bar, the loaders before them and the decode and save after them the
rest, and only `completed` reaches 100. If the websocket cannot be reached (an
older ComfyUI, or a proxy that does not pass websockets) a running job reports
50, and nothing else changes. ComfyUI keeps its output files as usual. Nothing
logs prompts or clips.

## 1. Export the workflow

In ComfyUI, open the workflow that makes your clips and use **Workflow →
Export (API)** (enable dev mode options in settings if you don't see it). The
UI's normal save format won't work.

## 2. Mark the inputs

Edit the exported JSON and put placeholders where the request's values go:

| Placeholder | Becomes | Typical input |
| --- | --- | --- |
| `"{{prompt}}"` (required) | the client's prompt (also replaced inside longer strings) | positive text encoder `text` |
| `"{{width}}"`, `"{{height}}"` | numbers from the requested size | empty video latent |
| `"{{frames}}"` | seconds × fps, or n×multiple+offset with `-frame-multiple` and `-frame-offset` | latent `length` / frame count |
| `"{{seconds}}"`, `"{{fps}}"` | numbers | nodes that take a duration or frame rate |
| `"{{seed}}"` | the request's `seed`, or a random number per job | sampler `seed` / `noise_seed` |
| `"{{image}}"` | the request's reference image (video: `input_reference`; images: `image`), uploaded to ComfyUI's input folder, as the file name | `LoadImage` `image` |
| `"{{image2}}"`, `"{{image3}}"`, `"{{image4}}"` | further images of an `/v1/images/edits` request | more `LoadImage` nodes |
| `"{{mask}}"` | the edit request's `mask`, as a file name | `LoadImage` (mask) |
| `"{{n}}"` | images modality: the request's `n`, when the workflow makes the whole batch in one run | latent `batch_size` |
| `"{{lora1}}"`, `"{{lora1_scale}}"`, `"{{lora2}}"`, … | with `-lora-slots`: the file name and strength of the request's first, second, … [uploaded LoRA](#client-uploaded-loras) | `LoraLoader` `lora_name` and `strength_model` |
| `"{{name}}"` | any [extra parameter you declare](#extra-parameters) | whatever input takes it |

Placeholders are whole JSON strings, quotes included: `"width": "{{width}}"`
becomes `"width": 832`. Leave everything else as it is. The workflow must end
in a node that saves a video file (mp4, webm, mov or mkv).

### Reference images

A model that starts from an image (image to video, image edits) takes it from
the placeholders above. The request sends the picture inline as a `data:` URL
(the network converts links and multipart uploads for you); this program
never fetches a URL. It uploads the picture to ComfyUI (`POST /upload/image`)
and fills the placeholder with the file name.

- A workflow with `{{image}}` **requires** an image. For a model that does both
  text and image to video, export two workflows and name the second like the
  first plus `-image`: `-workflow best=h3.json,best-image=h3-i2v.json`. A request
  with an image and `"quality": "best"` runs `best-image`; one without runs
  `best`. Variants are not quality modes of their own.
- A request that sends an image the workflow has no placeholder for gets a 400
  (`this model takes no input_reference`), never a silent drop.
- Set `-input-dir` to ComfyUI's `input` folder: the uploaded pictures are then
  deleted when the job ends. Without it ComfyUI keeps them.
- List `"inputs": ["image"]` (and `"mask"` if you use it) on the model in your
  manifest, so the network accepts such requests for it.

### Extra parameters

Models take more than OpenAI's fields: a negative prompt, a guidance scale,
a style. Declare each one in a JSON file, in the same format as the manifest's
`models[].params`, and put its `{{name}}` in the workflow:

```json
[
  { "name": "negative_prompt", "type": "string", "default": "" },
  { "name": "guidance", "type": "number", "min": 1, "max": 20, "default": 7 },
  { "name": "style", "type": "string", "enum": ["film", "anime"], "required": true }
]
```

Run with `-params params.json` and copy the same list into the model's
`"params"` in the manifest. The request sets them as top-level fields
(`"guidance": 9`). Types and bounds are checked, a parameter that is not
`required` needs a `default`, and a request field that is neither standard nor
declared gets a 400 that names it.

### Quality modes

To offer more than one way to render (say a full-step workflow and a faster
one with fewer steps or a turbo LoRA), export each as its own file and name
them: `-workflow best=h3.json,fast=h3-fast.json`. Clients pick one with
`"quality": "fast"` in the request; the first is the default. The price per
second is the same for every mode.

### LoRAs

A LoRA is a small add-on file (`.safetensors`, in ComfyUI's `models/loras`)
that changes a model's look or subject without a new copy of the model. It
must match the base model it was trained for. This program needs no special
support: a LoRA is a `LoraLoader` node in your workflow. There are two ways to
offer one.

**A LoRA that belongs to a model.** Put the file name in the exported
workflow's loader node and serve it under its own model id, with its own price:

```json
"lora": { "class_type": "LoraLoaderModelOnly",
          "inputs": { "model": ["unet", 0], "lora_name": "my-style-v2.safetensors",
                      "strength_model": 0.8 } }
```

Run one `podtorrent-comfy-video` per model id (`-model example/image-1+my-style-v2`)
and list each id in your manifest. Clients pick it with `model`.

**A LoRA the client chooses.** Use placeholders for the file and its strength,
and declare them as [extra parameters](#extra-parameters):

```json
"inputs": { "model": ["unet", 0], "lora_name": "{{lora}}", "strength_model": "{{lora_scale}}" }
```

```json
[
  { "name": "lora", "type": "string", "enum": ["my-style-v2.safetensors", "other.safetensors"],
    "default": "my-style-v2.safetensors" },
  { "name": "lora_scale", "type": "number", "min": 0, "max": 2, "default": 0 }
]
```

The request sets `"lora": "other.safetensors", "lora_scale": 0.8`. A file that
is not in the `enum` gets a 400 that names it. A loader always needs a file, so
a scale of 0 is how a request uses none.

The price per second or per image is the same whichever LoRA a request picks.
To charge more for a LoRA, serve it as its own model id (the first way).

## 3. Run it

```bash
podtorrent-comfy-video -workflow workflow.json -model example/video-1 \
  -sizes 832x480,480x832,640x640 -min-seconds 5 -max-seconds 15 -fps 24
```

Then point the agent at it: `-engine http://127.0.0.1:8100`, with the same
model id, `"modality": "video"` and `"slots": 1` (or as many renders as your
GPU fits at once) in the manifest. `/v1/models` answers even while ComfyUI is
still starting, so the agent can connect first.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-listen` | `127.0.0.1:8100` | Where the job API is served. Keep it on loopback. |
| `-comfy` | `http://127.0.0.1:8188` | ComfyUI base URL. |
| `-workflow` | `workflow.json` | The exported, marked workflow. |
| `-model` | (required) | Model id, as in the manifest. |
| `-sizes` | `832x480,480x832,640x640` | Allowed sizes; the first is used when a request gives none. Others get 400. To price by size, list the same sizes in the manifest's `price.per_video_second_by_size`; the receipt reports the size rendered as `WIDTHxHEIGHT`. |
| `-min-seconds`, `-max-seconds`, `-default-seconds` | 5, 15, 5 | Allowed clip lengths. |
| `-fps` | 24 | Sets `{{frames}}`. |
| `-frame-multiple`, `-frame-offset` | 0, 1 | For models that need n×multiple+offset frames: 8 and 1 for 8n+1, 17 and 5 for MiniMax-H3's 17n+5. The count nearest seconds × fps is used. |
| `-default-quality` | first in `-workflow` | Quality mode when the request names none. |
| `-modality` | `video` | `video` or `image` (see Image models). |
| `-params` | (none) | JSON file declaring extra request fields (see Extra parameters). |
| `-input-dir` | (none) | ComfyUI's `input` folder. If set, uploaded reference images are deleted when their job ends. |
| `-max-images` | 4 | Image modality: most images in one request. |
| `-lora-slots` | 0 | LoRAs one request may use, 0 to 4. 0 turns [uploaded LoRAs](#client-uploaded-loras) off. |
| `-lora-dir` | (none) | ComfyUI's `models/loras` folder. Required with `-lora-slots`. |
| `-max-lora-bytes` | 2 GiB | Largest LoRA file accepted. |
| `-lora-strip-prefix` | (none) | Removes this prefix from the tensor names of an uploaded LoRA whose names all start with it. See [Client-uploaded LoRAs](#client-uploaded-loras). |
| `-lora-match` | (none) | The model's `lora.match` from your manifest, as JSON or `@file`. A LoRA whose tensor names and shapes do not fit is refused with 400. See [Refusing a LoRA that does not fit](#refusing-a-lora-that-does-not-fit). |
| `-keep` | 24h | Ended jobs are forgotten after this, and their content then returns 404. |
| `-output-dir` | (none) | ComfyUI's `output` folder. If set, a job's clip is deleted when the job is forgotten. Otherwise ComfyUI keeps it. |
| `-state` | `comfy-video-jobs.json` | Jobs are kept here across restarts (ids, status, file names; no prompts). Empty keeps them in memory only. |
| `-max-queued` | 4 | Unfinished jobs allowed beyond the one rendering; more get 429. The network itself sends no more than your manifest's `slots`. |

If ComfyUI restarts, jobs it no longer knows turn `failed`, with a reason in
the job's `error`.

## Image models

`-modality image` serves `POST /v1/images/generations` and
`POST /v1/images/edits` instead of the video routes, for a workflow that ends
in a node that saves images (`SaveImage`; png, jpeg or webp). The request waits
for ComfyUI and returns the pictures inline, as `b64_json`, like OpenAI's
gpt-image models; `n` is how many (up to `-max-images`, default 4). If the
workflow has `{{n}}` it makes them in one run; otherwise it runs `n` times with
seeds `seed`, `seed+1`, and so on. Sizes, quality modes, reference images
(`{{image}}`, `{{mask}}`), extra parameters, `-output-dir` and `-input-dir` work
as for video. Set `"modality": "image"` and `price.per_image` in the manifest.

```bash
podtorrent-comfy-video -modality image -workflow workflow.json -model example/image-1 \
  -sizes 1024x1024,1024x1536 -output-dir <ComfyUI>/output -input-dir <ComfyUI>/input
```

## More video routes

Besides `POST /v1/videos`, status and content, the adapter answers
`GET /v1/videos` (list: `limit`, `after`, `order`) and `DELETE /v1/videos/{id}`
(stops a running job, deletes its clip and reference images). `POST
/v1/videos/{id}/remix` answers 501 here, since a ComfyUI workflow has no
general way to continue an earlier clip.

## Client-uploaded LoRAs

A client of the network can upload a LoRA (a small `.safetensors` add-on that
changes a model's look or subject) and use it on your model. The network keeps
the file private to the client's account and sends it to your node when a
request needs it. This is optional and off until you turn it on. It is not the
same as [offering your own LoRAs](#loras), where you choose the files.

**1. Give the workflow a loader for each slot.** With `-lora-slots 2`, chain two
loaders and use the placeholders for the file and the strength. A slot a
request does not use is set to a built-in no-op file at strength 0, so the
chain always runs:

```json
"lora1": { "class_type": "LoraLoaderModelOnly",
           "inputs": { "model": ["unet", 0], "lora_name": "{{lora1}}", "strength_model": "{{lora1_scale}}" } },
"lora2": { "class_type": "LoraLoaderModelOnly",
           "inputs": { "model": ["lora1", 0], "lora_name": "{{lora2}}", "strength_model": "{{lora2_scale}}" } }
```

The sampler then takes `["lora2", 0]` as its model. Every workflow of the model
(each quality mode and `-image` variant) needs all the slots' placeholders, and
none beyond them. The program checks this when it starts.

**2. Run with the folder and the slots:**

```bash
podtorrent-comfy-video -modality image -workflow workflow.json -model example/image-1 \
  -lora-dir <ComfyUI>/models/loras -lora-slots 2 -max-lora-bytes 2147483648
```

**3. Offer it in the manifest** (upgrade the agent first: an older agent drops
unknown fields):

```json
{ "id": "example/image-1", "modality": "image",
  "lora": { "base": "example-image-1", "slots": 2, "max_bytes": 2147483648,
            "cache_bytes": 20000000000, "price_extra": { "per_image": 0.002 } } }
```

`slots` must equal `-lora-slots`, and `max_bytes` must not exceed `-max-lora-bytes`.
`base` names the model family your checkpoint belongs to: the network only sends
LoRAs that clients declared for that same `base`, and cannot check more, so
pick it with care (a LoRA trained for a different base model gives bad
pictures). `cache_bytes` is the disk you give to LoRAs; the least recently
used ones are deleted when a new one does not fit. `price_extra` is added to
the unit price for requests that use a LoRA.

**LTX and ComfyUI: key names.** Some ComfyUI versions (0.47 was tested) map an
LTX LoRA's keys by bare layer name and silently ignore a file whose keys start
with the diffusers prefix `transformer.`, as Lightricks' official LoRAs do:
the job completes with no LoRA applied (ComfyUI's console says
`lora key not loaded`). Start the program with `-lora-strip-prefix transformer.`
and it removes the prefix when it stores such a file. Only the header changes
(same length, same offsets), and the file keeps the name the agent knows it by.
A file with some other key style is stored as it came. Leave the flag off for
models whose ComfyUI loader expects the prefix.

### Refusing a LoRA that does not fit

A LoRA made for another base model loads without error and gives bad output.
If you know what your model's LoRAs look like, say so in the manifest and give
the same thing to this program, and a file that cannot work is refused before
any generation starts:

```json
"lora": { "base": "example-video-1", "slots": 2, "max_bytes": 2147483648,
          "cache_bytes": 20000000000,
          "match": { "key_contains_any": ["transformer_blocks"],
                     "key_contains_none": ["double_blocks", "single_blocks"],
                     "dims": [2048] } }
```

```bash
podtorrent-comfy-video ... -lora-match '{"key_contains_any":["transformer_blocks"],"key_contains_none":["double_blocks","single_blocks"],"dims":[2048]}'
```

- `key_contains_any`: at least one tensor name contains one of these.
  `key_contains_none`: no tensor name contains any. `dims`: some matrix in the
  file has one of these sizes on one side (your model's hidden size).
- Only tensor names and shapes are read, never the weights.
- Use stems every trainer's key style shares (`transformer_blocks`, not
  `transformer.transformer_blocks.0.`): diffusers files start with
  `transformer.`, ComfyUI's with `diffusion_model.`, kohya's with
  `lora_unet_` and use underscores for dots. When unsure, leave a field out: a
  wrong refusal costs a client a good file. No `match` means no check.
- The agent checks every upload (a `lora_error` says `does not fit the model`)
  and this program checks again before it queues a request, which also covers
  library files you place in `-lora-dir` yourself. The request gets a 400 that
  names the LoRA's `sha256`.

**What it does.**

- The agent downloads each LoRA from the network (https, size-capped, never
  from an address inside your network), streams it to this program, and checks
  its hash. This program accepts only real safetensors files (other formats can
  run code when loaded), writes them to `-lora-dir` as `pt-<sha256>.safetensors`
  through a temporary name, and keeps them until the agent deletes them. It
  also creates `pt-null.safetensors`; leave both kinds of file alone.
- It holds a LoRA while a request uses it. A delete waits until the job ends.
- A restart keeps what is in the folder: the agent lists it (`GET /v1/loras`)
  when it connects and does not download it again.
- It never logs a LoRA's name, URL or the client's prompt.

**Know this.** Your machine holds the file while it serves it and can read it.
A LoRA is private from other clients, not from the operator who runs it. The
agent downloads the file itself, which is the one place it fetches a URL, and
only from the network's own host (and hosts the network lists).

## 4. Test

Use the mock network as in [the operator guide](operator-guide.md#test-before-going-live),
with a video request instead of a chat one:

```bash
curl localhost:8787/v1/videos -H 'Authorization: Bearer dev-api-key' \
  -d '{"model":"example/video-1","prompt":"a lighthouse at dusk, slow pan","seconds":"5","size":"832x480"}'
curl localhost:8787/v1/videos/<id> -H 'Authorization: Bearer dev-api-key'          # until "completed"
curl -o clip.mp4 localhost:8787/v1/videos/<id>/content -H 'Authorization: Bearer dev-api-key'
```
