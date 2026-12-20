# Encrypted Cloud Backup & Recovery

> [日本語](cloud-backup.ja.md)

kojo includes built-in encrypted backups powered by `restic`. Once enabled under **Settings → Cloud Backup**, kojo creates daily encrypted snapshots of its configuration directory, consistent SQLite databases, and native provider session transcripts.

## Schedule & Retention

- **Daily schedule**: Runs once per day at `:15` past the configured local hour (default `04:15`).
- **Startup catch-up**: When enabled, if more than 26 hours have passed since the last successful backup, kojo automatically runs a catch-up backup 5 minutes after startup.
- **Retention**: Defaults to **7 daily / 0 weekly / 0 monthly** (roughly one week of snapshots). `restic forget` runs after every backup, and `--prune` runs when at least 7 days have elapsed since the previous prune.
- **Auto-initialization**: If the target repository is uninitialized (`restic cat config --no-lock` exits with code 10), kojo runs `restic init` automatically. Wrong passwords or connection errors fail without touching the repository.

## What Is Backed Up (and Excluded)

### Included

1. **kojo configuration directory** (default `~/.config/kojo-v1`, or `%APPDATA%\kojo-v1` on Windows)
   - Per-agent data directories (`persona.md`, `MEMORY.md`, `memory/`, deliverables, etc.)
   - Agent avatars (`global/agents/<id>/avatar.*`)
   - Keys and auth state (`auth/`), extensions (`extensions/`), and settings
2. **Consistently staged SQLite databases** (copied via `VACUUM INTO` into `<configDir>/run/cloudbackup-stage-<ts>/` with SHA-256 checksums in `manifest.json`)
   - `kojo.db`, `credentials.db`
   - Per-agent `.opencode-home/data/opencode/opencode.db` and `memory/*.db`
   - When **Include provider transcripts** is enabled (default on):
     - `~/.codex/{thread_history_1,state_5,goals_1,logs_2}.sqlite`
     - `~/.gemini/antigravity-cli/conversation_summaries.db`
3. **Native provider transcripts & config** (when **Include provider transcripts** is enabled)
   - Claude: `~/.claude/{projects,history.jsonl,personas,CLAUDE.md,settings.json}`
   - Codex: `~/.codex/{sessions,history.jsonl,generated_images,config.toml,AGENTS.md}`
   - Gemini (agy): `~/.gemini/antigravity-cli/{conversations,brain,history.jsonl,annotations,implicit}`, `~/.gemini/{personas,config}`
   - Grok: `~/.grok/{sessions,memory,memory-v2,projects}`

### Excluded

- **Attachment cache**: `global/agents/*/attach/**` and staging `agents/*/.kojo/attach/**`.
  - Corresponding `blob_refs` rows are pruned from the staged `kojo.db` copy during backup (never touching the live database), so a restored database stays consistent with the restored filesystem.
  - After restore, attachment references in historical chat messages render as missing/broken links.
- **Temporary, index, and cache directories**: `agents/*/temp`, `local/agents/*/temp`, `agents/*/index`, `local/agents/*/index`, `agents/*/workdir`, `agents/*/proxy_cache`, `tts-cache`, `snapshots`, `kojo.lock`, `run/**` (only the active stage directory is re-included).
- **Virtual environments & dependencies**: `agents/*/venv`, `**/.venv`, `**/node_modules`, `**/__pycache__`.
- **Raw SQLite files**: `*.db*` (backed up exclusively through the consistent `VACUUM INTO` stage).
- **agy task logs**: `~/.gemini/antigravity-cli/brain/**/.system_generated/tasks/*.log`.
- **OS temp directories**: User upload temp files (`{os.TempDir()}/kojo/upload/`) and thumbnail cache (`{os.TempDir()}/kojo/thumb/`) live outside the config directory and are never backed up.

## Prerequisite: Keep Recovery Credentials Off-Site

If your machine is lost or fails, the encrypted credentials stored locally in `kojo.db` + `auth/kek.bin` will be unreachable. Store the following values in a password manager or other off-site location **before** you need them:

| Item | Environment Variable | Notes |
| --- | --- | --- |
| Repository URL | `RESTIC_REPOSITORY` | e.g. `s3:https://s3.example.com/bucket/kojo` |
| S3 Access Key ID | `AWS_ACCESS_KEY_ID` | A **read-only (RO)** key is recommended for recovery |
| S3 Secret Access Key | `AWS_SECRET_ACCESS_KEY` | Secret for the access key above |
| Restic Password | `RESTIC_PASSWORD` | **Snapshots cannot be decrypted if lost** |
| S3 Region (optional) | `AWS_DEFAULT_REGION` | Only for providers requiring an explicit signing region (e.g. `us-east-1`, `ap-northeast-1`, `auto`) |

> Restore runs `restic restore --no-lock`, so a read-only S3 key is sufficient for inspecting snapshots and performing full restores. Keep your read-write key separately if you plan to resume scheduled backups from a replacement machine.

