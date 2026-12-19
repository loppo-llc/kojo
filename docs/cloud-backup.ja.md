# 暗号化クラウドバックアップと復旧手順

> [English](cloud-backup.md)

kojo は `restic` を使った暗号化バックアップを内蔵しています。**設定 → クラウドバックアップ** から有効化すると、kojo の設定ディレクトリ・SQLite データベース・各社プロバイダのセッション履歴を毎日自動で暗号化スナップショットとして保存します。

## スケジュールと世代保持

- **定期実行**: 毎日指定したローカル時刻の `:15`（既定 `04:15`）に実行されます。
- **起動時補完 (catch-up)**: 自動バックアップが有効で、前回の成功から 26 時間以上経過している場合は、起動 5 分後に自動で 1 回実行されます。
- **世代保持**: 既定値は **日次 `7` / 週次 `0` / 月次 `0`**（最大約 1 週間）です。毎バックアップ後に `restic forget` を実行し、前回の prune から 7 日以上経過しているときに `--prune` で不要データを解放します。
- **初回初期化**: 指定したリポジトリが未初期化（`restic cat config --no-lock` が exit 10）の場合のみ、自動で `restic init` を実行します。パスワード誤り等で上書き初期化することはありません。

## バックアップ対象と除外対象

### バックアップに含まれるもの

1. **kojo 設定ディレクトリ全体**（通常 `~/.config/kojo-v1`、Windows は `%APPDATA%\kojo-v1`）
   - 各エージェントのデータディレクトリ（`persona.md`、`MEMORY.md`、`memory/`、成果物等）
   - アバター画像（`global/agents/<id>/avatar.*`）
   - 鍵・認証設定（`auth/`）、拡張機能（`extensions/`）等
2. **一貫ステージングされた SQLite DB**（`VACUUM INTO` で `<configDir>/run/cloudbackup-stage-<ts>/` にコピーし、SHA-256 付きの `manifest.json` を同梱）
   - `kojo.db`、`credentials.db`
   - 各エージェントの `.opencode-home/data/opencode/opencode.db`、`memory/*.db`
   - 「各社トランスクリプトを含める」が ON（既定 ON）のとき:
     - `~/.codex/{thread_history_1,state_5,goals_1,logs_2}.sqlite`
     - `~/.gemini/antigravity-cli/conversation_summaries.db`
3. **各社プロバイダのネイティブ履歴・設定**（「各社トランスクリプトを含める」が ON のとき）
   - Claude: `~/.claude/{projects,history.jsonl,personas,CLAUDE.md,settings.json}`
   - Codex: `~/.codex/{sessions,history.jsonl,generated_images,config.toml,AGENTS.md}`
   - Gemini (agy): `~/.gemini/antigravity-cli/{conversations,brain,history.jsonl,annotations,implicit}`、`~/.gemini/{personas,config}`
   - Grok: `~/.grok/{sessions,memory,memory-v2,projects}`

### バックアップから除外されるもの

- **添付ファイルキャッシュ**: `global/agents/*/attach/**`、およびステージング領域 `agents/*/.kojo/attach/**`。
  - ステージングした `kojo.db` のコピーからも対応する `blob_refs` 行を自動削除するため、復元後の DB とファイルシステムの整合性が保たれます（本番稼働中の `kojo.db` は変更されません）。
  - 復元後、過去チャット内の添付ファイル参照はリンク切れ表示になります。
- **一時・作業・キャッシュ領域**: `agents/*/temp`、`local/agents/*/temp`、`agents/*/index`、`local/agents/*/index`、`agents/*/workdir`、`agents/*/proxy_cache`、`tts-cache`、`snapshots`、`kojo.lock`、`run/**`（稼働中のステージングディレクトリのみ再包含）。
- **仮想環境・パッケージ**: `agents/*/venv`、`**/.venv`、`**/node_modules`、`**/__pycache__`。
- **生の SQLite ファイル**: `*.db*`（WAL/SHM 破損を防ぐため、必ずステージング済みコピーのみを取得）。
- **agy タスクログ**: `~/.gemini/antigravity-cli/brain/**/.system_generated/tasks/*.log`。
- **OS 一時ディレクトリ配下**: ユーザーアップロードの一時ファイル（`{os.TempDir()}/kojo/upload/`）やサムネイルキャッシュ（`{os.TempDir()}/kojo/thumb/`）は設定ディレクトリ外のため元から対象外です。

