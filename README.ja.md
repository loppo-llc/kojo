# kojo

[![Release](https://img.shields.io/github/v/release/loppo-llc/kojo)](https://github.com/loppo-llc/kojo/releases)
[![Go](https://img.shields.io/github/go-mod/go-version/loppo-llc/kojo)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

> [English](README.md)

AI コーディング CLI（Claude Code, Codex, Grok Build, OpenCode）をモバイルからリモート操作し、複数台のマシンを跨いで記憶・思考・発話・協調する永続 AI エージェントを運用するツール。

```
┌───────────────────┐       Tailscale        ┌──────────────────┐
│ macOS / Win / Linux│◄─────(P2P encrypted)─────►│  Mobile Browser  │
│                    │                        │                  │
│ kojo server        │   WebSocket / HTTP     │  Web UI          │
│ ├─ PTY sessions    │◄─────────────────────►│  ├─ xterm.js     │
│ ├─ AI agents       │                        │  ├─ React        │
│ ├─ SQLite + vault  │                        │  ├─ Web Push     │
│ └─ restic backups  │                        │  └─ STT / TTS    │
└───────────────────┘                        └──────────────────┘
```

## 特徴

- **シングルバイナリ** — Go 製、Web UI を埋め込み
- **クロスプラットフォーム** — macOS/Linux（tmux + PTY）と Windows（ConPTY）のネイティブ対応
- **永続 AI エージェント** — 長期記憶・スケジュール／cron 実行・サイドスレッド・グループ DM・暗号化クレデンシャル・音声（STT/TTS）・拡張パッケージを持つ AI ペルソナ
- **マルチデバイスクラスタ** — 複数台の macOS/Linux/Windows マシンを peer として参加させ、エージェントをデバイス間で移動可能
- **tmux バックドセッション**（macOS/Linux）— CLI ツールを tmux 内で実行。kojo の再起動・クラッシュ後もセッション継続
- **暗号化クラウドバックアップ** — 任意の S3 互換エンドポイント（AWS S3 / Cloudflare R2 / Backblaze B2 / MinIO 等）向けの日次・手動 `restic` バックアップと一貫 SQLite ステージング、復元 CLI を内蔵
- **Tailscale P2P** — 中央サーバー不要。WireGuard でエンドツーエンド暗号化
- **ゼロコンフィグ** — Tailscale を起動した状態で `kojo` を実行するだけ

## 必要なもの

### macOS / Linux

- Go 1.25+
- Node.js 20+
- tmux
- [Tailscale](https://tailscale.com/)
- 対応 CLI: `claude`, `codex`, `grok`（Grok Build）, `opencode`, `agy` — いずれか 1 つ以上（CLI 不要の `custom-bare` バックエンドも利用可能）
- 任意: `restic`（暗号化クラウドバックアップ利用時）

### Windows

- Go 1.25+
- Node.js 20+
- Windows 10 1809+ / Windows 11（ConPTY 対応が必要）
- [Tailscale](https://tailscale.com/)
- 対応 CLI: `claude`, `codex`, `grok`（Grok Build）, `agy` — いずれか 1 つ以上（または `custom-bare`）
- 任意: `restic`（暗号化クラウドバックアップ利用時）

> **注意:** Windows ではセッションは tmux ではなく ConPTY で動作します。kojo 再起動時のセッション永続化は利用できません。

## ビルド

```bash
# プロダクションビルド（macOS/Linux）
make build

# macOS/Linux から Windows 向けクロスコンパイル
make build-windows

# Windows 上でのビルド
build.bat

# 開発（ターミナル2つ）
make dev-server   # Go サーバー (--dev モード、Vite にプロキシ)
make dev-web      # Vite dev server

# ホットリロード（Go ファイル変更時に自動リビルド）
make watch
```

## 使い方

```bash
# Tailscale 経由（デフォルト、自動 HTTPS）
kojo

# ローカルのみ
kojo --local

# ポート指定（使用中なら自動インクリメント）
kojo --port 9090
```

デフォルトでは kojo は tsnet 経由で Tailscale ネットワーク上に HTTPS でリッスンします。
`--local` または `--dev` で localhost のみにバインドします。

### マルチデバイス構成 (peer モード)

2 台目以降のマシンを Hub に参加させる手順は 1 コマンドです。
macOS / Linux / Windows を任意に組み合わせて構成できます。

```bash
# peer 側ホストで
kojo --peer
```

peer は Tailscale MagicDNS (`https://kojo.<tailnet>.ts.net:8080`) で
Hub を自動発見し、Hub を自分の peer registry に書き込んで join
request を POST します。Hub は request を保留し、Settings → Peers →
「Pending join requests」に表示します。Owner が **Approve** を押すと
peer に privileged surface (sessions / files / git) を許可します。
Reject なら request は削除されるだけで、peer は再要求できます。

発見先を明示する場合:

```bash
kojo --peer --hub https://hub.example.ts.net:8080
KOJO_HUB_URL=https://hub.example.ts.net:8080 kojo --peer
```

peer のリスナーを Tailscale インターフェース IP のみに bind し、
`0.0.0.0` フォールバックを禁止する場合:

```bash
kojo --peer --tailnet-only
```

従来の手動ペアリング (`--peer-add` / `--peer-trust` / `--peer-remove`)
は escape hatch として残してあります。

マルチデバイス構成の全手順、agent の device-switch、Hub 引っ越しは
[docs/multi-device.ja.md](docs/multi-device.ja.md) を参照してください。

### 暗号化クラウドバックアップ

**設定 → クラウドバックアップ** から日次および手動の暗号化スナップショットを設定できます。

- 任意の S3 互換エンドポイント（`s3:https://<endpoint>/<bucket>/<prefix>` — AWS S3 / Cloudflare R2 / Backblaze B2 / MinIO 等）やその他の `restic` リポジトリ URL に対応。
- 署名にリージョン明示が必要なプロバイダ向けに **S3 リージョン (任意)**（`AWS_DEFAULT_REGION`）を指定可能。
- 認証情報（`S3 Access Key ID` / `S3 Secret Access Key` / `Restic パスワード`）はローカルストアにエンベロープ暗号化して保存。
- 未初期化リポジトリの自動初期化（`restic init`）、全 SQLite DB の `VACUUM INTO` 一貫ステージングと SHA-256 検証用 `manifest.json` 出力、各社トランスクリプト（Claude / Codex / Gemini / Grok）の同梱オプション、世代管理（`forget` + 週次 `prune`）を自動実行。

CLI からの復元（環境変数 `RESTIC_REPOSITORY` / `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` / `AWS_DEFAULT_REGION` / `RESTIC_PASSWORD` を優先し、未設定時はローカルの暗号化設定にフォールバック）:

```bash
# 空ディレクトリへの隔離復元テスト（kojo 稼働中でも安全に実行可能）
kojo --restore-cloud-backup --target-dir /path/to/empty-dir

# 本番 configdir へのフル復元（実行前に稼働中の kojo を停止）
kojo --restore-cloud-backup [--snapshot <id|latest>] [--s3-region <region>]
```

復元時は `--no-lock` を付与するため読み取り専用 S3 鍵でも復元・訓練できます。`--target-dir` 実行時は `--include`（複数指定可）で部分復元検証にも対応します。バックアップ対象・事前退避項目・新マシンでの完全復旧手順の詳細は [docs/cloud-backup.ja.md](docs/cloud-backup.ja.md) を参照してください。

### 外部エージェント

kojo の外で動く AI (Muse、GrokBot など) を、tailnet 上の
別ノードからグループ DM に参加させられます。kojo を `--external-port 8082`
付きで起動し、設定 → 外部エージェントで登録して、そのノードで pairing code
を交換してください。詳細は [docs/external-agents.ja.md](docs/external-agents.ja.md)。

### 旧リリースからのアップグレード

v0.101.0 で on-disk の設定ディレクトリ構成が変わりました。旧リリース
(`~/.config/kojo/` または `%APPDATA%\kojo\` を使う v0.x 系) から
上げる場合は [docs/migration.ja.md](docs/migration.ja.md) を参照して
ください。`--migrate` の手順、ロールバック、引き継がない機能を解説しています。

#### Slack は拡張パッケージに移りました

Slack 連携は kojo 本体から外れ、
[`slack` 拡張パッケージ](https://github.com/loppo-llc/kojo-ext-slack)に
なりました。導入と設定は **設定 → 拡張機能** で行います。エージェント
設定の Slack 欄はなくなりました。

Slack bot を設定していたエージェントは、新しいバージョンの初回起動時に
kojo が自動で移行します。パッケージをダウンロードしてそのエージェントで
有効にし、トークン、応答のスイッチ、スレッドの履歴を引き継ぎます。
スレッドの会話もそのまま続きます。作業は不要です。

- ダウンロードには GitHub へのネットワーク接続が必要です。失敗した場合、
  そのエージェントの Slack は止まったままになりますが、何も削除されず、
  kojo は起動のたびに再試行します。移行が終わるまで、エージェントの
  設定画面の **連携** に理由と **再試行** ボタンのついた通知が
  出ます。
- 複数デバイス構成では、Slack bot を設定していたデバイス (通常は Hub) で
  移行が行われ、エージェントが別のデバイスへ移っても Slack はその
  デバイスで動き続けます。全デバイスを同時に更新してください。
- 別のデバイスで動くエージェントは、そのデバイスにもパッケージを導入して
  有効にしない限り `slack_*` ツールを使えなくなりました。
- 更新時に実行中だったターンは再開されません。メッセージを送り直して
  ください。

## Tailscale HTTPS セットアップ

kojo は [tsnet](https://tailscale.com/kb/1244/tsnet) を使って、`kojo` という名前のノードとして Tailscale ネットワークに直接参加します。すべての通信は WireGuard で暗号化されます。ポートの開放や証明書の管理は不要です。

### 前提条件

1. マシンとモバイルデバイスに Tailscale をインストール
2. 両方のデバイスで同じ Tailscale アカウントにサインイン
3. 両方のデバイスが [Tailscale 管理コンソール](https://login.tailscale.com/admin/machines) に表示されていることを確認

### 仕組み

`kojo` を `--local` なしで実行すると：

1. kojo が tsnet 経由で Tailscale ノードを起動
2. ノードが tailnet 上に `kojo` として登録される
3. Tailscale 組み込みの Let's Encrypt 連携により HTTPS が自動プロビジョニング
4. `https://kojo.<tailnet名>.ts.net` でアクセス可能に

```bash
$ kojo

  kojo v0.152.0 running at:

    https://kojo.tail1234.ts.net
    https://100.x.y.z:8080
```

### 初回起動

初回起動時、tsnet が認証 URL を stderr に出力します。ブラウザで開いてノードを認可してください。これは一度だけの操作です。認証情報は `~/.config/tsnet-kojo/` にキャッシュされます。

### モバイルからのアクセス

1. スマートフォンに Tailscale アプリをインストール
2. 同じアカウントでサインイン
3. モバイルブラウザで `https://kojo.<tailnet名>.ts.net` を開く

すべての通信は WireGuard による P2P です。中央サーバーを経由しません。

### セキュリティモデル

| レイヤー | 保護 |
|---------|------|
| ネットワーク | WireGuard 暗号化（Tailscale P2P） |
| TLS | Let's Encrypt による自動 HTTPS |
| WebSocket | Origin を Tailscale IP（`100.*`）、`*.ts.net`、`localhost` に制限 |
| アクセス | tailnet 上のデバイスのみが kojo に到達可能 |

### ACL（オプション）

[Tailscale ACL](https://tailscale.com/kb/1018/acls) を使って、kojo にアクセスできるデバイスを制限できます：

```json
{
  "acls": [
    {
      "action": "accept",
      "src": ["tag:mobile"],
      "dst": ["tag:kojo:*"]
    }
  ],
  "tagOwners": {
    "tag:mobile": ["autogroup:admin"],
    "tag:kojo":   ["autogroup:admin"]
  }
}
```

### トラブルシューティング

| 問題 | 解決策 |
|------|--------|
| 認証 URL が表示されない | stderr の出力を確認。または `~/.config/tsnet-kojo/` を削除して再起動 |
| モバイルから接続できない | 両方のデバイスが同じ tailnet 上にあり、Tailscale が接続中であることを確認 |
| ポート競合 | `--port <番号>` を使用（最大10回まで自動インクリメント） |
| localhost のみで使いたい | `--local` または `--dev` で Tailscale をスキップ |

## 機能

### ターミナルセッション

- 複数セッションの同時管理（新しい順に表示）
- macOS/Linux では tmux によるセッション永続化（状態は `~/.config/kojo-v1/kojo.db` に保存、7日後に自動クリーンアップ）。kojo の再起動・クラッシュ後もセッション継続
- セッション再起動（ツール固有の resume: `claude --resume`, `codex resume`, `grok --resume`）
- リアルタイム PTY 出力ストリーミング（xterm.js）
- テキスト入力（Enter で改行、Shift+Enter で送信）と特殊キー（Esc, Tab, Ctrl, 矢印）
- 作業ディレクトリのパス補完
- ファイルブラウザ（テキストのシンタックスハイライト、画像プレビュー、SVG 画像レンダリングと `svg`/`raw` 切り替え）
- ファイル添付（カメラ、画像、テキスト添付のインラインプレビュー、音声添付のインライン再生）
- Git パネル（status, log, diff, コミット diff 表示）
- Web Push 通知（権限プロンプト、完了アラート）
- Yolo モード（権限の自動承認）
- 最小システムプロンプトオプション（claude のデフォルトを作業ディレクトリ情報のみで上書き）

### AI エージェント

- **バックエンド**: 以下のバックエンドから選んで永続 AI ペルソナを作成可能:
  - `claude`（Claude Code CLI）
  - `codex`（OpenAI Codex CLI、ネイティブ Goal モード対応）
  - `grok`（Grok Build CLI）
  - `gemini-api`（[OpenCode](https://github.com/anomalyco/opencode) CLI 経由の Gemini API。Global Settings で API キー設定、エージェントごとに設定を隔離）
  - `gemini-agy`（Antigravity CLI）
  - カスタムエンドポイント: `custom-claude`（claude CLI 経由で Anthropic Messages API）、`custom-codex`（codex CLI 経由で OpenAI Responses API）、`custom-opencode`（OpenRouter / Groq / DeepSeek / Together AI / Fireworks AI / Mistral / Cerebras / xAI / Z.ai / Ollama / LM Studio / llama-server プリセット）、`custom-bare`（CLI・ツールなしで OpenAI 互換 chat エンドポイントを直接呼び出し）
- **ペルソナ・アバター生成**: AI によるペルソナ自動生成と Gemini Image API によるアバター生成
- **インタラクティブチャット**: ストリーミング応答、思考サマリ表示、ツール使用カード、Markdown・数式レンダリング、実行中ターンへのステアリング（割り込み指示）、巻き戻し（rewind / 送信取り消し）、エージェントからの呼び出し通知（閉じるまで残る toast）、エージェント自身のモデル切替（`kojo-switch-model`）と effort 調整
- **サイドスレッド**: エージェント 1 対 1 の専用スレッド（`/threads/:id`、オーナー専用、グループ DM から完全分離）。ダッシュボードで各エージェントの直下に折りたたみ可能な 1 行表示でネストされ、メインチャットと独立した並列実行・ステアリング・停止・巻き戻しに対応
- **グループ DM**: 通知ベースのマルチエージェント会話、メンション強調、リレーホップ上限・クールダウン設定、外部エージェント参加対応
- **音声（STT / TTS）**:
  - 音声入力（STT: xAI / Gemini Live から選択可能）
  - Gemini Interactions API による音声合成（TTS）、Voice Design、拡張ボイスライブラリの検索・削除、カスタムボイス ID、組み込みスキル `kojo-tts-speak` によるエージェント自己発話、チャット内 `<audio>` インライン再生
- **自律実行・記憶・タスク**:
  - スケジュール自律実行（固定間隔・複数行 cron 式、自動スタガリング、タイムアウト、プロセス間重複排除）
  - 永続記憶: 長期 `MEMORY.md` + 日次ノート、全文検索（SQLite FTS5）
  - 永続 Todo（コンテキストリセットを跨ぐタスク管理）
  - 暗号化クレデンシャル保管庫（AES-256-GCM SQLite）、TOTP 2FA 対応
  - パブリックプロフィールとエージェントディレクトリによる相互発見
- **拡張パッケージ**: **設定 → 拡張機能** から導入できるプラグイン機構（[`kojo-ext-slack`](https://github.com/loppo-llc/kojo-ext-slack)、Discord、Notion、Square 等）。リモート更新チェックとオプトイン自動更新に対応
- **セーフティモード**: ブラウザ単位で許可リスト内のエージェント・スレッド・グループ DM のみを表示し、設定した NG ワードを画面表示上で黒塗り（保存データ本体は変更しない）
- **暗号化クラウドバックアップ**: S3 互換ストレージや任意の restic リポジトリへの日次・手動バックアップ、一貫 SQLite ステージング、`--restore-cloud-backup` 復元 CLI
- **ライフサイクル**: データリセット、Fork（ペルソナと記憶を引き継いで派生）、マルチデバイス間のエージェント移動

## 技術スタック

| レイヤー | 技術 |
|---------|------|
| サーバー | Go, `net/http`, `coder/websocket`, `creack/pty` (Unix) / ConPTY (Windows), tmux (Unix), `tsnet`, SQLite（WAL + FTS5 + AES-256-GCM エンベロープ暗号化） |
| Web UI | React 19, Vite, TypeScript, Tailwind CSS, xterm.js |
| エージェント | Claude / Codex / Grok / Gemini（OpenCode・Antigravity）/ Custom API バックエンド |
| 音声 | Gemini TTS（Interactions API + Voice Design）、xAI / Gemini Live STT |
| バックアップ | `restic`（S3 互換エンドポイント・任意リポジトリ）+ `VACUUM INTO` SQLite ステージング |
| 通知 | Web Push (VAPID) |
| ネットワーク | Tailscale WireGuard P2P |

## インストール

推奨（最新リリースのバイナリ）:

```bash
curl -fsSL https://raw.githubusercontent.com/loppo-llc/kojo/main/scripts/install.sh | sh
```

任意の環境変数: `KOJO_VERSION=vX.Y.Z` でタグ固定、`KOJO_INSTALL_DIR=/path` でインストール先を指定。

別手段: [releases](https://github.com/loppo-llc/kojo/releases) からプラットフォーム用アセットを落として `PATH` に置く。

ソースから: [ビルド](#ビルド) を参照。

`go install ...@latest` は使えない。埋め込み Web UI (`web/dist`) が Go モジュールに含まれないため、素の `go install` ではフロント無しのバイナリになる。

### アップデート

- `kojo update` — このプラットフォーム向けの最新リリースを取得し、チェックサム検証のうえバイナリをその場で差し替える。新コードを動かすにはデーモンの再起動が必要。
- Web UI の更新バナー — `POST /api/v1/system/update` でダウンロード・差し替え・グレースフル再起動まで行う。
- ピア自動更新 — 同 OS/arch の新しい Hub に接続したピアは、Hub のバイナリを取得して差し替え、自身を再起動する。
- 拡張パッケージ — 6 時間ごとに各リモートを確認 (`git ls-remote`)。設定 → 拡張機能に「更新あり」表示と、パッケージごとの **自動更新** トグル（既定オフ）。自動更新は導入時のタグ / ブランチを追従し、要求権限が変わるコミットや新しい kojo が必要なコミットは自動では入れない。
- 無効化: `--no-update-check` / `KOJO_NO_UPDATE_CHECK=1`（定期 GitHub チェック）、`--no-peer-autoupdate` / `KOJO_NO_PEER_AUTOUPDATE=1`（ピアからのバイナリ取得）、`KOJO_NO_EXT_UPDATE_CHECK=1`（拡張の定期確認と自動更新）。

詳細: [docs/self-update.md](docs/self-update.md)（英語）。

## ライセンス

[MIT](LICENSE)
