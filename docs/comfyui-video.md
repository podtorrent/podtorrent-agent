# ComfyUI video models

`podtorrent-comfy-video` lets a video model that runs as a ComfyUI workflow
serve the network's video job API (spec: "Video") with no change to ComfyUI.
It sits between the agent and ComfyUI on the same machine:

```
network ⇄ podtorrent-agent ⇄ podtorrent-comfy-video (127.0.0.1:8100) ⇄ ComfyUI (127.0.0.1:8188)
```

Each job queues your workflow with ComfyUI's `POST /prompt`; status comes from
`/history` and `/queue`, and the clip from `/view`. ComfyUI keeps its output
files as usual. Nothing logs prompts or clips.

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
| `-sizes` | `832x480,480x832,640x640` | Allowed sizes; the first is used when a request gives none. Others get 400. |
| `-min-seconds`, `-max-seconds`, `-default-seconds` | 5, 15, 5 | Allowed clip lengths. |
| `-fps` | 24 | Sets `{{frames}}`. |
| `-frame-multiple`, `-frame-offset` | 0, 1 | For models that need n×multiple+offset frames: 8 and 1 for 8n+1, 17 and 5 for MiniMax-H3's 17n+5. The count nearest seconds × fps is used. |
| `-default-quality` | first in `-workflow` | Quality mode when the request names none. |
| `-modality` | `video` | `video` or `image` (see Image models). |
| `-params` | (none) | JSON file declaring extra request fields (see Extra parameters). |
| `-input-dir` | (none) | ComfyUI's `input` folder. If set, uploaded reference images are deleted when their job ends. |
| `-max-images` | 4 | Image modality: most images in one request. |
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

## 4. Test

Use the mock network as in [the operator guide](operator-guide.md#test-before-going-live),
with a video request instead of a chat one:

```bash
curl localhost:8787/v1/videos -H 'Authorization: Bearer dev-api-key' \
  -d '{"model":"example/video-1","prompt":"a lighthouse at dusk, slow pan","seconds":"5","size":"832x480"}'
curl localhost:8787/v1/videos/<id> -H 'Authorization: Bearer dev-api-key'          # until "completed"
curl -o clip.mp4 localhost:8787/v1/videos/<id>/content -H 'Authorization: Bearer dev-api-key'
```
