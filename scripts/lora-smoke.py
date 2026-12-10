#!/usr/bin/env python3
"""Smoke test for client-uploaded LoRAs against a real ComfyUI (spec: "LoRAs").

Runs podtorrent-comfy-video on a spare loopback port next to your normal setup;
it does not touch the running agent or adapter, and never contacts the network.
Python 3 standard library only.

    python3 scripts/lora-smoke.py                 # finds everything it can
    python3 scripts/lora-smoke.py --help          # to set things by hand

What it does:
  1. finds the running adapter's flags and ComfyUI's folder (or takes them as flags)
  2. copies your marked workflow(s) and adds one LoraLoaderModelOnly per slot
     (originals are never modified)
  3. starts the adapter with -lora-slots on --port, and tests the LoRA API:
     wrong hash, bad file, good upload, listing
  4. renders the same seed four ways (original workflow; slots unused; slot at
     scale 0; slot at scale 0.8) and compares them
  5. deletes the LoRA it uploaded and stops the adapter

Everything it creates is listed in <workdir>/changes.log.
"""
import argparse, hashlib, json, os, shlex, struct, subprocess, sys, time
import urllib.error, urllib.request

LORA_CLASSES = ("LoraLoader", "LoraLoaderModelOnly")


def die(msg):
    print("ERROR:", msg)
    sys.exit(2)


def process_cmdlines():
    try:
        if os.name == "nt":
            out = subprocess.run(
                ["powershell", "-NoProfile", "-Command",
                 "Get-CimInstance Win32_Process | ForEach-Object { $_.CommandLine }"],
                capture_output=True, text=True, timeout=30).stdout
        else:
            out = subprocess.run(["ps", "-axo", "args="], capture_output=True, text=True, timeout=30).stdout
    except Exception:
        return []
    return [l.strip() for l in out.splitlines() if l.strip()]


def parse_flags(cmdline):
    try:
        toks = shlex.split(cmdline, posix=(os.name != "nt"))
    except ValueError:
        toks = cmdline.split()
    flags, i = {}, 1
    while i < len(toks):
        t = toks[i]
        if t.startswith("-"):
            k = t.lstrip("-")
            if "=" in k:
                k, v = k.split("=", 1)
                flags[k] = v
            elif i + 1 < len(toks) and not toks[i + 1].startswith("-"):
                flags[k] = toks[i + 1]
                i += 1
            else:
                flags[k] = ""
        i += 1
    return flags


def patch_workflow(wf, slots):
    """Insert a LoraLoaderModelOnly chain between the model source and its users."""
    if "{{lora1}}" in json.dumps(wf):
        return wf, "already has LoRA slots"
    users = []  # (node id, ref)
    for nid, node in wf.items():
        ref = node.get("inputs", {}).get("model") if isinstance(node, dict) else None
        if isinstance(ref, list) and len(ref) == 2 and str(ref[0]) in wf:
            users.append((nid, ref))
    srcs = {(str(r[0]), r[1]) for _, r in users}
    if len(srcs) != 1:
        found = ", ".join("%s:%s" % s for s in sorted(srcs)) or "none"
        raise ValueError("expected one model source feeding the samplers, found: " + found +
                         " (edit the workflow by hand, see docs/comfyui-video.md)")
    src, idx = next(iter(srcs))
    prev = [src, idx]
    free = lambda base: base if base not in wf else next(
        "%s_%d" % (base, n) for n in range(2, 1000) if "%s_%d" % (base, n) not in wf)
    ids = []
    for i in range(1, slots + 1):
        nid = free("pt_lora%d" % i)
        ids.append(nid)
        wf[nid] = {"class_type": "LoraLoaderModelOnly",
                   "inputs": {"model": prev, "lora_name": "{{lora%d}}" % i,
                              "strength_model": "{{lora%d_scale}}" % i}}
        prev = [nid, 0]
    for nid, ref in users:
        wf[nid]["inputs"]["model"] = prev
    return wf, "model source %s -> %s" % (src, " -> ".join(ids))


def synthetic_lora(path):
    """A tiny valid safetensors file: tests the plumbing, not the LoRA effect."""
    hdr = json.dumps({"__metadata__": {"format": "pt"},
                      "pt.test.lora_down.weight": {"dtype": "F32", "shape": [1, 4], "data_offsets": [0, 16]}}).encode()
    hdr += b" " * (-len(hdr) % 8)
    with open(path, "wb") as f:
        f.write(struct.pack("<Q", len(hdr)) + hdr + b"\0" * 16)


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()