## 事前準備: オフサイト退避しておく情報

マシンが故障・紛失すると、ローカルに暗号化保存されたバックアップ設定（`kojo.db` と `auth/kek.bin`）は取り出せません。以下の情報を**必ずパスワードマネージャや別媒体にオフサイト保管**してください。

| 項目 | 環境変数名 | 備考 |
| --- | --- | --- |
| リポジトリ URL | `RESTIC_REPOSITORY` | 例: `s3:https://s3.example.com/bucket/kojo` |
| S3 Access Key ID | `AWS_ACCESS_KEY_ID` | 復旧専用には**読み取り専用 (RO) 鍵**の発行・退避を推奨 |
| S3 Secret Access Key | `AWS_SECRET_ACCESS_KEY` | 上記キーのシークレット |
| Restic パスワード | `RESTIC_PASSWORD` | **紛失すると一切復号できません** |
| S3 リージョン（任意） | `AWS_DEFAULT_REGION` | 署名にリージョン明示が必要なプロバイダのみ（例: `ap-northeast-1`, `auto`） |

> 復元コマンドは `restic restore --no-lock` を使用するため、読み取り専用 (RO) の S3 キーでもスナップショット閲覧と完全復元ができます。新しいマシンでバックアップ自体を再開する場合は、読み書き (RW) キーも別途保管しておいてください。

## 災害復旧手順（新しいマシン / クリーン環境）

### 1. `restic` と `kojo` をインストールする

macOS (Homebrew):

```bash
brew install restic
```

Linux:

```bash
sudo apt install restic   # Debian / Ubuntu の例
```

Windows:

```powershell
winget install restic.restic
```

`kojo` も同じマシンへインストールしておきます（`README.ja.md` のインストール手順参照）。

### 2. オフサイト退避した認証情報を環境変数に設定する

macOS / Linux:

```bash
export RESTIC_REPOSITORY="s3:https://s3.example.com/bucket/kojo"
export AWS_ACCESS_KEY_ID="<access-key-id>"
export AWS_SECRET_ACCESS_KEY="<secret-access-key>"
export RESTIC_PASSWORD="<restic-password>"
# リージョン指定が必要なプロバイダのみ:
# export AWS_DEFAULT_REGION="ap-northeast-1"
```

Windows (PowerShell):

```powershell
$env:RESTIC_REPOSITORY = "s3:https://s3.example.com/bucket/kojo"
$env:AWS_ACCESS_KEY_ID = "<access-key-id>"
$env:AWS_SECRET_ACCESS_KEY = "<secret-access-key>"
$env:RESTIC_PASSWORD = "<restic-password>"
# リージョン指定が必要なプロバイダのみ:
# $env:AWS_DEFAULT_REGION = "ap-northeast-1"
```

### 3. スナップショットを確認する

```bash
restic snapshots --no-lock --tag kojo-daily
```

最新のものを戻す場合は `--snapshot latest`（既定）、特定の時点へ戻す場合は一覧の ID をメモします。

### 4. （推奨）空ディレクトリへの隔離復元で中身を確認する

本番ディレクトリへ展開する前に、空ディレクトリへ復元して整合性を確認できます。

```bash
mkdir -p /tmp/kojo-restore-check
kojo --restore-cloud-backup --target-dir /tmp/kojo-restore-check
# 特定スナップショットを指定する場合:
# kojo --restore-cloud-backup --snapshot <snapshot-id> --target-dir /tmp/kojo-restore-check
```

