# Agent skills

Instructions an operator's coding agent can follow to run a node task end to
end. Machine-readable list: [`index.json`](index.json).

**Migrating?** Find your current version in the "From" column and follow the
skill for the next one. Several versions behind: do them in order.

| To | From | Skill | What it does |
| --- | --- | --- | --- |
| v0.7.0 | v0.6.0 | [migrate-v0.7.0](migrate-v0.7.0/SKILL.md) | Upgrade, then declare image inputs, extra params and image models in the manifest. |

Links by version (v0.7.0 is served from `main` because its tag predates
the skills folder; later versions are pinned to their tag):

- `https://podtorrent.com/migrate/` — this list
- `https://podtorrent.com/migrate/v0.7.0` — the skill that migrates to v0.7.0
- `https://podtorrent.com/migrate/latest` — the newest one
- Also attached to each GitHub release as `migrate-<tag>.SKILL.md`.

## Adding one for a release

1. Create `skills/migrate-vX.Y.Z/SKILL.md` (copy the previous one).
2. Add its entry to `index.json` and a row to this table; set `latest`.
3. Release as usual: CI attaches the file to the release.
