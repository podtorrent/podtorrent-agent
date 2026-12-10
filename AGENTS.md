# AGENTS.md

Instructions for AI coding agents working in this repository. Humans: see
[README.md](README.md) and [CONTRIBUTING.md](CONTRIBUTING.md).

## What this is

The public PodTorrent node agent (Go): an outbound WebSocket client that
forwards OpenAI-compatible requests from the PodTorrent network to an
operator's local engine. The normative protocol is `spec/protocol-v0.md`.

## Commands

```bash
make build   # must succeed
make test    # go test -race ./... ; must pass
make lint    # go vet + golangci-lint (config in .golangci.yml); must report 0 issues
```

Go 1.24+ is required (`go.mod`). Run `gofmt -w` on changed files.

## Map

- `internal/agent/agent.go` — link, slots, forwarding. Most changes land here.
- `internal/agent/inbound.go` — inbound mode listener and TLS.
- `internal/protocol/protocol.go` — wire types. Keep in sync with `spec/protocol-v0.md`.
- `internal/mocknet`, `internal/mockengine` — test doubles, also shipped to operators.
- `internal/e2e_test.go` — end-to-end tests; extend for observable behaviour.
- `internal/agent/lora.go` — LoRA downloads and bookkeeping (spec: "LoRAs"). The only
  place the agent fetches a URL; keep its checks (https, allowed hosts, no internal
  addresses, size cap, hash) intact.
- `internal/comfyvideo` — the video job API in front of ComfyUI (`cmd/podtorrent-comfy-video`);
  a separate binary that listens on loopback and calls only ComfyUI.
- `pkg/*` — the public Go API (`manifest`, `engine`, `node`, `selftest`) for
  programs built on the agent, such as the podtorrent-agent-desktop app. Thin
  wrappers over `internal/*`; others depend on these signatures, so change them
  additively only.
- `cmd/*` — thin CLIs; no logic beyond flags and wiring.

## Rules

- Protocol changes are additive only (optional fields, new message types) and
  must update `spec/protocol-v0.md` in the same change.
- Never log prompt or response content. In the agent, never open a listener
  except in inbound mode (`-listen`), read files other than the manifest and
  TLS files, or call any engine path other than
  `POST /v1/chat/completions`, `GET /v1/models` and the video and image paths in
  the spec (`protocol.Allowed`), plus the three `/v1/loras` requests the agent
  makes itself for LoRAs (spec: "Engine requests"; never network-driven), plus, with `-engine-kind exo` only,
  `GET /state/instances` and `GET /state/runners` (never `/state` itself,
  which holds prompts). The one exception is `pkg/selftest`, which
  plays the network on a 127.0.0.1 listener for the length of a self-test.
- The agent fetches no URL from a request. The one download it makes is a LoRA
  named in a `lora_put` message, under the limits in the spec; never log that
  URL (it is a credential) or send it back.
- No new dependencies without the maintainers' agreement.
- This repo is public: no customer or operator names, private hostnames,
  account ids, tokens or internal discussion in code, docs, tests or commit
  messages. Use neutral examples such as `example-node-01`.
- The network's server code lives in a separate private repository; don't
  reference its internals here beyond what the spec says.
