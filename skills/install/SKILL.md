---
name: podtorrent-agent-install
description: Installs and starts a new PodTorrent node: downloads the latest podtorrent-agent release, checks it, writes a manifest for the operator's own OpenAI-compatible engine, and connects the machine to the network once the operator has a node token. Always installs the newest version. Use when someone wants to set up a new node, serve a model on the PodTorrent network, or run podtorrent-agent for the first time. Already running a node? Use the migration skills instead.
---

# Install a PodTorrent node

A node is one process, `podtorrent-agent`, that connects an inference engine
on this machine to the PodTorrent network over one outbound connection: no
open ports, no public address. This skill sets one up from nothing. You do
the technical work; the operator makes the choices and handles the token.

**Already running a node?** Do not use this. Upgrade it with the migration
skills instead: `https://podtorrent.com/migrate/` (the newest is
`https://podtorrent.com/migrate/latest`). Several versions behind: do them in
order.

Get this file with `curl -O https://podtorrent.com/skills/install` (always the
newest).

## Rules

- **Never handle the node token.** Don't ask for it in chat, print it or log
  it. The operator saves it to a file; you read it into an environment
  variable.
- Ask before you install system packages or drivers, start anything that keeps
  running after the session, or download more than 5 GB (say the size).
- Don't log or keep prompts, answers, images or clips.
- Work through the steps in order; each ends with a **Check**. If one fails
  and you can't fix it, stop and show the operator the exact error.

## 1. Find or choose the engine

The agent connects an engine; it does not run models itself. Ask the operator
what they want to serve, then use what is there or help them install one:

| Engine | Usual address (`-engine`) |
| --- | --- |
| vLLM, TensorRT-LLM (`trtllm-serve`) | `http://127.0.0.1:8000` |
| SGLang | `http://127.0.0.1:30000` |
| llama.cpp server | `http://127.0.0.1:8080` |
| Ollama | `http://127.0.0.1:11434` |
| LM Studio | `http://127.0.0.1:1234` |
| exo (several machines as one node) | `http://127.0.0.1:52415`, add `-engine-kind exo` |

Video and image models run through ComfyUI with the `podtorrent-comfy-video`
adapter (default address `http://127.0.0.1:8100`); see `docs/comfyui-video.md`
in `https://github.com/podtorrent/podtorrent-agent`.

**Check:** `curl <engine address>/v1/models` lists the model ids you will serve.

## 2. Install the newest agent

Take the newest release from
<https://github.com/podtorrent/podtorrent-agent/releases/latest> (never an
older one): `podtorrent-agent-<version>-<os>-<arch>` for Linux (x86-64,
ARM64), macOS (Apple Silicon) or Windows (x86-64). For ComfyUI video or image
models also take `podtorrent-comfy-video-<version>-<os>-<arch>`. Check each
file against `SHA256SUMS` from the same release, make it executable and put it
on the `PATH` (or in a folder the operator names). On macOS, ask before
clearing the quarantine flag. Docker works too:
`ghcr.io/podtorrent/podtorrent-agent:latest`.

**Check:** `podtorrent-agent -version` prints the version of that release.

## 3. Write the manifest

`manifest.json` says which models the node serves and at what price. The
operator decides the price; suggest one from the engine's measured speed and
confirm it.

```json
{ "node": "<a short name>",
  "models": [ { "id": "<model id exactly as the engine lists it>", "slots": 4 } ],
  "price": { "per_mtok_in": 0.10, "per_mtok_out": 0.40 } }
```

Video models add `"modality": "video"` and `"price": { "per_video_second": 0.05 }`;
image models `"modality": "image"` and `"per_image"`. Optional fields (speed,
context, reference images, parameters, LoRAs) are in `docs/operator-guide.md`
and `spec/protocol-v0.md` of the agent repo. Do not add a `lora` block unless
the operator asks to offer LoRAs.

**Check:** with no token set, `podtorrent-agent -engine <address> -manifest manifest.json`
fails only on `PODTORRENT_NODE_TOKEN is not set`. If it says the engine does
not list the manifest models, fix the ids.

## 4. Get a node token

The operator registers the node at <https://podtorrent.com/register-node> (or
the operator console at <https://dashboard.podtorrent.com/operator>) and saves
the token to a file themselves, for example `~/.podtorrent/token`, readable
only by their account (mode 600 on Linux and macOS). Don't ask them to paste
it to you.

**Check:** the file exists, is not empty and is private. Don't print it.

## 5. Connect

Run the agent with the token read from the file:

```bash
export PODTORRENT_NODE_TOKEN="$(cat ~/.podtorrent/token)"
podtorrent-agent -engine http://127.0.0.1:8000 -manifest manifest.json -metrics-listen 127.0.0.1:9100
```

The default network is `wss://api.podtorrent.com/v0/node/connect`; a node
registered for another network is given its own address, passed as `-network`.

**Check:** the log says `connected`, and `curl 127.0.0.1:9100/metrics` answers.
The node then shows in the operator console with its models.

To keep it running after logout, ask first, then use the service manager
(a systemd unit with `Restart=always`, a launchd agent, a Windows service) or
Docker with `--restart unless-stopped`. Read the token from the file in the
unit; never write it into the unit file.

## When something fails

| Symptom | Fix |
| --- | --- |
| `PODTORRENT_NODE_TOKEN is not set` | The variable is not exported in the shell or unit that runs the agent. |
| `engine at ... not reachable` | The engine is not running at the `-engine` address, or a container cannot reach it. |
| The engine does not list the manifest models | Make the manifest ids match `GET /v1/models` of the engine. |
| Connects, then drops | Check the machine's connection and the token's node name; the agent reconnects by itself. |

Full reference: <https://docs.podtorrent.com/running-a-node/>.