## Disaster Recovery (Clean Machine)

### 1. Install `restic` and `kojo`

macOS (Homebrew):

```bash
brew install restic
```

Linux:

```bash
sudo apt install restic   # Debian / Ubuntu example
```

Windows:

```powershell
winget install restic.restic
```

Install `kojo` on the target machine as well (see `README.md`).

### 2. Export your off-site recovery credentials

macOS / Linux:

```bash
export RESTIC_REPOSITORY="s3:https://s3.example.com/bucket/kojo"
export AWS_ACCESS_KEY_ID="<access-key-id>"
export AWS_SECRET_ACCESS_KEY="<secret-access-key>"
export RESTIC_PASSWORD="<restic-password>"
# Only if your provider requires an explicit region:
# export AWS_DEFAULT_REGION="ap-northeast-1"
```

Windows (PowerShell):

```powershell
$env:RESTIC_REPOSITORY = "s3:https://s3.example.com/bucket/kojo"
$env:AWS_ACCESS_KEY_ID = "<access-key-id>"
$env:AWS_SECRET_ACCESS_KEY = "<secret-access-key>"
$env:RESTIC_PASSWORD = "<restic-password>"
# Only if your provider requires an explicit region:
# $env:AWS_DEFAULT_REGION = "ap-northeast-1"
```

### 3. List available snapshots

```bash
restic snapshots --no-lock --tag kojo-daily
```

Use `latest` (default) for the newest snapshot, or note a specific snapshot ID.

### 4. (Recommended) Verify with an isolated drill restore

Before writing into the live configuration directory, you can restore into an empty directory to verify snapshot integrity:

```bash
mkdir -p /tmp/kojo-restore-check
kojo --restore-cloud-backup --target-dir /tmp/kojo-restore-check
# Or pin a specific snapshot:
# kojo --restore-cloud-backup --snapshot <snapshot-id> --target-dir /tmp/kojo-restore-check
```

kojo verifies every staged SQLite database against `manifest.json`'s SHA-256 checksums and reports the restored paths. Remove `/tmp/kojo-restore-check` once verified.

### 5. Restore into the live config directory

Stop any running `kojo` instance first (live restore refuses to proceed while `kojo.lock` is held).

```bash
kojo --restore-cloud-backup
```

Options:

- `--snapshot <id|latest>`: Snapshot ID to restore (default: `latest`)
- `--config-dir <path>`: Override the target kojo config directory
- `--s3-region <region>`: Override `AWS_DEFAULT_REGION` on the command line

Internally, live restore:

1. Extracts the snapshot into a temporary directory via `restic restore --no-lock`
2. Verifies size and SHA-256 of every staged database listed in `run/cloudbackup-stage-*/manifest.json`
3. Atomically copies the config directory (skipping `kojo.lock` and the stage dir) and restored provider directories (`.claude`, `.codex`, `.gemini`, `.grok`) into place
4. Removes stale `-wal` / `-shm` sidecar files and atomically places the verified SQLite databases

### 6. Start `kojo` and verify

```bash
kojo
```

Open the Web UI and verify:

- Agents, memory (`MEMORY.md` / `memory/`), and conversation history are present
- Provider CLIs (`claude`, `codex`, `agy`, `grok`, etc.) are authenticated as needed
- Review **Settings → Cloud Backup** if you want to resume scheduled backups on the new host

Clear the exported secrets from your shell when finished (`unset RESTIC_REPOSITORY AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY RESTIC_PASSWORD AWS_DEFAULT_REGION`).

## Routine Recovery Drills (Safe While `kojo` Is Running)

To test your backups on a running machine, pass `--target-dir` pointing to an empty directory. If environment variables are omitted, kojo automatically falls back to the encrypted config stored in local `kojo.db` + `auth/kek.bin`.

```bash
# Full isolated drill
kojo --restore-cloud-backup --target-dir /path/to/empty-dir

# Fast partial drill (--include is repeatable; manifest.json is included automatically)
kojo --restore-cloud-backup \
  --target-dir /path/to/empty-dir \
  --include "**/cloudbackup-stage-*/kojo-db/kojo.db" \
  --include "**/MEMORY.md"
```

## Troubleshooting

- **`config dir is in use by a running kojo process`**
  - A live `kojo` daemon holds `kojo.lock`. Stop `kojo` before a live restore, or pass `--target-dir <empty-dir>` for an isolated inspection.
- **`target-dir ... is not empty`**
  - `--target-dir` must not exist yet or must be completely empty.
- **`RESTIC_REPOSITORY not set and not found in local kojo config`**
  - On a clean machine without local config, export the environment variables from Step 2 first.
- **Backup status shows a warning (`skipped N unreadable item(s)`)**
  - When `restic` exits with code 3 because some files could not be read (for example, root-owned files), the snapshot is still created for all readable files, recorded as a warning, and retention continues normally.
- **Attachments in past chats do not render after restore**
  - Expected: agent attachments (`global/agents/*/attach/`) are treated as cache and excluded from backups.