成功すると `manifest.json` による全 SQLite DB の SHA-256 検証まで自動で行われ、展開先パスと検証済み DB 数が表示されます。確認が終わったら `/tmp/kojo-restore-check` は削除してください。

### 5. 本番ディレクトリへフル復元する

稼働中の `kojo` プロセスがある場合は**先に停止**してください（`kojo.lock` が保持されている間、本番復元は安全のため自動で拒否されます）。

```bash
kojo --restore-cloud-backup
```

オプション:

- `--snapshot <id|latest>`: 復元するスナップショット ID（既定: `latest`）
- `--config-dir <path>`: 復元先の設定ディレクトリを上書き指定（既定: `~/.config/kojo-v1` 等）
- `--s3-region <region>`: `AWS_DEFAULT_REGION` を CLI から上書き指定

このコマンドは内部で以下を順に実行します。

1. `restic restore --no-lock` で一時ディレクトリへ展開
2. `run/cloudbackup-stage-*/manifest.json` を読み込み、全ステージング DB のサイズと SHA-256 を検証
3. 設定ディレクトリ配下（`kojo.lock` とステージングディレクトリは除外）およびプロバイダ履歴（`.claude` / `.codex` / `.gemini` / `.grok`）を本番ディレクトリへ原子コピー
4. 既存の `-wal` / `-shm` ファイルを削除したうえで、検証済みの SQLite DB 群を所定パスへ原子配置

### 6. `kojo` を起動して動作確認する

```bash
kojo
```

Web UI を開き、以下を確認します。

- エージェント一覧・記憶（`MEMORY.md` / `memory/`）・会話履歴が戻っていること
- 各プロバイダ CLI（`claude` / `codex` / `agy` / `grok` 等）のログイン状態が必要に応じて有効であること
- **設定 → クラウドバックアップ** の設定を確認し、新しいマシンから定期バックアップを再開する場合は必要に応じて認証情報やスケジュールを見直すこと

環境変数にセットしたシークレットは作業後にシェルから消去してください（`unset RESTIC_REPOSITORY AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY RESTIC_PASSWORD AWS_DEFAULT_REGION`）。

## 日常の復元訓練（`kojo` 稼働中に実行可能）

既存マシンでバックアップが壊れていないか定期的に検証するときは、`--target-dir` に空ディレクトリを指定します。環境変数を省略した場合、ローカルの `kojo.db` と `auth/kek.bin` に保存された暗号化設定を自動で読み取ります。

```bash
# フル隔離復元テスト
kojo --restore-cloud-backup --target-dir /path/to/empty-dir

# 一部ファイル＋DB だけの高速部分検証（--include は複数指定可、manifest.json は自動同梱）
kojo --restore-cloud-backup \
  --target-dir /path/to/empty-dir \
  --include "**/cloudbackup-stage-*/kojo-db/kojo.db" \
  --include "**/MEMORY.md"
```

## トラブルシューティング

- **`config dir is in use by a running kojo process`**
  - 稼働中の `kojo` が `kojo.lock` を保持しています。本番復元をする場合は `kojo` を停止してください。中身を確認したいだけなら `--target-dir <空ディレクトリ>` を指定します。
- **`target-dir ... is not empty`**
  - `--target-dir` には存在しないパスか、完全に空のディレクトリを指定してください。
- **`RESTIC_REPOSITORY not set and not found in local kojo config`**
  - クリーン環境ではローカル設定が存在しないため、手順 2 の環境変数をすべて設定してから実行してください。
- **バックアップ状態に警告（`skipped N unreadable item(s)`）が出る**
  - 一部ファイル（他ユーザー所有ファイル等）が読めず `restic` が exit 3 を返した場合でも、読めた全ファイルで完全なスナップショットが作成され、警告として記録されたうえで世代管理まで継続されます。
- **復元後に過去チャットの添付画像・ファイルが表示されない**
  - 添付ファイル（`global/agents/*/attach/`）はキャッシュ扱いとしてバックアップ対象外のため仕様どおりの挙動です。
