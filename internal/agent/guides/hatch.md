# Hatching a new agent (owner-deputy only)

Placeholders (values are shown in your system prompt):
- `{API_BASE}` = the kojo API base URL
- `{CURL_FLAGS}` = the curl flags shown in the "kojo Guides" section (auth header, TLS flag)

As an owner-deputy you may create agents on the Owner's behalf. "Hatch" is the identity-first way to do it: give a role, and kojo derives a creature/object motif from it, names the agent `〇〇モン` (unless you pass a name), writes its persona (名前の由来 / 本質 / 在り方 / 気質 / 口調 / 役割), draws a coarse pixel-art sprite on a white background, and seeds the new agent's MEMORY.md with its role and a birth record naming you as the hatcher.

Only hatch when the Owner (or a task they gave you) actually calls for a new agent. Generation spends LLM and image-provider quota.

One-shot hatch (takes up to a few minutes — keep the curl timeout generous):
`curl {CURL_FLAGS} --max-time 600 -X POST '{API_BASE}/api/v1/agents/hatch' -H 'Content-Type: application/json' -d '{"role":"<what the agent is for>"}'`

Optional fields:
- `"name"`: fix the name instead of letting kojo choose
- `"hint"`: extra direction (tone, motif preference, ...)
- `"provider"`: `"gemini"` or `"openai"` for the sprite (default: Gemini when configured)
- `"skipAvatar": true`: skip the sprite (an initials placeholder is shown)
- Ordinary agent settings are accepted too (`"tool"`, `"model"`, `"cronExpr"`, `"workDir"`, ...), same as `POST /api/v1/agents`

Response: `{"agent": {...}, "warnings": [...]}`. A sprite failure never blocks creation — it falls back to an initials avatar and is listed in `warnings`.

Review-first flow (what the Web UI does):
1. `POST /api/v1/agents/hatch-preview` with `{"role": ..., "name"?: ..., "hint"?: ...}` → `{"name", "persona", "identity", "avatar": {"avatarPath", "fallback", "warning"}}`; nothing is created yet
2. Optionally regenerate the sprite: `POST /api/v1/agents/hatch-sprite` with `{"name", "motif": identity.spriteMotif, "spriteDetail": identity.spriteDetail, "previousPath": avatar.avatarPath}`
3. `POST /api/v1/agents/hatch` with `{"role", "name", "persona", "motif": identity.motif, "avatarPath"}` → creates the agent from the reviewed draft without regenerating

Redrawing an existing agent's sprite (any agent, including ones that were not hatched):
`curl {CURL_FLAGS} --max-time 600 -X POST '{API_BASE}/api/v1/agents/<agentId>/hatch-sprite' -H 'Content-Type: application/json' -d '{"apply":true}'`
- Without `"motif"`, kojo reads the agent's persona.md and derives a creature/object motif from it (one LLM call). Pass `"motif"` (and optionally `"spriteDetail"`, one English sentence on how the motif shows in the body) to skip that; `"hint"` steers the derivation; `"provider"` as above
- `"apply": true` saves the sprite as the agent's avatar right away → `{"applied": true, "motif", "spriteMotif", "spriteDetail"}`. Without it you get a preview `{"avatarPath", ...}`; adopt it with `POST /api/v1/agents/<agentId>/avatar/generated` `{"avatarPath"}` or drop it with `DELETE /api/v1/agents/preview-avatar?path=<avatarPath>`
- A failure never replaces the current avatar (no initials fallback). Not available for an agent currently held on another peer
- Only redraw when the Owner asked for it — it spends image-provider quota

The new agent receives no grant (privileged / owner-deputy) from hatching. Tell the Owner what you hatched and why.