def frame_hashes(path):
    """MD5 of every decoded video frame, or None without ffmpeg."""
    try:
        out = subprocess.run(["ffmpeg", "-v", "error", "-i", path, "-map", "0:v:0", "-f", "framemd5", "-"],
                             capture_output=True, text=True, timeout=600).stdout
    except (OSError, subprocess.SubprocessError):
        return None
    return [l.rsplit(",", 1)[-1].strip() for l in out.splitlines() if l and not l.startswith("#")]


def lora_key_style(path):
    """Warn when a LoRA's keys use the diffusers 'transformer.' prefix, which ComfyUI 0.47 does not map for LTX."""
    try:
        with open(path, "rb") as f:
            n = struct.unpack("<Q", f.read(8))[0]
            keys = [k for k in json.loads(f.read(n)) if k != "__metadata__"]
    except Exception:
        return
    if keys and all(k.startswith("transformer.") for k in keys):
        print("WARNING: this LoRA's keys start with 'transformer.' (diffusers style). Some ComfyUI versions")
        print("         ignore such keys for LTX ('lora key not loaded' in ComfyUI's console). If the 0.8 render")
        print("         shows no change, rerun with --adapter-args '-lora-strip-prefix transformer.'.")


def http(method, url, body=None, headers=None, timeout=120):
    req = urllib.request.Request(url, data=body, method=method, headers=headers or {})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def put_file(base, sha, path):
    with open(path, "rb") as f:
        return http("PUT", "%s/v1/loras/%s" % (base, sha), f.read(), {"Content-Type": "application/octet-stream"})


results = []


def check(name, ok, detail=""):
    results.append((name, ok))
    print("%s  %s %s" % ("PASS" if ok else "FAIL", name, ("- " + detail) if detail else ""))
    return ok


def run_job(base, body, out, timeout):
    st, raw = http("POST", base + "/v1/videos", json.dumps(body).encode(), {"Content-Type": "application/json"})
    if st >= 300:
        return None, "submit %d %s" % (st, raw[:300].decode("utf8", "replace"))
    job = json.loads(raw)
    t0 = time.time()
    while time.time() - t0 < timeout:
        st, raw = http("GET", "%s/v1/videos/%s" % (base, job["id"]))
        j = json.loads(raw)
        if j.get("status") == "completed":
            st, data = http("GET", "%s/v1/videos/%s/content" % (base, job["id"]), timeout=600)
            if st != 200:
                return None, "content %d" % st
            with open(out, "wb") as f:
                f.write(data)
            return out, "%.0fs" % (time.time() - t0)
        if j.get("status") == "failed":
            return None, "failed: %s" % json.dumps(j.get("error"))
        time.sleep(3)
    return None, "timed out"


class Adapter:
    def __init__(self, binary, port, flags, log):
        self.base = "http://127.0.0.1:%d" % port
        self.log = open(log, "wb")
        self.p = subprocess.Popen([binary, "-listen", "127.0.0.1:%d" % port] + flags,
                                  stdout=self.log, stderr=self.log)

    def wait(self):
        for _ in range(60):
            if self.p.poll() is not None:
                return False
            try:
                if http("GET", self.base + "/v1/models", timeout=3)[0] == 200:
                    return True
            except Exception:
                pass
            time.sleep(1)
        return False

    def stop(self):
        if self.p.poll() is None:
            self.p.terminate()
            try:
                self.p.wait(10)
            except subprocess.TimeoutExpired:
                self.p.kill()
        self.log.close()


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--bin-dir", help="folder with podtorrent-comfy-video (default: build it into <workdir>/bin)")
    ap.add_argument("--workdir", default="lora-smoke-work", help="where copies, logs and clips go")
    ap.add_argument("--port", type=int, default=8190)
    ap.add_argument("--comfy-dir", help="ComfyUI folder (has models/ and output/); found from the running adapter")
    ap.add_argument("--comfy-url", help="ComfyUI URL (default: from the running adapter, else http://127.0.0.1:8188)")
    ap.add_argument("--workflow", help="marked workflow(s), same syntax as the adapter's -workflow")
    ap.add_argument("--model", help="model id (default: from the running adapter)")
    ap.add_argument("--adapter-args", default="", help="more adapter flags, quoted (sizes, fps, frame-multiple, ...)")
    ap.add_argument("--lora", help="a LoRA .safetensors for your model (default: smallest 'ltx' one in models/loras, else a tiny synthetic file)")
    ap.add_argument("--slots", type=int, default=1)
    ap.add_argument("--seed", type=int, default=42)
    ap.add_argument("--seconds", help="clip length for the test renders (default: the adapter's minimum)")
    ap.add_argument("--timeout", type=int, default=1800, help="seconds to wait per render")
    ap.add_argument("--skip-jobs", action="store_true", help="only test the LoRA API, render nothing")
    a = ap.parse_args()

    work = os.path.abspath(a.workdir)
    os.makedirs(work, exist_ok=True)
    changes = open(os.path.join(work, "changes.log"), "a")
    note = lambda s: (changes.write(time.strftime("%F %T ") + s + "\n"), changes.flush())

    # 1. discover
    live = {}
    for c in process_cmdlines():
        if "podtorrent-comfy-video" in c and "lora-smoke" not in c:
            live = parse_flags(c)
            print("found a running adapter; reusing its settings")
            break
    comfy_url = a.comfy_url or live.get("comfy") or "http://127.0.0.1:8188"
    workflow = a.workflow or live.get("workflow")
    model = a.model or live.get("model")
    if not workflow or not model:
        die("could not find the running adapter; pass --workflow and --model (and --adapter-args)")
    comfy_dir = a.comfy_dir
    for k in ("output-dir", "input-dir"):
        if not comfy_dir and live.get(k):
            comfy_dir = os.path.dirname(os.path.abspath(live[k]).rstrip("/\\"))
    if not comfy_dir:
        for c in process_cmdlines():
            if "main.py" in c and "comfy" in c.lower():
                for t in shlex.split(c, posix=(os.name != "nt")):
                    if t.endswith("main.py"):
                        comfy_dir = os.path.dirname(os.path.abspath(t))
    if not comfy_dir:
        die("could not find ComfyUI's folder; pass --comfy-dir")
    lora_dir = os.path.join(comfy_dir, "models", "loras")
    if not os.path.isdir(lora_dir):
        die("no models/loras under " + comfy_dir)
    print("ComfyUI:", comfy_url, " folder:", comfy_dir, " model:", model)

    # binary
    exe = "podtorrent-comfy-video" + (".exe" if os.name == "nt" else "")
    bindir = a.bin_dir or os.path.join(work, "bin")
    binary = os.path.join(bindir, exe)
    if not a.bin_dir:  # always rebuild our own copy (a no-op when nothing changed), so no stale binary is reused
        repo = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
        print("building", exe)
        r = subprocess.run(["go", "build", "-buildvcs=false", "-o", bindir + os.sep, "./cmd/podtorrent-comfy-video"], cwd=repo)
        if r.returncode:
            die("go build failed (need Go 1.24+), or pass --bin-dir")
        note("built " + binary)

    # 2. patched workflow copies
    modes, patched = [], []
    for item in workflow.split(","):
        mode, sep, path = item.partition("=")
        if not sep:
            mode, path = "", item
        with open(path) as f:
            wf = json.load(f)
        try:
            wf, how = patch_workflow(wf, a.slots)
        except ValueError as e:
            die("%s: %s" % (path, e))
        dst = os.path.join(work, "lora-" + os.path.basename(path))
        with open(dst, "w") as f:
            json.dump(wf, f)
        note("wrote " + dst)
        print("patched %s (%s)" % (os.path.basename(path), how))
        patched.append((mode + "=" if mode else "") + dst)
    common = ["-comfy", comfy_url, "-model", model, "-state", ""]
    for k in ("sizes", "min-seconds", "max-seconds", "default-seconds", "fps", "frame-multiple",
              "frame-offset", "default-quality", "params", "input-dir", "output-dir"):
        if live.get(k):
            common += ["-" + k, live[k]]
    common += shlex.split(a.adapter_args, posix=(os.name != "nt"))

    # LoRA file
    lora = a.lora
    real = bool(lora)
    if not lora:
        cands = [os.path.join(lora_dir, n) for n in os.listdir(lora_dir)
                 if n.lower().endswith(".safetensors") and "ltx" in n.lower() and not n.startswith("pt-")]
        cands = [c for c in cands if os.path.getsize(c) < (2 << 30)]
        if cands:
            lora, real = min(cands, key=os.path.getsize), True
            print("using existing LoRA:", os.path.basename(lora))
    if not lora:
        lora = os.path.join(work, "synthetic.safetensors")
        synthetic_lora(lora)
        print("no LTX LoRA found; using a tiny synthetic file (checks the plumbing, not the look).",
              "Pass --lora <file> for a real one.")
    lora_key_style(lora)
    sha = sha256_file(lora)
    bad = os.path.join(work, "bad.bin")
    with open(bad, "wb") as f:
        f.write(b"this is not a safetensors file at all")

    # 3. LoRA API
    ad = Adapter(binary, a.port, common + ["-workflow", ",".join(patched), "-lora-dir", lora_dir,
                                            "-lora-slots", str(a.slots)], os.path.join(work, "adapter-lora.log"))
    clips = {}
    try:
        if not check("adapter starts with LoRA slots", ad.wait(), "see " + os.path.join(work, "adapter-lora.log")):
            return finish(1)
        base = ad.base
        st, _ = put_file(base, "0" * 64, lora)
        check("wrong hash is refused", 400 <= st < 500, "HTTP %d" % st)
        bsha = sha256_file(bad)
        st, _ = put_file(base, bsha, bad)
        check("non-safetensors file is refused", 400 <= st < 500, "HTTP %d" % st)
        check("nothing stored by the refusals", not any(n.startswith("pt-" + "0" * 8) or n.startswith("pt-" + bsha[:8])
                                                         for n in os.listdir(lora_dir)))
        existed = os.path.exists(os.path.join(lora_dir, "pt-%s.safetensors" % sha))
        st, _ = put_file(base, sha, lora)
        check("upload accepted", st in (200, 201), "HTTP %d" % st)
        if not existed:
            note("uploaded %s into %s" % ("pt-" + sha + ".safetensors", lora_dir))
        files = os.listdir(lora_dir)
        check("pt-<sha>.safetensors written", "pt-%s.safetensors" % sha in files)
        check("pt-null.safetensors present", "pt-null.safetensors" in files)
        st, raw = http("GET", base + "/v1/loras")
        check("GET /v1/loras lists it", st == 200 and sha in raw.decode(), raw[:120].decode("utf8", "replace"))

        # 4. renders
        if not a.skip_jobs:
            secs = a.seconds or live.get("min-seconds") or "5"
            ldef = {"model": model, "prompt": "a lighthouse on a cliff at dusk, waves crashing, slow camera pan",
                    "seed": a.seed, "seconds": str(secs)}
            jobs = [("B_slots_unused", ad, {}),
                    ("C_scale_0", ad, {"loras": [{"sha256": sha, "scale": 0}]}),
                    ("D_scale_0.8", ad, {"loras": [{"sha256": sha, "scale": 0.8}]})]
            for name, ap_, extra in jobs:
                print("rendering", name, "...")
                out, info = run_job(ap_.base, dict(ldef, **extra), os.path.join(work, name + ".mp4"), a.timeout)
                check("render " + name, out is not None, info)
                if out:
                    clips[name] = out
        st, _ = http("DELETE", "%s/v1/loras/%s" % (base, sha))
        check("LoRA delete", st in (200, 204), "HTTP %d" % st)
        note("deleted pt-%s.safetensors" % sha)
        check("file removed", "pt-%s.safetensors" % sha not in os.listdir(lora_dir))
    finally:
        ad.stop()

    # baseline: original workflow, no LoRA support
    if not a.skip_jobs and clips:
        orig = Adapter(binary, a.port, common + ["-workflow", workflow], os.path.join(work, "adapter-orig.log"))
        try:
            if orig.wait():
                print("rendering A_original ...")
                out, info = run_job(orig.base, ldef, os.path.join(work, "A_original.mp4"), a.timeout)
                check("render A_original (your workflow, unchanged)", out is not None, info)
                if out:
                    clips["A_original"] = out
        finally:
            orig.stop()
        # Compare decoded frames: ComfyUI writes the whole workflow into the mp4
        # metadata, so the files differ whenever the workflow does.
        fr = {k: frame_hashes(v) for k, v in clips.items()}
        if any(v is None for v in fr.values()):
            print("\nffmpeg not found: cannot compare frames. Install it, or compare the clips by eye;")
            print("the files themselves always differ (workflow metadata).")
        else:
            def diff(x, y):
                if x not in fr or y not in fr:
                    return None
                n = max(len(fr[x]), len(fr[y]))
                return sum(1 for i in range(n) if i >= len(fr[x]) or i >= len(fr[y]) or fr[x][i] != fr[y][i]), n
            for name, x, y in (("no-op slot leaves output unchanged (A == B)", "A_original", "B_slots_unused"),
                               ("scale 0 equals unused slot (B == C)", "B_slots_unused", "C_scale_0")):
                d = diff(x, y)
                if d:
                    check(name, d[0] == 0, "%d of %d frames differ" % d)
            d = diff("B_slots_unused", "D_scale_0.8")
            if d and real:
                ok = d[0] > 0
                check("LoRA at 0.8 changes the frames (B != D)", ok,
                      "%d of %d frames differ" % d + ("" if ok else
                      "; the LoRA had no effect. Look for 'lora key not loaded' in ComfyUI's console"))
        print("\nclips are in", work, "- watch A, B and D.")
    return finish(0)


def finish(_):
    bad = [n for n, ok in results if not ok]
    print("\n%d checks, %d failed%s" % (len(results), len(bad), (": " + "; ".join(bad)) if bad else ""))
    print("Send the whole output above back, plus the adapter-*.log files in the work folder.")
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main()
