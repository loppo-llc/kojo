// Lightweight UI internationalization (Japanese / English built in, plus any
// language an installed extension contributes).
//
// Design:
//   - Locale is a global module-level value with a subscriber set, exposed to
//     React via useSyncExternalStore (useLocale). setLocale() persists the
//     override to localStorage and notifies every subscriber, so a language
//     switch re-renders the whole app without a provider tree.
//   - Detection order: localStorage "kojo.locale" override → navigator.language
//     ("ja*" → ja) → "en".
//   - Dictionaries are keyed by stable English-ish keys; each entry has ja+en.
//   - Extension locales are overlays: a flat key→string map fetched from
//     /api/v1/locales/{tag} and registered at boot. Keys an overlay omits fall
//     back to English, so a half-finished translation is still usable. The
//     bundle is built ahead of time, so this is the only way a package can add
//     a language — it ships data, never code.
//   - t(key, params?) interpolates {name}-style placeholders. A missing key
//     returns the key itself (fail-soft) and console.warns in dev.
//
// Only user-visible UI strings live here. Log/console text, API error codes,
// model/tool names, file paths, and anything sent to the server stay literal.

import { useSyncExternalStore } from "react";
import { authHeaders } from "./auth";

/** The languages compiled into the bundle. Every message has these two. */
export type BuiltinLocale = "ja" | "en";

/**
 * A language tag. Either a builtin or an extension-contributed BCP 47 tag;
 * `string` rather than a union because the set is only known at runtime.
 */
export type Locale = string;

const STORAGE_KEY = "kojo.locale";

/** Mirrors the server's localeTagRe so a junk localStorage value is ignored. */
const TAG_RE = /^[a-z]{2,3}(?:-[A-Za-z0-9]{2,8}){0,3}$/;

function isBuiltin(loc: Locale): loc is BuiltinLocale {
  return loc === "ja" || loc === "en";
}

function detect(): Locale {
  try {
    const saved = localStorage.getItem(STORAGE_KEY);
    // Any well-formed tag is accepted, not just the ones currently
    // installed: extension locales load asynchronously, so a saved tag
    // is generally still unknown at this point. Until its catalogue
    // arrives the UI reads English, which is also what happens if the
    // extension providing it was uninstalled.
    if (saved && TAG_RE.test(saved)) return saved;
  } catch {
    /* localStorage unavailable (private mode / SSR) — fall through */
  }
  if (
    typeof navigator !== "undefined" &&
    navigator.language?.startsWith("ja")
  ) {
    return "ja";
  }
  return "en";
}

let current: Locale = detect();
const listeners = new Set<() => void>();

// useSyncExternalStore re-renders only when getSnapshot returns a value
// Object.is says is different. The locale alone is not enough: a
// catalogue arriving or the contributed-language list changing must
// re-render too, and neither of those changes `current`. So the
// snapshot is the locale plus a revision counter that every mutation
// bumps.
let revision = 0;
let snapshot = `${revision}:${current}`;

function notify(): void {
  revision++;
  snapshot = `${revision}:${current}`;
  for (const l of listeners) l();
}

function getSnapshot(): string {
  return snapshot;
}

export function getLocale(): Locale {
  return current;
}

export function setLocale(loc: Locale): void {
  if (loc === current) return;
  current = loc;
  if (!isBuiltin(loc) && !overlays.has(loc)) {
    // Picked before its catalogue was fetched — load it now. The UI
    // renders English in the meantime and re-renders when it lands.
    void loadLocaleMessages(loc);
  }
  try {
    localStorage.setItem(STORAGE_KEY, loc);
  } catch {
    /* ignore persistence failure */
  }
  notify();
}

function subscribe(cb: () => void): () => void {
  listeners.add(cb);
  return () => listeners.delete(cb);
}

/** Subscribe a component to locale changes; returns the current locale. */
export function useLocale(): Locale {
  useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  return current;
}

/**
 * Hook form of {@link t}. Subscribes the calling component to locale changes
 * and returns the same `t` function, so components re-render on setLocale().
 */
export function useT(): typeof t {
  useLocale();
  return t;
}

interface Entry {
  ja: string;
  en: string;
}

// ── Extension-contributed locales ──

/** Fetched catalogues, keyed by tag. */
const overlays = new Map<string, Record<string, string>>();
/** Endonyms for the language picker, keyed by tag. */
const localeNames = new Map<string, string>();
// Serialises overlapping bootstrapLocales calls. ExtensionsSection
// calls it after every registry mutation, so two can easily be in
// flight at once; without this the slower one — carrying the older
// list — lands last and resurrects languages the operator just removed.
let listGeneration = 0;
// Generation of the list that is actually in localeNames. Only a
// successful bootstrap moves it, so a refresh that fails (offline, server
// error) neither discards a good response still in flight nor invalidates
// a catalogue fetch that has nothing left to re-request it.
let appliedGeneration = 0;

/** One language offered by an installed extension. */
export interface ExtensionLocale {
  tag: string;
  name: string;
}

/**
 * Every language the picker should offer: the two builtins first, then
 * extension-contributed tags in the order the server listed them.
 */
export function availableLocales(): { tag: Locale; name: string }[] {
  const out: { tag: Locale; name: string }[] = [
    { tag: "ja", name: "日本語" },
    { tag: "en", name: "English" },
  ];
  for (const [tag, name] of localeNames) out.push({ tag, name });
  return out;
}

/** Make a catalogue available under `tag` and re-render subscribers. */
export function registerLocale(
  tag: string,
  messages: Record<string, string>,
): void {
  overlays.set(tag, messages);
  if (tag === current) notify();
}

async function loadLocaleMessages(tag: string): Promise<void> {
  // A catalogue fetch outlives the list it was started from: by the time
  // it lands the operator may have removed the package. Re-check both the
  // generation and the current list before registering, or a slow response
  // resurrects a language bootstrapLocales just pruned.
  const generation = appliedGeneration;
  try {
    const res = await fetch(`/api/v1/locales/${encodeURIComponent(tag)}`, {
      headers: authHeaders(),
    });
    if (!res.ok) return;
    const messages = (await res.json()) as Record<string, string>;
    if (generation !== appliedGeneration || !localeNames.has(tag)) return;
    registerLocale(tag, messages);
  } catch {
    /* offline or the extension went away — English is the fallback */
  }
}

/**
 * Fetch the list of extension-contributed languages and, if one of them is
 * the active locale, its catalogue. Called once at startup; failure is
 * silent because the builtin languages work regardless.
 */
export async function bootstrapLocales(): Promise<void> {
  const generation = ++listGeneration;
  let list: ExtensionLocale[];
  try {
    const res = await fetch("/api/v1/locales", { headers: authHeaders() });
    if (!res.ok) return;
    list = (await res.json()) as ExtensionLocale[];
  } catch {
    return;
  }
  // Older than what is already applied — a newer call won the race. A
  // newer generation that failed is not in the way, because failure never
  // moves appliedGeneration.
  if (generation <= appliedGeneration) return;
  appliedGeneration = generation;
  localeNames.clear();
  for (const loc of list) localeNames.set(loc.tag, loc.name);
  // Drop catalogues whose package was disabled or uninstalled, so the
  // UI stops rendering a language the instance no longer offers instead
  // of keeping it alive until the next reload.
  for (const tag of overlays.keys()) {
    if (!localeNames.has(tag)) overlays.delete(tag);
  }
  // Notify regardless of whether the active locale changed: the picker
  // itself has to re-render to show the new entries.
  notify();
  if (!isBuiltin(current) && localeNames.has(current)) {
    await loadLocaleMessages(current);
  }
}

const messages = {
  // ── Shared ──
  "common.cancel": { ja: "キャンセル", en: "Cancel" },
  "common.close": { ja: "閉じる", en: "Close" },
  "common.back": { ja: "戻る", en: "Back" },
  "common.dismiss": { ja: "閉じる", en: "Dismiss" },
  "common.settings": { ja: "設定", en: "Settings" },
  "common.saved": { ja: "保存した", en: "Saved" },
  "common.removeName": { ja: "{name} を削除", en: "Remove {name}" },

  // ── Stale-frontend reload prompt ──
  "reload.available": {
    ja: "新しいバージョンがあります。リロードしてください",
    en: "A new version is available. Reload.",
  },
  "reload.action": { ja: "リロード", en: "Reload" },
  "reload.chunkFailed": {
    ja: "このページを読み込めませんでした（ネットワークエラー、またはビルドが古い可能性があります）",
    en: "Failed to load this page (network error or outdated build).",
  },

  // ── Daemon self-update prompt ──
  "update.available": {
    ja: "kojo {latest} が利用可能です",
    en: "kojo {latest} is available",
  },
  "update.action": { ja: "更新", en: "Update" },
  "update.updating": {
    ja: "更新中… アプリが再接続します",
    en: "Updating… the app will reconnect",
  },
  "update.unsupported": {
    ja: "端末で kojo update を実行して更新してください",
    en: "Run kojo update in a terminal to update",
  },
  "update.notes": { ja: "リリースノート", en: "Release notes" },

  // ── Composer (shared by AgentChat + GroupDMChat) ──
  "composer.olderMessages": { ja: "過去のメッセージ", en: "older messages" },
  "composer.attachFiles": { ja: "ファイルを添付", en: "Attach files" },
  "composer.uploading": { ja: "アップロード中…", en: "Uploading…" },
  "composer.dropToAttach": { ja: "ドロップしてファイルを添付", en: "Drop files to attach" },
  "composer.attachUnavailable": {
    ja: "いまはファイルを添付できません",
    en: "Files can't be attached right now",
  },
  "composer.foldersNotSupported": {
    ja: "フォルダは添付できません: {names}",
    en: "Folders can't be attached: {names}",
  },
  "composer.voiceInput": { ja: "音声入力", en: "Voice input" },
  "composer.stopVoice": { ja: "音声入力を停止", en: "Stop voice input" },
  "composer.send": { ja: "送信", en: "Send" },
  "composer.stop": { ja: "停止", en: "Stop" },
  "goal.title": { ja: "Goal モード (Codex native)", en: "Goal mode (Codex native)" },
  "goal.statusUnavailable": { ja: "Goal の状態を取得できません", en: "Goal status unavailable" },
  "goal.status": { ja: "状態", en: "Status" },
  "goal.pause": { ja: "一時停止", en: "Pause" },
  "goal.resume": { ja: "再開", en: "Resume" },
  "goal.clear": { ja: "クリア", en: "Clear" },
  "goal.budget": { ja: "トークン予算 (任意)", en: "Token budget (optional)" },
  "goal.armed": { ja: "Goal モード有効", en: "Goal mode on" },
  "goal.off": { ja: "Goal モード無効", en: "Goal mode off" },
  "goal.state.active": { ja: "実行中", en: "active" },
  "goal.state.paused": { ja: "一時停止中", en: "paused" },
  "goal.state.blocked": { ja: "ブロック中", en: "blocked" },
  "goal.state.usageLimited": { ja: "利用上限", en: "usage limited" },
  "goal.state.budgetLimited": { ja: "予算上限", en: "budget limited" },
  "goal.state.complete": { ja: "完了", en: "complete" },
  "goal.usage": { ja: "{tokens} tokens · {seconds}秒", en: "{tokens} tokens · {seconds}s" },
  "goal.hint": { ja: "Goal が止まるまで続行します。native のトークン予算は超過することがあります。!goal budget N で予算を設定できます。", en: "Continues until the goal stops. Native token budgets may be exceeded. Set a budget with !goal budget N." },

  // ── Dashboard ──
  "dash.fleetSummary": {
    ja: "{running} 稼働中 · {agents} エージェント · {sessions} セッション",
    en: "{running} running · {agents} agents · {sessions} sessions",
  },
  "dash.fleetDms": { ja: " · {count} DM", en: " · {count} DMs" },
  "dash.enableNotifPrompt": {
    ja: "セッション完了時に通知を受け取る?",
    en: "Enable notifications when sessions finish?",
  },
  "dash.enable": { ja: "有効化", en: "Enable" },
  "dash.agents": { ja: "エージェント", en: "Agents" },
  "dash.effortDefault": { ja: "既定", en: "default" },
  "dash.configuredEffort": { ja: "設定 Effort: {level}", en: "Configured effort: {level}" },
  "dash.noAgents": { ja: "エージェントがまだない", en: "No agents yet" },
  "dash.threads": { ja: "スレッド", en: "Threads" },
  "dash.groupDms": { ja: "グループ DM", en: "Group DMs" },
  "dash.noGroupDms": { ja: "グループ DM がない", en: "No group DMs" },
  "dash.sessions": { ja: "セッション", en: "Sessions" },
  "dash.noSessions": { ja: "セッションがない", en: "No sessions" },
  "dash.cronPaused": { ja: "cron 停止中", en: "cron paused" },
  "dash.cronRunning": { ja: "cron 稼働中", en: "cron running" },
  "dash.mentionsYou": { ja: "あなた宛てのメンション", en: "Mentions you" },
  "dash.unread": { ja: "{count} 未読", en: "{count} unread" },
  "dash.collapse": { ja: "折りたたむ", en: "Collapse" },
  "dash.expand": { ja: "展開", en: "Expand" },
  "dash.processing": { ja: "処理中", en: "Processing" },
  "dash.awaitingAnswer": { ja: "回答待ち", en: "Awaiting answer" },
  "dash.attention": { ja: "呼び出し", en: "Wants you" },
  "dash.turnError": { ja: "エラー", en: "Error" },
  "dash.transferring": { ja: "転移中 @ {peer}", en: "Transferring @ {peer}" },
  "dash.transferringPreview": {
    ja: "転移中 @ {peer} — 最新発言はこの端末では未反映",
    en: "Transferring @ {peer} — latest reply not reflected on this device",
  },
  "dash.noMessagesYet": { ja: "メッセージがまだない", en: "No messages yet" },
  "dash.youPrefix": { ja: "あなた: ", en: "You: " },
  "dash.forceReclaim": { ja: "強制復帰", en: "Force-reclaim" },
  "dash.forceReclaimTitle": {
    ja: "強制復帰: agent_locks をこの端末に書き戻してランタイムを再起動する。端末切替でエージェントが到達不能なピアに取り残された時に使う。",
    en: "Force-reclaim: rewrite agent_locks back to this host and restart the runtime. Use when device-switch left the agent stuck on an unreachable peer.",
  },
  "dash.forceReclaimConfirm": {
    ja: '"{name}" をこの端末に強制復帰する?\n現在の holder ({holder}) との通信を放棄し、この端末でランタイムを再起動する。',
    en: 'Force-reclaim "{name}" to this host?\nAbandon communication with the current holder ({holder}) and restart the runtime on this device.',
  },
  "dash.forceReclaimFailed": {
    ja: "強制復帰に失敗: {err}",
    en: "Force-reclaim failed: {err}",
  },
  "dash.newThread": { ja: "新規スレッド", en: "New thread" },
  "dash.newThreadWith": {
    ja: "{name} との新規スレッド",
    en: "New thread with {name}",
  },
  "dash.collapseThreads": {
    ja: "{name} のスレッドを折りたたむ ({count})",
    en: "Collapse threads for {name} ({count})",
  },
  "dash.expandThreads": {
    ja: "{name} のスレッドを展開 ({count})",
    en: "Expand threads for {name} ({count})",
  },
  "dash.plusGroup": { ja: "+ グループ", en: "+ Group" },
  "dash.newSession": { ja: "新規セッション", en: "New session" },
  "dash.remove": { ja: "削除", en: "Remove" },
  "dash.exit": { ja: "exit {code}", en: "exit {code}" },
  "dash.exitParen": { ja: "(exit {code})", en: "(exit {code})" },
  "dash.more": { ja: "他 {count} 件", en: "+{count} more" },
  "dash.hide": { ja: "隠す", en: "Hide" },
  "dash.newGroupDm": { ja: "新規グループ DM", en: "New group DM" },
  "dash.name": { ja: "名前", en: "Name" },
  "dash.notifyMembers": { ja: "メンバーに通知", en: "Notify members" },
  "dash.members": { ja: "メンバー", en: "Members" },
  "dash.selected": { ja: "{count} 人選択", en: "{count} selected" },
  "dash.selectMin2": {
    ja: "メンバーを2人以上選んで",
    en: "Select at least 2 members",
  },
  "dash.createGroupFailed": {
    ja: "グループ作成に失敗",
    en: "Failed to create group",
  },
  "dash.creating": { ja: "作成中...", en: "Creating..." },
  "dash.create": { ja: "作成", en: "Create" },

  // ── AgentChat ──
  "chat.errorPrefix": { ja: "⚠️ エラー: {msg}", en: "⚠️ Error: {msg}" },
  "chat.errorGeneric": { ja: "エラーが発生した", en: "An error occurred" },
  "chat.hostOffline": {
    ja: "ホストがオフライン @ {peer}",
    en: "host offline @ {peer}",
  },
  "chat.typing": { ja: "出力中…", en: "typing…" },
  "chat.online": { ja: "オンライン", en: "online" },
  "chat.connecting": { ja: "接続中…", en: "connecting…" },
  "chat.autoTtsOn": { ja: "自動読み上げ: ON", en: "Auto TTS: ON" },
  "chat.autoTtsOff": { ja: "自動読み上げ: OFF", en: "Auto TTS: OFF" },
  "chat.credentials": { ja: "認証情報", en: "Credentials" },
  "chat.todos": { ja: "ToDo", en: "Todos" },
  "chat.dataFolder": { ja: "データフォルダ", en: "Data folder" },
  "chat.settings": { ja: "設定", en: "Settings" },

  // ── AgentTodos ──
  "todos.title": { ja: "ToDoリスト", en: "Todo list" },
  "todos.openCount": { ja: "件", en: "open" },
  "todos.addPlaceholder": { ja: "ToDoを追加…", en: "Add a todo…" },
  "todos.add": { ja: "追加", en: "Add" },
  "todos.empty": { ja: "ToDoはまだない", en: "No todos yet" },
  "todos.emptyHint": {
    ja: "上の入力欄から追加できる。エージェント自身もToDo APIで追加する",
    en: "Add one above — the agent can also add todos via its API",
  },
  "todos.doneSection": { ja: "完了 {count}", en: "Done {count}" },
  "todos.clearDone": { ja: "完了を全削除", en: "Delete all done" },
  "todos.clearDoneConfirm": {
    ja: "完了済みのToDo {count} 件をすべて削除する？",
    en: "Delete all {count} done todos?",
  },
  "todos.markDone": { ja: "完了にする", en: "Mark done" },
  "todos.reopen": { ja: "未完了に戻す", en: "Reopen" },
  "todos.delete": { ja: "削除", en: "Delete" },
  "todos.editTitle": { ja: "タイトルを編集", en: "Edit title" },
  "todos.conflict": {
    ja: "別の場所で先に更新されていた。最新の状態を読み込み直した",
    en: "Changed elsewhere first — reloaded the latest state",
  },
  "chat.emptyPrompt": {
    ja: "メッセージを送って会話を始めて",
    en: "Send a message to start chatting",
  },
  "chat.holderOfflineBannerPre": { ja: "ホスト端末 ", en: "Host device " },
  "chat.holderOfflineBannerPost": {
    ja: " がオフライン。送信したメッセージは復帰時に配送する。",
    en: " is offline. Messages you send will be delivered when it reconnects.",
  },
  "chat.queuedNotice": {
    ja: "キュー登録済み — 端末 {peer} の復帰時に配送する。",
    en: "Queued — will deliver when device {peer} reconnects.",
  },
  "chat.attachmentsCantQueue": {
    ja: "添付はキューに登録できない — 外すか、端末の復帰を待って。",
    en: "Attachments can't be queued — remove them or wait for the device to reconnect.",
  },
  "chat.queueFull": {
    ja: "このエージェントのキューが満杯 (最大100件) — キューを1件取り消すか、端末の復帰を待って。",
    en: "Queue is full for this agent (100 messages max) — cancel a queued message or wait for the device to reconnect.",
  },
  "chat.sttKeyMissing": {
    ja: "音声入力の API キーが未設定。設定画面で登録して。",
    en: "No API key for voice input. Register one in Settings.",
  },
  "chat.holderPeerOffline": {
    ja: "ホストピアがオフライン",
    en: "Holder peer offline",
  },
  "chat.steerPlaceholder": {
    ja: "実行中のターンに割り込む… ({key} で送信)",
    en: "Steer the running turn… ({key} to send)",
  },
  "chat.messagePlaceholder": {
    ja: "メッセージ… ({key} で送信)",
    en: "Message… ({key} to send)",
  },
  "chat.listening": { ja: "聞き取り中…", en: "Listening…" },
  "chat.steerTitle": {
    ja: "実行中のターンに割り込む",
    en: "Steer the running turn",
  },
  "chat.steerDeliveryUncertain": {
    ja: "割り込みは届いた可能性があります。重複を避けるため再送しません。",
    en: "The steer may have arrived. It was not retried to avoid a duplicate.",
  },
  "chat.sendQueuedTitle": {
    ja: "ホストピアがオフライン — メッセージはキューに登録され @ {peer} の復帰時に配送する",
    en: "Holder peer is offline — message will be queued and delivered when @ {peer} reconnects",
  },
  "chat.restartConfirmTitle": {
    ja: "サーバーは再起動待ちです",
    en: "Server restart pending",
  },
  "chat.restartConfirmBody": {
    ja: "実行中の処理が終わるのを待って再起動しようとしています。このまま送信すると、このターンが完了するまで再起動が後ろ倒しになります。送信しますか？",
    en: "The server is waiting for active turns to finish before restarting. Sending now will delay the restart until this turn finishes. Send anyway?",
  },
  "chat.restartConfirmSend": {
    ja: "このまま送信",
    en: "Send anyway",
  },

  // ── GlobalSettings ──
  "gs.language": { ja: "言語", en: "Language" },
  "gs.languageHelp": {
    ja: "この端末の表示言語。ブラウザに保存される。",
    en: "Display language for this device. Saved in your browser.",
  },

  // ── AgentSettings: sections ──
  "settings.sec.identity": { ja: "アイデンティティ", en: "Identity" },
  "settings.sec.injections": {
    ja: "コンテキスト注入",
    en: "Context Injections",
  },
  "settings.sec.model": { ja: "モデルとツール", en: "Model & Tools" },
  "settings.sec.schedule": { ja: "スケジュール", en: "Schedule" },
  "settings.sec.voice": { ja: "音声", en: "Voice" },
  "settings.sec.integrations": { ja: "連携", en: "Integrations" },
  "settings.sec.memory": { ja: "メモリ", en: "Memory" },
  "settings.sec.danger": { ja: "危険", en: "Danger" },

  // ── AgentSettings: injection checklist ──
  "settings.inj.user_context.label": {
    ja: "ユーザーコンテキスト",
    en: "User Context",
  },
  "settings.inj.user_context.desc": {
    ja: "ユーザープロフィール (user.md)",
    en: "User profile (user.md)",
  },
  "settings.inj.memory_md.label": { ja: "MEMORY.md", en: "MEMORY.md" },
  "settings.inj.memory_md.desc": {
    ja: "システムプロンプトに MEMORY.md の内容",
    en: "MEMORY.md contents in system prompt",
  },
  "settings.inj.credentials.label": { ja: "認証情報", en: "Credentials" },
  "settings.inj.credentials.desc": {
    ja: "認証情報の使い方ガイド",
    en: "Credentials usage guide",
  },
  "settings.inj.groupdm.label": { ja: "グループ DM", en: "Group DM" },
  "settings.inj.groupdm.desc": {
    ja: "グループ DM 機能",
    en: "Group DM capability",
  },
  "settings.inj.todo_api.label": { ja: "Todo", en: "Todos" },
  "settings.inj.todo_api.desc": {
    ja: "永続 Todo (ガイド + 毎ターンのリスト)",
    en: "Persistent todos (guide + per-turn list)",
  },
  "settings.inj.attachments.label": { ja: "添付", en: "Attachments" },
  "settings.inj.attachments.desc": {
    ja: "ファイル添付のステージング",
    en: "File attachment staging",
  },
  "settings.inj.status.label": { ja: "ステータス", en: "Status" },
  "settings.inj.status.desc": {
    ja: "エージェントのステータスブロック",
    en: "Agent status block",
  },
  "settings.inj.memory_search.label": { ja: "メモリ検索", en: "Memory Search" },
  "settings.inj.memory_search.desc": {
    ja: "メモリ検索結果 (毎ターン)",
    en: "Memory search results (per turn)",
  },
  "settings.inj.unsupportedByTool": {
    ja: "custom-bare では注入されない (ツールを使う手順なので届いても実行できない)",
    en: "Not injected for custom-bare: the section is a tool recipe a single stateless completion cannot act on",
  },
  "settings.inj.recent_conversation.label": {
    ja: "直近の会話",
    en: "Recent Conversation",
  },
  "settings.inj.recent_conversation.desc": {
    ja: "セッション再開時の直近会話フォールバック。custom-bare では毎ターンの会話履歴そのもの",
    en: "Recent conversation fallback on session resume; for custom-bare, the per-turn conversation history itself",
  },
  "settings.inj.persona_anchor.label": {
    ja: "口調アンカー",
    en: "Persona Anchor",
  },
  "settings.inj.persona_anchor.desc": {
    ja: "毎ターンの文脈末尾に注入される人格アンカー (anchor.md)",
    en: "Persona anchor appended to the per-turn context tail (anchor.md)",
  },
  "settings.inj.call_user.label": {
    ja: "ユーザー呼び出し",
    en: "Call the User",
  },
  "settings.inj.call_user.desc": {
    ja: "待機せずに操作者を呼ぶ API の手順 (一覧を強調表示)",
    en: "How to page the operator without waiting (highlights the row)",
  },

  // ── AgentSettings: card titles / descriptions ──
  "settings.card.identity.desc": {
    ja: "名前・人格・他者からの見え方。",
    en: "Name, persona, and how this agent appears to others.",
  },
  "settings.card.injections.desc": {
    ja: "このエージェントのシステムプロンプト / 毎ターンの文脈に注入する項目を選ぶ。外すとコンテキスト予算を少し節約できるが、その機能は失われる。",
    en: "Pick which pieces of context get injected into this agent's system prompt / per-turn context. Unchecking one saves a little context budget at the cost of that capability.",
  },
  "settings.card.model.desc": {
    ja: "バックエンド・モデル・権限。",
    en: "Backend, model, and capability permissions.",
  },
  "settings.card.schedule.desc": {
    ja: "このエージェントが自走するタイミングと、静かにするタイミング。",
    en: "When this agent runs on its own, and when it stays quiet.",
  },
  "settings.card.voice.desc": {
    ja: "Gemini か xAI Grok の TTS で返信を読み上げる。メッセージごとの手動再生。自動再生はチャットヘッダーで切り替え。",
    en: "Read assistant replies out loud via Gemini or xAI Grok TTS. Manual playback per message; auto playback toggled in the chat header.",
  },
  "settings.card.memory.desc": {
    ja: "CLIセッションを仕切り直す。メモリファイルやチャット履歴は保持される。履歴の削除は危険ゾーンで。",
    en: "Start a fresh CLI session. Memory files and chat history are kept. Destructive cleanup lives in the Danger Zone.",
  },
  "settings.card.danger": { ja: "危険ゾーン", en: "Danger Zone" },

  // ── AgentSettings: Identity fields ──
  "settings.changeAvatar": { ja: "アバターを変更", en: "Change Avatar" },
  "settings.generate": { ja: "生成", en: "Generate" },
  "settings.generating": { ja: "生成中...", en: "Generating..." },
  "settings.avatarGenerationFailed": {
    ja: "AIアバター生成に失敗したため、現在のアバターを維持した。",
    en: "AI avatar generation failed; the current avatar was kept.",
  },
  "settings.avatarKeptWarning": {
    ja: "AI画像生成に失敗したため現在のアバターを維持: {error}",
    en: "The current avatar was kept because AI image generation failed: {error}",
  },
  "settings.generateMore": { ja: "その他の生成方法", en: "More generation options" },
  "settings.spriteTitle": { ja: "ドット絵で生成 (モンスター風)", en: "Pixel-art sprite (monster style)" },
  "settings.spriteClose": { ja: "閉じる (未採用のプレビューは破棄)", en: "Close (discards an unadopted preview)" },
  "settings.spriteMotifLabel": { ja: "モチーフ (任意)", en: "Motif (optional)" },
  "settings.spriteMotifPlaceholder": {
    ja: "空ならペルソナから決める (例: 結晶格子の中のフォノン)",
    en: "Blank = derive from the persona (e.g. a phonon in a crystal lattice)",
  },
  "settings.spriteMotifHelp": {
    ja: "保存済みの persona.md から生き物・物体のモチーフを決め、白背景の粗いドット絵を描く。決まったモチーフはここに入り、描き直しでも同じモチーフを使う。変えたいときは書き換えるか空にする。",
    en: "Derives a creature/object motif from the saved persona.md and draws a coarse pixel sprite on white. The chosen motif fills this field and is reused on redraw; edit or clear it to change.",
  },
  "settings.spriteGenerate": { ja: "ドット絵で生成", en: "Draw sprite" },
  "settings.spriteRegenerate": { ja: "描き直す", en: "Redraw" },
  "settings.spriteGenerating": { ja: "生成中… (数分かかることがある)", en: "Drawing… (may take a few minutes)" },
  "settings.spriteApply": { ja: "これを採用", en: "Use this" },
  "settings.spriteApplying": { ja: "保存中...", en: "Saving..." },
  "settings.spriteDiscard": { ja: "破棄", en: "Discard" },
  "settings.spritePreviewAlt": { ja: "ドット絵のプレビュー", en: "Sprite preview" },
  "settings.spriteNoPreview": { ja: "プレビューが返ってこなかった", en: "No preview was returned" },
  "settings.spriteRemote": {
    ja: "別のデバイスにいるエージェントには使えない",
    en: "Not available while the agent is on another device",
  },
  "settings.name": { ja: "名前", en: "Name" },
  "settings.personaPromptPlaceholder": {
    ja: "例: もっと毒舌にして",
    en: "e.g. make it snarkier",
  },
  "settings.templateNotSaved": {
    ja: "テンプレート — 未保存。",
    en: "Template — not yet saved.",
  },
  "settings.userContextLabel": {
    ja: "ユーザーコンテキスト",
    en: "User Context",
  },
  "settings.userContextHelp": {
    ja: "このエージェントが関わる人についてのメモ — 名前・タイムゾーン・コミュニケーションの好みなど。データとしてシステムプロンプトに注入される (1500文字超は前後を残して省略)。",
    en: "Notes about the people this agent works with — name, timezone, communication preferences, etc. Injected into the system prompt as data (head/tail truncated above 1500 chars).",
  },
  "settings.statusLabel": { ja: "ステータス", en: "Status" },
  "settings.statusHelp": {
    ja: "エージェントが自分で管理する状態 (気分・エネルギー・眠気…)。システムプロンプトに注入される。エージェントが状態の変化に合わせて自分で更新する。ここでの編集は上書きになる。",
    en: "The agent's self-maintained state (mood, energy, sleepiness, ...) injected into its system prompt. The agent updates this on its own as its state drifts; edits here override it.",
  },
  "settings.anchorLabel": { ja: "口調アンカー", en: "Persona Anchor" },
  "settings.anchorHelp": {
    ja: "毎ターンの文脈末尾に注入される2〜3行の人格要約 (一人称・口調・態度)。空なら何も注入されない。長文はトークン税になるので短く。",
    en: "A 2-3 line persona summary (first person, tone, attitude) appended to the per-turn context tail. Nothing is injected when empty. Keep it short — long text costs tokens.",
  },
  "settings.responseLanguage": { ja: "応答言語", en: "Response Language" },
  "settings.responseLanguageHelp": {
    ja: "このエージェントが返答や作業報告に使う言語。「日本語」「English」「関西弁の日本語」など自由に書ける。空欄なら自動（ユーザーが書いた言語に合わせる）。",
    en: "The language this agent uses for replies and work reports. Free text, e.g. \"日本語\", \"English\", \"関西弁の日本語\". Leave empty for auto (match the language the user writes in).",
  },
  "settings.responseLanguagePlaceholder": { ja: "空欄で自動（例: 日本語）", en: "Empty = auto (e.g. English)" },
  "settings.publicProfile": { ja: "公開プロフィール", en: "Public Profile" },
  "settings.override": { ja: "上書き", en: "Override" },
  "settings.publicProfileHelpOverride": {
    ja: "手動の上書き — 人格を変えても置き換わらない。",
    en: "Manual override — won't be replaced when persona changes.",
  },
  "settings.publicProfileHelpAuto": {
    ja: "人格から自動生成。ディレクトリ経由で他のエージェントから見える。",
    en: "Auto-generated from persona. Visible to other agents via directory.",
  },
  "settings.publicProfilePlaceholderOverride": {
    ja: "カスタム公開プロフィールを入力",
    en: "Enter custom public profile",
  },
  "settings.publicProfilePlaceholderAuto": {
    ja: "人格から自動生成",
    en: "Auto-generated from persona",
  },

  // ── AgentSettings: Model & Tools ──
  "settings.maxOutputTokens": { ja: "最大出力トークン", en: "Max output tokens" },
  "field.toolGeminiCliHelp": {
    ja: "gemini-agy は Antigravity CLI (agy、gemini-cli の後継) を動かす。agy のインストールと、このホストのターミナルで一度 `agy` を起動して Google アカウントでサインインしておくことが必要。",
    en: "gemini-agy runs the Antigravity CLI (agy, the successor of gemini-cli). Requires agy to be installed and signed in with a Google account (run `agy` once in a terminal on this host).",
  },
  "field.toolCustomOpenCodeHelp": {
    ja: "OpenCode を許可リストの OpenAI互換プロバイダで実行。モデルIDとAPIキーはエージェントごとに設定",
    en: "Run OpenCode against an allowed OpenAI-compatible provider. Model id and API key are set per agent",
  },
  "field.toolGeminiHelp": {
    ja: "gemini-api は Gemini モデルを OpenCode (opencode CLI) 経由で動かす。opencode のインストールと Global Settings の Gemini API キーが必要。",
    en: "gemini-api runs Gemini models through OpenCode (the opencode CLI). Requires opencode to be installed and a Gemini API key in Global Settings.",
  },
  "settings.maxOutputTokensDesc": {
    ja: "1 ターンの応答で生成できるトークン数の上限 (思考トークンを含む)。空欄で既定値 65536。",
    en: "Upper bound on tokens generated per response (thinking included). Leave empty for the default (65536).",
  },
  "settings.codexApps": { ja: "Codex apps（ChatGPT コネクタ）", en: "Codex apps (ChatGPT connectors)" },
  "settings.codexAppsDesc": {
    ja: "ChatGPT アカウントで連携したコネクタ（GitHub / Slack / Gmail / Drive など）を Codex のツールとして読み込む。カスタムエンドポイントでは全ツール定義が毎リクエストに載りコンテキストを大量に消費するため、既定は codex で ON、custom-codex で OFF。",
    en: "Load the connectors linked to your ChatGPT account (GitHub, Slack, Gmail, Drive, ...) as Codex tools. With a custom endpoint every tool definition is inlined into each request and eats the context window, so the default is on for codex and off for custom-codex.",
  },
  "settings.customBaseUrl": { ja: "カスタム Base URL", en: "Custom Base URL" },
  "settings.customOpenCodeApiKeyHelp": {
    ja: "選択したプロバイダのAPIキー。エージェントごとに暗号化保存され、OpenCode にのみ渡される",
    en: "API key for the selected provider. Stored encrypted per agent and passed only to OpenCode",
  },
  "settings.customOpenCodeProvider": { ja: "プロバイダ", en: "Provider" },
  "settings.customOpenCodeProviderHelp": {
    ja: "OpenAI互換プロバイダを許可リストから選択（任意URLは指定不可）",
    en: "Pick an OpenAI-compatible provider from the allowed list (arbitrary URLs are not accepted)",
  },
  "settings.customOpenCodePort": { ja: "ポート", en: "Port" },
  "settings.customOpenCodePortHelp": {
    ja: "ローカルサーバーのポート (1-65535)。ホストは 127.0.0.1 固定",
    en: "Port of the local server (1-65535). The host is fixed to 127.0.0.1",
  },
  "settings.customOpenCodeKeyOptional": {
    ja: "ローカルサーバーのため APIキーは省略可",
    en: "Local server: the API key is optional",
  },
  "settings.customBaseUrlHelp": {
    ja: "Anthropic/OpenAI互換API。localhostまたはTailscaleホストを指定",
    en: "Anthropic/OpenAI-compatible API on localhost or a Tailscale host",
  },
  "settings.customApiKey": { ja: "カスタムAPIキー", en: "Custom API key" },
  "settings.customApiKeyHelp": {
    ja: "モデル取得時にこのURLへ送信し、設定保存時にエージェントごとに暗号化保存する",
    en: "Sent to this URL for model discovery and stored encrypted per agent when settings are saved",
  },
  "settings.customApiKeyConfigured": {
    ja: "設定済み（空欄なら維持）",
    en: "Configured (leave blank to keep)",
  },
  "settings.customApiKeyRemove": { ja: "キーを削除", en: "Remove key" },
  "settings.customModelPrerequisites": {
    ja: "Base URLとAPIキーを入力してください（認証不要なら「APIキーなし」）",
    en: "Enter the Base URL and API key (or choose no API key for an unauthenticated API)",
  },
  "settings.customModelURLPrerequisite": {
    ja: "Base URLを入力するとモデル一覧を取得します",
    en: "Enter the Base URL to load available models",
  },
  "settings.customModelLoading": {
    ja: "モデル一覧を取得中…",
    en: "Loading available models…",
  },
  "settings.customModelError": {
    ja: "モデル一覧を取得できませんでした。モデル名は手動入力できます: {error}",
    en: "Could not load the model list. You can enter a model name manually: {error}",
  },
  "settings.customModelNoModels": {
    ja: "モデル一覧を取得できませんでした。APIがモデルを返していません。モデル名は手動入力できます",
    en: "Could not load the model list because the API returned no models. You can enter a model name manually",
  },
  "settings.customNoAuth": {
    ja: "APIキーなしで接続（認証不要のAPI）",
    en: "Connect without an API key (unauthenticated API)",
  },
  "settings.customApiKeyRemoveConfirm": {
    ja: "カスタムAPIキーを削除しますか？",
    en: "Remove the custom API key?",
  },
  "settings.allowedTools": { ja: "許可ツール", en: "Allowed Tools" },
  "settings.allEmpty": { ja: "(空 = すべて)", en: "(empty = all)" },
  "settings.allowProtectedPaths": {
    ja: "保護パスの編集を許可",
    en: "Allow Edits in Protected Paths",
  },
  "settings.bypassGuard": {
    ja: "(claude-code ガードを回避)",
    en: "(bypass claude-code guard)",
  },
  "settings.allowProtectedPathsHelp": {
    ja: "最近の claude-code は bypassPermissions でも .claude / .git / .husky への Edit/Write で確認を求める。抑制するにはチェック。",
    en: "Recent claude-code versions prompt on Edit/Write to .claude, .git, .husky even with bypassPermissions. Check to suppress.",
  },
  "settings.thinking": { ja: "思考", en: "Thinking" },
  "settings.thinkingAuto": {
    ja: "auto (サーバー既定)",
    en: "auto (server default)",
  },
  "settings.privileged": { ja: "特権エージェント", en: "Privileged Agent" },
  "settings.privilegedDesc": {
    ja: "このエージェントに API 経由で他のエージェントの削除 / リセット / アーカイブを許可する。他エージェントのフォークや完全な記録の読み取りはできない。",
    en: "Allow this agent to delete / reset / archive other agents via the API. Cannot fork or read other agents' full record.",
  },

  "settings.ownerDeputy": {
    ja: "オーナー代理 (特権より強い)",
    en: "Owner Deputy (stronger than Privileged)",
  },
  "settings.ownerDeputyDesc": {
    ja: "このエージェントをオーナーの代理にする。エージェントの作成 / フォーク / 設定変更 / persona・MEMORY.md の編集 / チャットへの発言、セッション・Git・ファイル・TTS・ピア管理・再起動など、オーナーとほぼ同じ API を使える。特権とオーナー代理の付与・解除だけはオーナー専用。",
    en: "Make this agent your deputy. It can use almost the whole Owner API: create, fork and reconfigure agents, edit their persona / MEMORY.md, post into their chat, and use sessions, Git, files, TTS, peer management and restart. Only granting or revoking Privileged / Owner Deputy stays Owner-only.",
  },

  // ── AgentSettings: Schedule ──
  "settings.notifyDuringSilent": {
    ja: "静音時間中も DM を受信",
    en: "Receive DM During Silent Hours",
  },
  "settings.notifyDuringSilentDesc": {
    ja: "有効時は静音時間中でもグループ DM 通知を配送する。無効時は通知を抑制する (メッセージ自体は残る)。",
    en: "When enabled, group DM notifications are delivered even during silent hours. When disabled, notifications are suppressed (messages remain in the transcript).",
  },

  // ── AgentSettings: Voice ──
  "settings.provider": { ja: "プロバイダ", en: "Provider" },
  "settings.providerHelp": {
    ja: "Gemini は自由記述のスタイルプロンプトを使う。Grok にスタイルプロンプトはなく、話し方は音声と返信中のインライン音声タグ ([pause]、[laugh]、<whisper>…</whisper>) で制御する。",
    en: "Gemini uses a free-form style prompt; Grok has no style prompt — control delivery with the voice and inline speech tags ([pause], [laugh], <whisper>…</whisper>) embedded in replies.",
  },
  "settings.model": { ja: "モデル", en: "Model" },
  "settings.default": { ja: "既定", en: "Default" },
  "settings.voice": { ja: "音声", en: "Voice" },
  "settings.playing": { ja: "▶ 再生中...", en: "▶ Playing..." },
  "settings.preview": { ja: "▶ プレビュー", en: "▶ Preview" },
  "settings.playbackError": { ja: "再生エラー", en: "Playback error" },
  "settings.voiceHelpPre": { ja: "", en: "Use " },
  "settings.voiceHelpLink": { ja: "プレビュー", en: "Preview" },
  "settings.voiceHelpPost": { ja: " で試聴。", en: " to listen." },
  "settings.browseVoices": {
    ja: "{count} 個の音声を一覧",
    en: "Browse all {count} voices",
  },
  "settings.grokNoStyle": {
    ja: "Grok にスタイルプロンプトはない。話し方は音声と返信テキスト中のインライン音声タグで決まる — 例: ",
    en: "Grok has no style prompt. Delivery is set by the voice and by inline speech tags in the reply text — e.g. ",
  },
  "settings.stylePrompt": { ja: "スタイルプロンプト", en: "Style Prompt" },
  "settings.stylePromptHelpText": {
    ja: "読み上げ全体の話し方を自由記述で指定する。空欄ならスタイル指定なし。笑い・ため息・間などは本文中に <laugh>、<sigh>、<short pause> のような英語タグで書く。",
    en: "Free-form delivery instruction for the whole line. Leave empty for no style. Put laughs, sighs and pauses in the text itself as English tags such as <laugh>, <sigh>, <short pause>.",
  },
  "settings.stylePromptReference": { ja: "参考: ", en: "Reference: " },
  "settings.stylePromptGuide": {
    ja: "Gemini TTS プロンプトガイド",
    en: "Gemini TTS prompt guide",
  },
  "settings.stylePromptPlaceholder": {
    ja: "空欄ならスタイル指定なし (声そのままで読む)。例: 落ち着いた日本語で、淡々と短く読み上げて。",
    en: "Leave empty for no style (the voice reads as is). e.g. Read in calm Japanese, plainly and briefly.",
  },
  "settings.customVoiceId": { ja: "カスタム voice ID", en: "Custom voice ID" },
  "settings.customVoiceIdHelp": {
    ja: "上のリストに無い voice を使うときに入れる。Extended Voice Library の id (例: ja-jp-assistant-3)、Voice Design / Replication で作った voice_... や voicekey_...。入れるとリストより優先。",
    en: "For a voice not in the list above: an Extended Voice Library id (e.g. ja-jp-assistant-3) or a Voice Design / Replication voice (voice_..., voicekey_...). Overrides the list.",
  },
  "settings.customVoiceOption": { ja: "カスタム", en: "custom" },
  "settings.previewText": { ja: "試聴テキスト", en: "Preview text" },
  "settings.previewTextPlaceholder": {
    ja: "空欄なら既定文で試聴: テスト。これは音声サンプルです。設定で選んだ声でしゃべってる。",
    en: "Leave empty for default sample text (max 800 chars)",
  },
  "settings.previewTextHelp": {
    ja: "上のプレビュー・カスタム voice ID 試聴・Voice Design 後の自動試聴で読み上げるセリフ（未入力時は既定の日本語サンプル文）。",
    en: "Line read by Preview, custom voice ID audition, and post-design preview (uses the default Japanese sample when empty).",
  },
  "settings.voiceStudio.summary": {
    ja: "Voice Design・カスタムボイス・拡張ライブラリ",
    en: "Voice Design, Custom Voices & Extended Library",
  },
  "settings.voiceStudio.tabDesign": { ja: "Voice Design 生成", en: "Voice Design" },
  "settings.voiceStudio.tabCustom": { ja: "作成済みカスタム", en: "Custom Voices" },
  "settings.voiceStudio.tabLibrary": { ja: "拡張ライブラリ検索", en: "Extended Library" },
  "settings.voiceStudio.displayName": { ja: "表示名", en: "Display name" },
  "settings.voiceStudio.displayNamePlaceholder": {
    ja: "例: クールな女性 v1",
    en: "e.g. Cool narrator v1",
  },
  "settings.voiceStudio.gender": { ja: "性別", en: "Gender" },
  "settings.voiceStudio.genderAny": { ja: "指定なし", en: "Any" },
  "settings.voiceStudio.genderFemale": { ja: "女性 (female)", en: "Female" },
  "settings.voiceStudio.genderMale": { ja: "男性 (male)", en: "Male" },
  "settings.voiceStudio.genderNeutral": { ja: "中性 (neutral)", en: "Neutral" },
  "settings.voiceStudio.languageCode": { ja: "言語コード", en: "Language code" },
  "settings.voiceStudio.baseVoice": {
    ja: "ベース音声（任意・Voice Remixing）",
    en: "Base voice (optional, Voice Remixing)",
  },
  "settings.voiceStudio.baseVoicePlaceholder": {
    ja: "空欄でゼロから生成 / 既存 ID (Kore, ja-jp-..., voice_...)",
    en: "Empty to design from scratch / existing ID (Kore, ja-jp-..., voice_...)",
  },
  "settings.voiceStudio.useCurrentVoice": { ja: "現在の音声を入れる", en: "Use current" },
  "settings.voiceStudio.prompt": { ja: "声の説明プロンプト", en: "Voice description prompt" },
  "settings.voiceStudio.promptPlaceholder": {
    ja: "年齢・声質・ピッチ・話し方などを記述（英語または日本語）。一時的な感情ではなくキャラ固有の声質を書く。",
    en: "Describe age, timbre, pitch, accent, and baseline cadence (focus on permanent voice traits, not transient emotions).",
  },
  "settings.voiceStudio.designButton": {
    ja: "生成して日本語で試聴",
    en: "Generate & Preview",
  },
  "settings.voiceStudio.designing": { ja: "生成中...", en: "Generating..." },
  "settings.voiceStudio.created": {
    ja: "生成完了: {id}（音声欄にセット済み）",
    en: "Created: {id} (applied to voice field)",
  },
  "settings.voiceStudio.customNote": {
    ja: "Gemini プロジェクトのカスタムボイス上限は 200 個。不要な voice_... はここから削除できる。",
    en: "Gemini projects can store up to 200 custom voices. Delete unused voice_... entries here.",
  },
  "settings.voiceStudio.refresh": { ja: "更新", en: "Refresh" },
  "settings.voiceStudio.loading": { ja: "読み込み中...", en: "Loading..." },
  "settings.voiceStudio.emptyCustom": {
    ja: "作成済みのカスタムボイスはまだない。",
    en: "No custom voices found.",
  },
  "settings.voiceStudio.emptyLibrary": {
    ja: "条件に合う音声が見つからない。",
    en: "No voices matched the filter.",
  },
  "settings.voiceStudio.pitch": { ja: "ピッチ", en: "Pitch" },
  "settings.voiceStudio.pitchAny": { ja: "すべて", en: "Any" },
  "settings.voiceStudio.pitchHigh": { ja: "高め (high)", en: "High" },
  "settings.voiceStudio.pitchMedium": { ja: "中 (medium)", en: "Medium" },
  "settings.voiceStudio.pitchLow": { ja: "低め (low)", en: "Low" },
  "settings.voiceStudio.searchPlaceholder": {
    ja: "キーワード検索 (例: warm, calm, doctor)",
    en: "Keyword search (e.g. warm, calm, doctor)",
  },
  "settings.voiceStudio.searchButton": { ja: "検索", en: "Search" },
  "settings.voiceStudio.select": { ja: "選択", en: "Use" },
  "settings.voiceStudio.selected": { ja: "選択中", en: "Selected" },
  "settings.voiceStudio.remix": { ja: "リミックス", en: "Remix" },
  "settings.voiceStudio.delete": { ja: "削除", en: "Delete" },
  "settings.voiceStudio.deleting": { ja: "削除中...", en: "Deleting..." },
  "settings.voiceStudio.deleteConfirm": {
    ja: "カスタムボイス「{name}」({id}) を Gemini プロジェクトから完全に削除する？",
    en: "Permanently delete custom voice \"{name}\" ({id}) from your Gemini project?",
  },
  "settings.voiceStudio.loadMore": { ja: "さらに読み込む", en: "Load more" },
  "settings.ffmpegWarn": {
    ja: "ffmpeg が見つからない — WAV 出力のみ。ffmpeg を入れると Opus/MP3 (はるかに小さい) が使える。",
    en: "ffmpeg not detected — only WAV output is available. Install ffmpeg to enable Opus/MP3 (much smaller).",
  },
  "settings.saving": { ja: "保存中...", en: "Saving..." },
  "settings.enableTts": { ja: "TTS を有効化", en: "Enable TTS" },

  // ── AgentSettings: Memory ──
  "settings.truncateLabel": {
    ja: "この時刻以降のメモリを削除",
    en: "Truncate memory since",
  },
  "settings.truncateHelp": {
    ja: "この時刻以降に記録されたトランスクリプト・Claude --resume セッションエントリ・grok --resume セッション (丸ごと削除)・日次日誌の項目を削除する。人格・MEMORY.md・プロジェクト / 人物 / トピックのノート・アーカイブ・認証情報は保持される。",
    en: "Drop transcript records, Claude --resume session entries, the grok --resume session (dropped wholesale), and daily diary bullets recorded at or after this instant. Persona, MEMORY.md, project / people / topic notes, archive, and credentials are kept.",
  },
  "settings.truncating": { ja: "削除中...", en: "Truncating..." },
  "settings.truncateButton": {
    ja: "この時刻以降のメモリを削除",
    en: "Truncate Memory From This Time",
  },
  "settings.truncateThreshold": { ja: "しきい値: ", en: "Threshold: " },
  "settings.truncateResult": {
    ja: "トランスクリプト: {messages} · Claude セッション: {claudeEntries} エントリ / {claudeFiles} ファイル · Grok セッション: {grokSessions} セッション / {grokFiles} ファイル · 日誌: {diaryEntries} エントリ / {diaryFiles} ファイル",
    en: "Transcript: {messages} · Claude session: {claudeEntries} entries / {claudeFiles} files · Grok session: {grokSessions} sessions / {grokFiles} files · Diary: {diaryEntries} entries / {diaryFiles} files",
  },
  "settings.resetting": { ja: "リセット中...", en: "Resetting..." },
  "settings.resetData": { ja: "データをリセット", en: "Reset Data" },
  "settings.resetDataHelp": {
    ja: "会話ログとメモリを消す。設定・人格・アバター・認証情報は保持される。",
    en: "Clear conversation logs and memory. Settings, persona, avatar, and credentials are kept.",
  },

  // ── AgentSettings: attachment blob cache ──
  "settings.attachCacheButton": {
    ja: "添付ファイルのキャッシュを削除",
    en: "Clear attachment cache",
  },
  "settings.attachCacheButtonSized": {
    ja: "添付ファイルのキャッシュを削除 ({count} 件 / {size})",
    en: "Clear attachment cache ({count} files / {size})",
  },
  "settings.attachCacheClearing": {
    ja: "削除中…",
    en: "Clearing…",
  },
  "settings.attachCacheHelp": {
    ja: "このエージェントが送受信した添付ファイルの実体を消してディスクを空ける。過去のチャットに残る添付は表示できなくなる。",
    en: "Frees disk by deleting the stored files this agent sent or received. Attachments in past chats stop rendering.",
  },
  "settings.attachCacheConfirm": {
    ja: "添付ファイルのキャッシュを削除する。過去のチャットの添付は表示できなくなる。続行する?",
    en: "Delete the attachment cache? Attachments in past chats will stop rendering.",
  },
  "settings.attachCacheFailed": {
    ja: "{failed} 件を削除できなかった。",
    en: "Failed to delete {failed} file(s).",
  },

  // ── AgentSettings: banners / save ──
  "settings.saveConflict": {
    ja: "他の誰かがこのエージェントを更新した。再読み込み中…",
    en: "Someone else updated this agent. Reloading…",
  },
  "settings.saveChanges": { ja: "変更を保存", en: "Save Changes" },
  "settings.unsavedChanges": {
    ja: "未保存の変更がある",
    en: "Unsaved changes",
  },
  "settings.holderSnapshotStale": {
    ja: "移動先（{peer}）から最新の設定を読めなかったため、Hub側の古い控えを表示しています。上書きを防ぐため保存できません。移動先に接続できる状態で再読み込みしてください。",
    en: "Couldn't read the latest settings from the host device ({peer}); showing the hub's possibly stale copy. Saving is disabled to avoid overwriting newer values — reload once the host is reachable.",
  },
  "settings.discard": { ja: "破棄", en: "Discard" },

  // ── AgentSettings: Danger Zone ──
  "settings.resetCliSession": {
    ja: "CLI セッションをリセット",
    en: "Reset CLI Session",
  },
  "settings.resetCliSessionHelp": {
    ja: "コンテキストウィンドウを作り直す。履歴とメモリは保持されるが、AI は全部を一から読み直す。",
    en: "Force a fresh context window. History and memory are kept, but the AI re-reads everything from scratch.",
  },
  "settings.forkAgent": { ja: "エージェントをフォーク", en: "Fork Agent" },
  "settings.forkAgentHelp": {
    ja: "人格とメモリを引き継いだコピーを作る。Slack・通知・認証情報は引き継がれない。",
    en: "Create a copy with persona and memory carried over. Slack, notifications, and credentials are not transferred.",
  },
  "archive.passcode": { ja: "パスコード", en: "Passcode" },
  "archive.passcodeConfirm": { ja: "パスコード (確認)", en: "Confirm passcode" },
  "archive.passcodeMismatch": { ja: "パスコードが一致しない", en: "Passcodes do not match" },
  "archive.passcodeTooShort": { ja: "{n} 文字以上にして", en: "Use at least {n} characters" },
  "archive.invalidPasscode": { ja: "パスコードが違う", en: "Incorrect passcode" },
  "archive.archiveTitle": { ja: "エージェントをアーカイブ", en: "Archive agent" },
  "archive.unarchiveTitle": { ja: "アーカイブから復元", en: "Restore from archive" },
  "archive.unarchiveDesc": {
    ja: "「{name}」のデータは暗号化されている。アーカイブ時のパスコードを入力して。",
    en: "\u201c{name}\u201d is encrypted. Enter the passcode used when archiving.",
  },
  "archive.sealedBadge": { ja: "暗号化済み", en: "encrypted" },
  "settings.archiving": { ja: "アーカイブ中...", en: "Archiving..." },
  "settings.archiveAgent": {
    ja: "エージェントをアーカイブ",
    en: "Archive Agent",
  },
  "settings.archiveAgentHelp": {
    ja: "メインリストから隠してランタイム活動を止める。ディレクトリはパスコードで暗号化圧縮され、設定から同じパスコードで復元できる。全グループ DM から外れる (アーカイブ解除しても復帰しない)。",
    en: "Hide from the main list and stop runtime activity. The directory is compressed and encrypted with a passcode; restore from Settings with the same passcode. Removes the agent from all group DMs (memberships are NOT restored on unarchive).",
  },
  "settings.deleting": { ja: "削除中...", en: "Deleting..." },
  "settings.deleteAgent": { ja: "エージェントを削除", en: "Delete Agent" },
  "settings.idLabel": { ja: "ID: {id}", en: "ID: {id}" },
  "settings.createdLabel": { ja: "作成: {date}", en: "Created: {date}" },

  // ── AgentSettings: Fork dialog ──
  "settings.forkDialogTitle": {
    ja: "エージェントをフォーク",
    en: "Fork agent",
  },
  "settings.forkIncludeHistory": {
    ja: "会話履歴を含める",
    en: "Include conversation history",
  },
  "settings.forkAlwaysCopied": {
    ja: "人格とメモリは常にコピーされる。",
    en: "Persona and memory are always copied.",
  },
  "settings.forkNotTransferred": {
    ja: "Slack ボット・通知ソース・認証情報は引き継がれない。",
    en: "Slack bot, notification sources, and credentials are not transferred.",
  },
  "settings.forking": { ja: "フォーク中…", en: "Forking…" },
  "settings.fork": { ja: "フォーク", en: "Fork" },

  // ── AgentSettings: confirm / alert / notice / error ──
  "settings.checkinSaveFirst": {
    ja: "先に変更を保存して — 手動チェックインは保存済みのチェックインメッセージとタイムアウトを使う。",
    en: "Save your changes first — manual check-in uses the saved Check-in Message and Timeout.",
  },
  "settings.checkinStarted": {
    ja: "チェックイン開始 — 終わったらチャットで返信する。",
    en: "Check-in started — the agent will reply in chat when it finishes.",
  },
  "settings.checkinSkipped": {
    ja: "チェックインをスキップ — エージェントは今別の作業中。",
    en: "Check-in skipped — the agent is already working on something.",
  },
  "settings.resetSessionConfirm": {
    ja: "CLI セッションをリセットする? 会話履歴とメモリは保持されるが、AI は新しいコンテキストウィンドウで始める。",
    en: "Reset CLI session? Conversation history and memory are kept, but the AI will start a fresh context window.",
  },
  "settings.pickDate": {
    ja: "削除する起点の日時を選んで。",
    en: "Pick a date/time to truncate from.",
  },
  "settings.truncateConfirm": {
    ja: "{iso} 以降に記録された全メモリを削除する? kojo のトランスクリプト・Claude --resume セッションエントリ (末尾ターンの後処理あり)・grok --resume セッション全体 (events.jsonl にレコード単位のタイムスタンプがなく部分削除は安全でない — 次ターンは新セッションで開く)・該当する日次日誌の項目を削除する。人格・MEMORY.md・プロジェクト / 人物 / トピックのノート・認証情報は保持される。",
    en: "Delete every memory recorded at or after {iso}? This drops kojo transcript records, Claude --resume session entries (with trailing-turn cleanup), the entire grok --resume session (events.jsonl has no per-record timestamp so partial cuts are not safe — the next turn opens a fresh session), and matching daily diary bullets. Persona, MEMORY.md, project / people / topic notes, and credentials are kept.",
  },
  "settings.resetDataConfirm": {
    ja: "会話ログとメモリをリセットする? 設定・人格・アバター・認証情報は保持される。",
    en: "Reset conversation logs and memory? Settings, persona, avatar, and credentials will be kept.",
  },
  "settings.nameRequired": { ja: "名前は必須", en: "Name is required" },
  "settings.deleteConfirm": {
    ja: "このエージェントを削除する? 取り消せない。",
    en: "Delete this agent? This cannot be undone.",
  },
  "settings.archiveConfirm": {
    ja: "このエージェントをアーカイブする? ランタイム活動は止まり、エージェントのディレクトリはこのパスコードで暗号化圧縮される。設定から復元するときに同じパスコードが要る。パスコードを忘れたらディレクトリは復元できない。\n\n全グループ DM から外れ (2人グループは解散)、アーカイブ解除してもメンバーシップは復帰しない — 再招待が必要。",
    en: "Archive this agent? Runtime activity stops and the agent's directory is compressed and encrypted with this passcode. Restoring from Settings needs the same passcode; if you forget it the directory cannot be recovered.\n\nThe agent will be removed from all group DMs (2-person groups dissolve), and memberships are NOT restored on unarchive — the agent must be re-invited.",
  },

  // ── AgentDataBrowser ──
  "adb.rootLabel": { ja: "データ", en: "Data" },

  // ── TransferSkipsNotice ──
  "skips.title": {
    ja: "直前のデバイス転移でスキップされたセッションファイルがある",
    en: "Some session files were skipped during the last device transfer",
  },
  "skips.summary": {
    ja: "転移時にスキップされたファイル: {count}件",
    en: "Files skipped during transfer: {count}",
  },
  "skips.obsoleteOpenCode": {
    ja: "旧 OpenCode 形式のセッションは廃止されたためスキップしました（新規 Pi セッションで継続します）。",
    en: "Legacy OpenCode session format is obsolete and was skipped (continuing with a fresh Pi session).",
  },
  "chat.attentionDismissFailed": {
    ja: "呼び出しを閉じられませんでした",
    en: "Could not dismiss the call",
  },
  "chat.attentionCount": {
    ja: "{count}件の呼び出し",
    en: "{count} calls",
  },
  "chat.attentionDismissAll": {
    ja: "すべて閉じる",
    en: "Dismiss all",
  },
  "chat.attentionShowMore": {
    ja: "他 {count} 件を表示",
    en: "Show {count} more",
  },
  "chat.attentionCollapse": {
    ja: "折りたたむ",
    en: "Collapse",
  },
  "skips.dismissFailed": {
    ja: "警告を閉じられませんでした",
    en: "Could not dismiss the warning",
  },

  // ── RateLimitBadge ──
  "rate.status": { ja: "レート制限: {status}", en: "Rate limit: {status}" },
  "rate.window": { ja: "ウィンドウ: {window}", en: "Window: {window}" },
  "rate.utilization": { ja: "使用率: {pct}%", en: "Utilization: {pct}%" },
  "rate.resets": { ja: "リセット: {time}", en: "Resets: {time}" },
  "rate.statusAllowed": { ja: "許可", en: "allowed" },
  "rate.statusWarning": { ja: "警告", en: "warning" },
  "rate.statusRejected": { ja: "拒否", en: "rejected" },
  "rate.window7d": { ja: "7日間", en: "7-day" },
  "rate.window5h": { ja: "5時間", en: "5-hour" },
  "rate.limitPct": { ja: "上限 {pct}%", en: "limit {pct}%" },

  // ── MediaOverlay ──
  "media.closePreview": { ja: "プレビューを閉じる", en: "Close preview" },
  "media.prevPreview": { ja: "前のプレビュー", en: "Previous preview" },
  "media.prev": { ja: "前へ", en: "Previous" },
  "media.nextPreview": { ja: "次のプレビュー", en: "Next preview" },
  "media.next": { ja: "次へ", en: "Next" },
  "media.videoUnplayable": {
    ja: "この動画形式はブラウザで再生できない。",
    en: "This video format cannot be played in the browser.",
  },
  "media.download": { ja: "ダウンロード", en: "Download" },
  "textPreview.raw": { ja: "ソース", en: "Raw" },
  "textPreview.rendered": { ja: "表示", en: "Rendered" },
  "textPreview.binary": {
    ja: "テキストとして表示できない。ダウンロードして開いて。",
    en: "This file can't be shown as text. Download it instead.",
  },
  "textPreview.loadFailed": { ja: "読み込みに失敗した: {error}", en: "Failed to load: {error}" },
  "textPreview.truncated": {
    ja: "先頭 {size} だけ表示してる。全文はダウンロードして。",
    en: "Showing the first {size} only. Download for the full file.",
  },
  "textPreview.tableTruncated": {
    ja: "表が大きすぎるから一部だけ表示してる。全体はソース表示かダウンロードで。",
    en: "Table is too large; showing part of it. Use Raw or download for the rest.",
  },

  // ── StreamingMessage / ChatMessage ──
  "stream.thinking": { ja: "思考中…", en: "Thinking…" },
  "stream.thought": { ja: "思考", en: "Thought" },
  "stream.showPlain": { ja: "プレーンテキストを表示", en: "Show plain text" },
  "stream.showRendered": { ja: "レンダリング表示", en: "Show rendered" },
  "stream.raw": { ja: "Raw", en: "Raw" },
  "stream.render": { ja: "Render", en: "Render" },
  "msg.copy": { ja: "コピー", en: "Copy" },
  "msg.copied": { ja: "コピーした", en: "Copied" },
  "msg.edit": { ja: "編集", en: "Edit" },
  "msg.delete": { ja: "削除", en: "Delete" },
  "msg.deleteConfirm": {
    ja: "このメッセージを削除する?",
    en: "Delete this message?",
  },
  "msg.deleteFailed": {
    ja: "メッセージの削除に失敗",
    en: "Failed to delete message",
  },
  "msg.saveFailed": {
    ja: "メッセージの保存に失敗",
    en: "Failed to save message",
  },
  "msg.regenerate": { ja: "再生成", en: "Regenerate" },
  "msg.rewind": { ja: "送る前に戻す", en: "Undo send" },
  "msg.rewindTitle": {
    ja: "この発言を送る前に戻す (入力欄が空なら本文を書き戻し、以降のやりとりを削除)",
    en: "Undo sending this message (drops everything from here; the text returns to the composer if it is empty)",
  },
  "msg.rewindConfirm": {
    ja: "この発言を送る前の状態に戻す。この発言以降のやりとりとエージェントのコンテキストは削除される (入力欄が空なら本文を書き戻す)。元に戻せない。続ける?",
    en: "Return to just before this message was sent? This message and everything after it — including the agent's context — is dropped, and the text goes back to the composer if it is empty. This cannot be undone.",
  },
  "msg.rewindFailed": { ja: "巻き戻しに失敗した", en: "Rewind failed" },
  "msg.ttsLoading": { ja: "読み込み中...", en: "Loading..." },
  "msg.ttsStop": { ja: "停止", en: "Stop" },
  "msg.ttsError": { ja: "TTS エラー — 再試行", en: "TTS error — retry" },
  "msg.ttsPlay": { ja: "再生", en: "Play" },
  "msg.toolOne": { ja: "1 ツール", en: "1 tool" },
  "msg.toolMany": { ja: "{count} ツール", en: "{count} tools" },

  // ── SystemMessage ──
  "sysmsg.hideBody": { ja: "通知の本文を隠す", en: "Hide notification body" },
  "sysmsg.showBody": { ja: "通知の本文を表示", en: "Show notification body" },
  "sysmsg.msgs": { ja: "{count} 件", en: "{count} msgs" },

  // ── ToolUseCard ──
  "tool.subCount": { ja: "{count} sub", en: "{count} sub" },
  "tool.backgroundDone": { ja: "バックグラウンド完了", en: "background done" },
  "tool.backgroundRunning": {
    ja: "バックグラウンド実行中",
    en: "background running",
  },
  "tool.input": { ja: "入力", en: "Input" },
  "tool.output": { ja: "出力", en: "Output" },
  "tool.subagent": { ja: "サブエージェント", en: "Subagent" },

  // ── UserQuestionCard ──
  "uq.answered": { ja: "回答済み: {answers}", en: "Answered: {answers}" },
  "uq.expired": {
    ja: "この質問は期限切れ (ターンが終了した)。",
    en: "This question has expired (the turn ended).",
  },
  "uq.question": { ja: "質問", en: "Question" },
  "uq.otherPlaceholder": { ja: "その他 (自由入力)", en: "Other (free text)" },
  "uq.submitting": { ja: "送信中…", en: "Submitting…" },
  "uq.submit": { ja: "回答する", en: "Answer" },

  // ── QueuedMessages ──
  "queued.one": { ja: "1 件のメッセージをキュー登録", en: "1 message queued" },
  "queued.many": {
    ja: "{count} 件のメッセージをキュー登録",
    en: "{count} messages queued",
  },
  "queued.deliverPre": { ja: " — 端末 ", en: " — will deliver when device " },
  "queued.deliverPost": { ja: " の復帰時に配送する", en: " reconnects" },
  "queued.cancelAria": {
    ja: "キュー登録済みメッセージ {id} を取り消す",
    en: "Cancel queued message {id}",
  },

  // ── SlackMigrationNotice ──
  "slackMig.title": {
    ja: "Slack 連携は拡張パッケージに移った",
    en: "Slack has moved to an extension package",
  },
  "slackMig.body": {
    ja: "このエージェントの Slack ボットは、Slack が kojo 本体に組み込まれていた頃に設定されたもの。設定・トークン・スレッド履歴は Slack パッケージへ自動で引き継がれるが、まだ完了していないため、ボットは停止している。引き継ぎが終わるまで元のデータは消えない。",
    en: "This agent's Slack bot was set up when Slack was built into kojo. Its settings, tokens and thread history are carried over to the Slack package automatically, but that has not finished, so the bot is not running. Nothing is deleted until the move is complete.",
  },
  "slackMig.reason.in_progress": {
    ja: "引き継ぎを実行中、または起動直後でまだ始まっていない。少し待ってから再試行する。",
    en: "The move is running, or has not started yet after startup. Wait a moment, then retry.",
  },
  "slackMig.reason.extensions_unavailable": {
    ja: "この kojo では拡張機能が使えない状態になっている。ログを確認して kojo を再起動する。",
    en: "Extensions are unavailable on this kojo. Check the log and restart kojo.",
  },
  "slackMig.reason.install_failed": {
    ja: "Slack パッケージを導入できなかった（ネットワークに繋がらない、git が無い、など）。",
    en: "The Slack package could not be installed (no network, git missing, or similar).",
  },
  "slackMig.reason.review_required": {
    ja: "Slack パッケージが、組み込みボットには無かった権限を要求している。自動では承認しないので、拡張機能の設定から内容を確認して導入する。",
    en: "The Slack package asks for permissions the built-in bot did not have. kojo does not approve those for you: review and install it from the Extensions settings.",
  },
  "slackMig.reason.untrusted_source": {
    ja: "公式の配布元ではない「slack」パッケージが導入されている。トークンは渡していない。公式のものに入れ替えるか、そのパッケージを信頼するなら拡張機能の設定でこのエージェントに自分で割り当てる。",
    en: "A package named \"slack\" is installed from somewhere other than the official source, so the tokens were not handed to it. Replace it with the official one, or, if you trust it, assign it to this agent yourself in the Extensions settings.",
  },
  "slackMig.reason.incompatible_package": {
    ja: "導入されている Slack パッケージはトークンを安全に受け取れない版だ。拡張機能の設定から更新する。",
    en: "The installed Slack package is a version that cannot take the tokens safely. Update it from the Extensions settings.",
  },
  "slackMig.reason.tokens_unreadable": {
    ja: "保存されている Slack トークンを読み出せなかった。",
    en: "The stored Slack tokens could not be read.",
  },
  "slackMig.reason.bind_failed": {
    ja: "Slack パッケージをこのエージェントに割り当てられなかった。",
    en: "The Slack package could not be assigned to this agent.",
  },
  "slackMig.reason.history_copy_failed": {
    ja: "スレッド履歴をコピーできなかった。設定とトークンは引き継ぎ済み。",
    en: "The thread history could not be copied. Settings and tokens have already been carried over.",
  },
  "slackMig.reason.cleanup_failed": {
    ja: "引き継ぎは済んだが、古い設定の片付けが終わっていない（エージェントがデバイス間を移動中、など）。",
    en: "Everything has been carried over, but the old settings could not be cleared yet (for example, the agent is moving between devices).",
  },
  "slackMig.retry": { ja: "再試行", en: "Retry" },
  "slackMig.retrying": { ja: "再試行中...", en: "Retrying..." },
  "slackMig.retryFailed": {
    ja: "再試行を実行できなかった: {error}",
    en: "The retry could not be run: {error}",
  },
  "slackMig.openExtensions": {
    ja: "拡張機能の設定を開く",
    en: "Open Extensions settings",
  },
  "slackMig.manualTitle": {
    ja: "自動で進まないときの手順",
    en: "If it does not go through by itself",
  },
  "slackMig.manualInstall": {
    ja: "設定 → 拡張機能 で、次の URL から Slack パッケージを導入する。",
    en: "In Settings → Extensions, install the Slack package from this URL.",
  },
  "slackMig.manualRetry": {
    ja: "ここに戻って「再試行」を押す。設定・トークン・履歴が引き継がれる。",
    en: "Come back here and press Retry. Settings, tokens and history are carried over.",
  },
  "slackMig.manualBind": {
    ja: "それでも駄目なら、拡張機能の設定で Slack パッケージをこのエージェントに割り当て、トークンを入力し直す。",
    en: "If that still fails, assign the Slack package to this agent in the Extensions settings and enter the tokens again.",
  },

  // ── MessageAttachments ──
  "attach.imageUnavailable": {
    ja: "画像を取得できない",
    en: "image unavailable",
  },
  "attach.previewTitle": {
    ja: "{name} をプレビュー",
    en: "Preview {name}",
  },
  "attach.downloadTitle": {
    ja: "{name} をダウンロード",
    en: "Download {name}",
  },

  // ── ScheduleEditor ──
  "sched.modeOff": { ja: "オフ", en: "Off" },
  "sched.modeInterval": { ja: "間隔", en: "Interval" },
  "sched.modeCron": { ja: "cron", en: "cron" },
  // Words around the interval selects: en "Every [N] [unit]", ja "[N] [unit] おき".
  "sched.intervalPrefix": { ja: "", en: "Every" },
  "sched.intervalSuffix": { ja: "おき", en: "" },
  "sched.unitMinutes": { ja: "分", en: "minutes" },
  "sched.unitHours": { ja: "時間", en: "hours" },
  "sched.unitDays": { ja: "日", en: "days" },
  "sched.intervalN": { ja: "間隔の数値", en: "Interval value" },
  "sched.intervalUnit": { ja: "間隔の単位", en: "Interval unit" },
  "sched.intervalTime": { ja: "実行時刻", en: "Run time" },
  "sched.relAgo": { ja: "{amount} 前", en: "{amount} ago" },
  "sched.relIn": { ja: "{amount} 後", en: "in {amount}" },
  // Duration segments for the relative next-check-in label — concatenated
  // without separators ("2h30m" / "2時間30分").
  "sched.durMinutes": { ja: "{n}分", en: "{n}m" },
  "sched.durHours": { ja: "{n}時間", en: "{n}h" },
  "sched.durDays": { ja: "{n}日", en: "{n}d" },
  "sched.timeout": { ja: "タイムアウト", en: "Timeout" },
  "sched.timeoutHelp": {
    ja: "スケジュール実行と手動チェックインそれぞれの最大時間。空欄でタイムアウトなし。",
    en: "Max duration for each scheduled or manual check-in run. Leave blank for no timeout.",
  },
  "sched.resumeWindow": { ja: "Resume ウィンドウ", en: "Resume Window" },
  "sched.resumeWindowSub": {
    ja: "(claude セッションのリセットしきい値)",
    en: "(claude session reset threshold)",
  },
  "sched.resumeWindowHelp": {
    ja: "コンテキスト超過のセッションを、最後の対話ターンからどれだけの間 resume し続けるか。短いほど早くリセットし、長いほど長い休止をまたいでコンテキストを保つ。空欄で既定 (30分)。",
    en: "How long an over-context session keeps being resumed after the last interactive turn. Smaller resets sooner; larger keeps context across longer pauses. Leave blank for the default (30 min).",
  },
  "sched.backgroundMax": { ja: "バックグラウンド待機上限", en: "Background Wait Limit" },
  "sched.backgroundMaxHelp": {
    ja: "スレッドの最後のターン終了後、run_in_background のタスク完了をどれだけ待つか。超えると残ったタスクは停止される。最大1日。空欄で既定 (2時間)。",
    en: "How long a thread keeps waiting for run_in_background tasks after its latest turn ends. Tasks still running past this are stopped. Max 1 day. Leave blank for the default (2 hours).",
  },
  "sched.backgroundMaxDefault": { ja: "2時間", en: "2 hours" },
  "sched.threadIdle": { ja: "スレッドプロセス維持", en: "Thread Process Keep-Alive" },
  "sched.threadIdleHelp": {
    ja: "スレッドやグループ DM のターン終了後、次の発言に備えて CLI プロセスをどれだけ維持するか。空欄で既定 (10分)、オフでターンごとに終了。最大1日。",
    en: "How long a thread or group DM keeps its CLI process warm after a turn for fast follow-ups. Leave blank for the default (10 min), or turn off to close after every turn. Max 1 day.",
  },
  "sched.threadIdleDefault": { ja: "10分", en: "10 min" },
  "sched.threadIdleDisabled": {
    ja: "オフ（ターンごとにプロセスを終了）",
    en: "Off (close process after each turn)",
  },
  "sched.silentHours": { ja: "静音時間", en: "Silent Hours" },
  "sched.from": { ja: "開始", en: "From" },
  "sched.to": { ja: "終了", en: "To" },
  "sched.silentRange": {
    ja: "{start}–{end} は静音。この時間帯は停止する。(サーバー時刻)",
    en: "Silent {start}–{end}. Paused during this window. (server time)",
  },
  "sched.silentRangeOvernight": {
    ja: "{start}–24:00 と 0:00–{end} は静音 (日またぎ、サーバー時刻)。",
    en: "Silent {start}–24:00 & 0:00–{end} (overnight, server time).",
  },
  "sched.runs247": {
    ja: "24時間稼働。静かにする時間帯を設定するには有効化して。",
    en: "Runs 24/7. Enable to set quiet hours.",
  },
  "sched.nextCheckin": { ja: "次のチェックイン", en: "Next check-in" },
  "sched.pausedSuffix": { ja: "(停止中)", en: "(paused)" },
  "sched.saveToUpdate": { ja: "保存すると更新される", en: "save to update" },
  "sched.checkingIn": { ja: "チェックイン中…", en: "Checking in…" },
  "sched.checkinNow": { ja: "今すぐチェックイン", en: "Check in now" },
  "sched.checkinMessage": {
    ja: "チェックインメッセージ",
    en: "Check-in Message",
  },
  "sched.checkinMessageHelpPre": {
    ja: "定期・手動チェックインのプロンプト末尾の指示を置き換える。今日の日付 (YYYY-MM-DD) のプレースホルダとして ",
    en: "Replaces the trailing instruction in periodic and manual check-in prompts. Use ",
  },
  "sched.checkinMessageHelpPost": {
    ja: " を使える。空なら既定のまま。",
    en: " as a placeholder for today (YYYY-MM-DD). Leave blank for the default.",
  },
  "sched.checkinMessageHint": {
    ja: "最近の出来事や気づきがあれば memory/{date}.md に記録し、必要なタスクを実行して。",
    en: "If there are recent events or observations, record them in memory/{date}.md, and execute any necessary tasks.",
  },
  // Placeholders inside the w-24 numeric inputs — keep them short enough
  // not to truncate ("空欄 = なし/既定" semantics live in the help text).
  "sched.resumeDefault": { ja: "30分", en: "30 min" },
  "sched.timeoutNone": { ja: "なし", en: "none" },
  "sched.advancedHelp": {
    ja: "5 フィールドの cron (分 時 日 月 曜日)。複数行で書くといずれかの行に一致した時刻に起動 (曜日ごとに頻度を変えるなど、最大 16 行)。空 = 無効。フォーカスを外すか ⌘/Ctrl+Enter で適用。",
    en: "5-field cron (minute hour day-of-month month day-of-week). Multiple lines fire whenever any line matches (e.g. a different cadence per weekday; up to 16 lines). Empty = off. Tab away or press ⌘/Ctrl+Enter to apply.",
  },
  "sched.advancedInvalid": {
    ja: "構文が不正 — 各行に空白区切りの 5 フィールドが必要 (最大 16 行)。",
    en: "Invalid syntax — each line must have 5 whitespace-separated fields (up to 16 lines).",
  },

  // ── AgentCreate ──
  "create.newAgent": { ja: "新規エージェント", en: "New Agent" },
  "create.personaPromptRequired": {
    ja: "人格を生成するプロンプトを入力して",
    en: "Enter a prompt to generate persona",
  },
  "create.personaRequired": {
    ja: "先に人格の説明を書いて",
    en: "Write a persona description first",
  },
  "create.generatingPersona": {
    ja: "人格を生成中...",
    en: "Generating persona...",
  },
  "create.generatingName": { ja: "名前を生成中...", en: "Generating name..." },
  "create.generatingAvatar": {
    ja: "アバターを生成中...",
    en: "Generating avatar...",
  },
  "create.personaPlaceholder": {
    ja: "エージェントの性格・話し方・興味などを書いて...",
    en: "Describe the agent's personality, speaking style, interests...",
  },
  "create.personaPromptPlaceholder": {
    ja: "例: ツンデレな女の子にして",
    en: "e.g. make it a tsundere girl",
  },
  "create.uploadAvatarTitle": {
    ja: "クリックしてアバターをアップロード",
    en: "Click to upload avatar",
  },
  "create.avatarAlt": { ja: "アバター", en: "Avatar" },
  "create.regenAvatarTitle": {
    ja: "アバターを再生成",
    en: "Regenerate avatar",
  },
  "create.genNameTitle": {
    ja: "人格から名前を生成",
    en: "Generate name from persona",
  },
  "create.genHintAria": { ja: "生成ヒント", en: "Generation hint" },
  "create.genHintPlaceholder": {
    ja: "生成ヒント (任意)",
    en: "Generation hint (optional)",
  },
  "create.avatarPromptLabel": { ja: "アバター生成プロンプト", en: "Avatar generation prompt" },
  "create.avatarPromptHelp": {
    ja: "名前・人格・アイコン向け制約に加える画風や外見の指示。",
    en: "Art direction and appearance instructions added to the name, persona, and icon constraints.",
  },
  "create.avatarPromptPlaceholder": {
    ja: "例: 水彩画風、青い髪、人物の周囲に光る粒子。文字やロゴは入れない",
    en: "e.g. watercolor style, blue hair, glowing particles around the character",
  },
  "create.avatarProviderLabel": { ja: "画像生成モデル", en: "Image generation model" },
  "create.avatarProviderAuto": {
    ja: "画像生成: {provider}（設定済みのAPIキーから自動選択）",
    en: "Image generation: {provider} (automatically selected from configured API keys)",
  },
  "create.avatarProviderMissing": {
    ja: "画像生成APIキーが未設定。Global SettingsでGeminiまたはOpenAIを設定して。",
    en: "No image-generation API key is configured. Configure Gemini or OpenAI in Global Settings.",
  },
  "create.avatarProviderStatusError": {
    ja: "画像生成APIキーの状態を取得できなかったため、生成を無効化した。画面を再読み込みして再試行して。",
    en: "Could not load image-generation API key status, so generation is disabled. Reload the page to retry.",
  },
  "create.avatarFallback": {
    ja: "AI画像生成に失敗したため代替アバターを使用: {error}",
    en: "Using a fallback avatar because AI image generation failed: {error}",
  },
  "create.nameAndAvatar": { ja: "名前とアバター", en: "Name & Avatar" },
  "create.setNameFirst": { ja: "先に名前を設定して", en: "Set a name first" },
  "create.genAvatarOnly": {
    ja: "アバターだけ生成",
    en: "Generate avatar only",
  },
  "create.avatarProgress": { ja: "アバター...", en: "Avatar..." },
  "create.avatar": { ja: "アバター", en: "Avatar" },
  "create.apiBaseUrl": { ja: "API Base URL", en: "API Base URL" },
  "create.createAgent": { ja: "エージェントを作成", en: "Create agent" },
  "create.tabTask": { ja: "タスクから作る", en: "From a task" },
  "create.tabPersona": { ja: "人格から作る", en: "From a persona" },
  "create.tabHatch": { ja: "モンスターとして孵化", en: "Hatch a monster" },
  "create.hatchRoleLabel": { ja: "役割", en: "Role" },
  "create.hatchRolePlaceholder": {
    ja: "このエージェントの役割。例: kojo の PR を見張って、レビューの抜けや CI の失敗を拾う",
    en: "What this agent is for. e.g. Watch kojo PRs and catch missed reviews or CI failures",
  },
  "create.hatchRoleHelp": {
    ja: "役割から生物や物体のモチーフを考え、名前・由来・本質・在り方・気質・口調とドット絵のサムネイルを生成する。役割は MEMORY.md に誕生記録と一緒に残る",
    en: "A creature/object motif is derived from the role, then the name, origin, essence, stance, temperament, tone and a pixel-art sprite are generated. The role is kept in MEMORY.md with a birth record",
  },
  "create.hatchHintPlaceholder": {
    ja: "追加の要望 (任意)。例: 静かな性格、モチーフは海の生き物",
    en: "Extra wishes (optional). e.g. quiet, sea-creature motif",
  },
  "create.hatchNamePlaceholder": { ja: "おまかせ (〇〇モン)", en: "Leave blank to auto-name" },
  "create.hatchPreview": { ja: "孵化プレビュー", en: "Preview hatch" },
  "create.hatchPreviewAgain": { ja: "生成し直す", en: "Regenerate" },
  "create.hatching": { ja: "孵化中… (画像込みで数分かかることがある)", en: "Hatching… (may take a few minutes with the sprite)" },
  "create.hatchPersonaLabel": { ja: "生成されたプロフィール (編集可)", en: "Generated profile (editable)" },
  "create.hatchPersonaHelp": {
    ja: "名前を変えたら、見出しと名前の由来も合わせて直しておくと本人が混乱しない",
    en: "If you rename it, update the heading and name origin too",
  },
  "create.hatchMotif": { ja: "モチーフ: {motif}", en: "Motif: {motif}" },
  "create.hatchRoleRequired": { ja: "役割を入力して", en: "Enter a role first" },
  "create.hatchDirectHelp": {
    ja: "プレビューせずに作成すると、その場で全部生成してから作成する",
    en: "Creating without a preview generates everything on the spot",
  },
  "create.hatchCreate": { ja: "孵化させる", en: "Hatch" },
  "create.hatchDraftStale": {
    ja: "プレビュー後に役割かヒントが変わった。もう一度プレビューするか、元に戻して。",
    en: "The role or hint changed after the preview. Preview again or revert the change.",
  },
  "create.hatchWarnings": {
    ja: "孵化はしたけど、サムネイルで問題があった (設定画面から作り直せる):\n{warnings}",
    en: "Hatched, but the thumbnail had a problem (you can redo it from settings):\n{warnings}",
  },
  "create.taskLabel": { ja: "タスク", en: "Task" },
  "create.taskPlaceholder": {
    ja: "このエージェントに任せたいタスクを書く。例: 毎朝 CI の結果を確認して、落ちていたら原因を調べて報告する",
    en: "Describe what this agent should do. e.g. Check CI results every morning and investigate any failures",
  },
  "create.taskHelp": {
    ja: "作成時にエージェントの MEMORY.md へ Mission として記録される",
    en: "Recorded as the Mission in the agent's MEMORY.md at creation",
  },
  "create.tone": { ja: "性格・口調", en: "Personality & tone" },
  "create.toneAuto": { ja: "タスクから自動生成", en: "Derive from the task" },
  "create.toneModelDefault": { ja: "モデル既定", en: "Model default" },
  "create.toneGenerate": { ja: "性格を生成", en: "Generate personality" },
  "create.toneHintPlaceholder": {
    ja: "生成への追加要望 (任意)。例: 女性、関西弁",
    en: "Extra wishes for generation (optional)",
  },
  "create.tonePreview": {
    ja: "生成された人格 (編集可)",
    en: "Generated persona (editable)",
  },
  "create.tonePreviewTemplate": {
    ja: "テンプレートの人格",
    en: "Template persona",
  },
  "create.taskRequired": { ja: "タスクを入力して", en: "Enter a task first" },
  "create.tonePersonaRequired": {
    ja: "先に「性格を生成」を実行して",
    en: "Generate the personality first",
  },
  "create.taskOrPersonaRequired": {
    ja: "先にタスクか人格を入力して",
    en: "Enter a task or persona first",
  },

  // ── AgentCredentials ──
  "cred.importTotp": { ja: "TOTP をインポート", en: "Import TOTP" },
  "cred.qrImage": { ja: "QR 画像", en: "QR Image" },
  "cred.uriText": { ja: "URI テキスト", en: "URI Text" },
  "cred.decoding": { ja: "解析中...", en: "Decoding..." },
  "cred.tapSelectQr": {
    ja: "タップして QR 画像を選択",
    en: "Tap to select QR image",
  },
  "cred.parsing": { ja: "パース中...", en: "Parsing..." },
  "cred.parse": { ja: "パース", en: "Parse" },
  "cred.entriesFound": {
    ja: "{count} 件見つかった — 1 つ選んで",
    en: "{count} entries found — select one",
  },
  "cred.unknown": { ja: "不明", en: "Unknown" },
  "cred.label": { ja: "ラベル", en: "Label" },
  "cred.labelExample": { ja: "ラベル (例: GitHub)", en: "Label (e.g. GitHub)" },
  "cred.username": { ja: "ユーザー名 / ID", en: "Username / ID" },
  "cred.password": { ja: "パスワード", en: "Password" },
  "cred.newPasswordKeep": {
    ja: "新しいパスワード (空なら現状維持)",
    en: "New password (leave empty to keep)",
  },
  "cred.newTotpKeep": {
    ja: "新しい TOTP シークレット (空なら現状維持)",
    en: "New TOTP secret (leave empty to keep)",
  },
  "cred.totpOptional": {
    ja: "TOTP シークレット (任意)",
    en: "TOTP Secret (optional)",
  },
  "cred.switchingNoSave": {
    ja: "デバイス転移中。完了するまで保存できない。",
    en: "Device transfer in progress. Cannot save until it finishes.",
  },
  "cred.switchingNoAdd": {
    ja: "デバイス転移中。完了するまで追加できない。",
    en: "Device transfer in progress. Cannot add until it finishes.",
  },
  "cred.switchingNoEdit": {
    ja: "デバイス転移中。完了するまで編集できない。",
    en: "Device transfer in progress. Cannot edit until it finishes.",
  },
  "cred.switchingNoDelete": {
    ja: "デバイス転移中。完了するまで削除できない。",
    en: "Device transfer in progress. Cannot delete until it finishes.",
  },
  "cred.switchingBanner": {
    ja: "デバイス転移中。完了するまで認証情報は編集できない。",
    en: "Device transfer in progress. Credentials cannot be edited until it finishes.",
  },
  "cred.agentFetchFailed": {
    ja: "エージェントレコードの取得に失敗: {msg}",
    en: "agent record fetch failed: {msg}",
  },
  "cred.deleteConfirm": {
    ja: "この認証情報を削除する?",
    en: "Delete this credential?",
  },
  "cred.addButton": { ja: "+ 追加", en: "+ Add" },
  "cred.retry": { ja: "再試行", en: "Retry" },
  "cred.adding": { ja: "追加中...", en: "Adding..." },
  "cred.add": { ja: "追加", en: "Add" },
  "cred.copyPw": { ja: "PW をコピー", en: "Copy PW" },
  "cred.none": {
    ja: "登録済みの認証情報はない",
    en: "No credentials registered",
  },

  // ── Agent settings fields ──
  "field.persona": { ja: "人格", en: "Persona" },
  "field.personaGenPrompt": {
    ja: "人格生成プロンプト",
    en: "Persona generation prompt",
  },
  "field.effort": { ja: "Effort", en: "Effort" },
  "field.effortDefault": { ja: "既定 ({level})", en: "default ({level})" },
  "field.effortCliDefault": { ja: "既定 (CLI 設定)", en: "default (CLI config)" },
  "field.modelDefault": { ja: "既定 (CLI 設定)", en: "default (CLI config)" },
  "field.tool": { ja: "ツール", en: "Tool" },
  "field.harness": { ja: "ハーネス", en: "Harness" },
  "field.useCustomEndpoint": {
    ja: "カスタムエンドポイントを使う",
    en: "Use custom endpoint",
  },
  "field.piProvider": { ja: "プロバイダ", en: "Provider" },
  "field.toolPiHelp": {
    ja: "Pi (pi CLI) 経由で API キー接続する。Anthropic / Google Gemini の API キーは Global Settings > API キーで設定する。",
    en: "Connects via API key through Pi (pi CLI). Configure Anthropic / Google Gemini keys in Global Settings > API Keys.",
  },
  "field.toolPiCustomHelp": {
    ja: "Pi (pi CLI) 経由で OpenRouter / Groq / DeepSeek / ローカル推論サーバー等の OpenAI 互換プロバイダへ接続する。",
    en: "Connects to OpenAI-compatible providers (OpenRouter, Groq, DeepSeek, local servers, etc.) through Pi (pi CLI).",
  },
  "field.modelName": { ja: "モデル名", en: "model name" },
  "field.fileStorage": { ja: "ファイル保存先", en: "File Storage" },
  "field.fileStorageHelp": {
    ja: "生成されたファイルはここに保存される。",
    en: "Generated files are saved here.",
  },
  "field.workDirPlaceholder": {
    ja: "(既定: エージェントのデータディレクトリ)",
    en: "(default: agent data dir)",
  },
  "field.addEntry": { ja: "+ 項目を追加", en: "+ Add entry" },
  "field.statusKey": { ja: "キー", en: "key" },
  "field.statusValue": { ja: "値", en: "value" },
  "field.statusKeyAria": { ja: "ステータスのキー {n}", en: "status key {n}" },
  "field.statusValueAria": { ja: "ステータスの値 {n}", en: "status value {n}" },
  "field.statusRemoveAria": {
    ja: "ステータス行 {n} を削除",
    en: "remove status row {n}",
  },

  // ── GlobalSettings sections ──
  "gs.apiKeys": { ja: "API キー", en: "API Keys" },
  "gs.apiKeysDesc": {
    ja: "API キーの暗号化ストレージ。埋め込み・画像生成・音声入力に使う。",
    en: "Encrypted storage for API keys. Used for embedding, image generation, and voice input.",
  },
  "gs.configured": { ja: "設定済み", en: "Configured" },
  "gs.usingFallback": { ja: "フォールバックを使用中", en: "Using fallback" },
  "gs.notConfigured": { ja: "未設定", en: "Not configured" },
  "gs.keyStatusError": { ja: "状態を取得できません", en: "Status unavailable" },
  "gs.update": { ja: "更新", en: "Update" },
  "gs.configure": { ja: "設定する", en: "Configure" },
  "gs.removeGeminiKey": {
    ja: "Gemini API キーを削除",
    en: "Remove Gemini API key",
  },
  "gs.removeOpenaiKey": { ja: "OpenAI API キーを削除", en: "Remove OpenAI API key" },
  "gs.removeXaiKey": { ja: "xAI API キーを削除", en: "Remove xAI API key" },
  "gs.save": { ja: "保存", en: "Save" },
  "gs.embeddingModel": { ja: "埋め込みモデル", en: "Embedding Model" },
  "gs.loadingModels": { ja: "モデルを読み込み中...", en: "Loading models..." },
  "gs.modelUnavailable": {
    ja: "{model} (利用不可)",
    en: "{model} (unavailable)",
  },
  "gs.loadModelsFailed": {
    ja: "モデル一覧の取得に失敗",
    en: "Failed to load models",
  },
  "gs.configureKeyForModels": {
    ja: "API キーを設定すると利用可能なモデルが出る",
    en: "Configure API key to see available models",
  },
  "gs.voiceInputStt": {
    ja: "音声入力 (音声認識)",
    en: "Voice input (speech-to-text)",
  },
  "gs.openaiImageHelp": {
    ja: "GPT Image 2によるエージェントのアバター生成",
    en: "Agent avatar generation with GPT Image 2",
  },
  "gs.anthropicKeyHelp": {
    ja: "Pi ハーネスでの Anthropic Claude モデル実行",
    en: "Anthropic Claude models via the Pi harness",
  },
  "gs.removeAnthropicKey": {
    ja: "Anthropic API キーを削除",
    en: "Remove Anthropic API key",
  },
  "gs.archivedAgents": {
    ja: "アーカイブ済みエージェント",
    en: "Archived Agents",
  },
  "gs.archivedAgentsDesc": {
    ja: "アーカイブ済みエージェントはメインリストから隠れ、ランタイム活動もない。エージェント自身のデータ (1:1 チャット履歴・メモリ・人格・認証情報・通知トークン) は保持される。グループ DM のメンバーシップは保持されない — アーカイブ時に全グループから外れ (2人グループは解散してトランスクリプトも削除)、アーカイブ解除でも復帰しない。削除はすべてを完全に消す。",
    en: "Archived agents are hidden from the main list and have no runtime activity. The agent's own data (1:1 chat history, memory, persona, credentials, notify tokens) is preserved. Group DM memberships are not — the agent was removed from every group on archive (2-person groups were dissolved and their transcripts deleted), and memberships are NOT restored on unarchive. Delete wipes everything permanently.",
  },
  "gs.deleteArchivedConfirm": {
    ja: "「{name}」とそのデータをすべて完全に削除する? 取り消せない。",
    en: 'Permanently delete "{name}" and all of its data? This cannot be undone.',
  },
  "gs.loading": { ja: "読み込み中...", en: "Loading..." },
  "gs.noArchivedAgents": {
    ja: "アーカイブ済みエージェントはない",
    en: "No archived agents",
  },
  "gs.archivedOn": { ja: "{date} にアーカイブ", en: "archived {date}" },
  "gs.restore": { ja: "復元", en: "Restore" },
  "gs.chat": { ja: "チャット", en: "Chat" },
  "gs.sendWithEnter": { ja: "Enter で送信", en: "Send with Enter" },
  "gs.voiceInput": { ja: "音声入力", en: "Voice input" },
  "gs.voiceInputHelp": {
    ja: "チャットのマイク入力に使う文字起こし API。無効にするとマイクボタンを表示しない。API キーを登録したものだけ選べる。",
    en: "Speech-to-text API for the chat mic. Off hides the mic button. Only providers with an API key can be selected.",
  },
  "gs.voiceInputOff": { ja: "無効", en: "Off" },
  "gs.voiceInputNoKey": { ja: "{name} (API キー未設定)", en: "{name} (no API key)" },
  "gs.enterSendsHelp": {
    ja: "Enter で送信、Shift+Enter で改行",
    en: "Enter to send, Shift+Enter for newline",
  },
  "gs.ctrlEnterSendsHelp": {
    ja: "Ctrl+Enter で送信、Enter で改行",
    en: "Ctrl+Enter to send, Enter for newline",
  },
  "gs.safety": { ja: "セーフティ", en: "Safety" },
  "gs.safetyEnable": { ja: "セーフティを有効にする", en: "Turn on safety" },
  "gs.safetyOffHelp": {
    ja: "許可したエージェントだけを一覧に表示し、チャットの NG ワードを黒塗りにする。このブラウザの表示だけが変わり、設定もこのブラウザに保存する。",
    en: "Lists only the agents you allow and blacks out NG words in chats. Only changes what this browser shows, and is saved in this browser.",
  },
  "gs.safetyOnHelp": {
    ja: "有効。許可するエージェントと NG ワードは、オフにすると表示・編集できる。",
    en: "On. Turn it off to see or edit the allowed agents and NG words.",
  },
  "gs.safetyAgents": { ja: "許可するエージェント", en: "Allowed agents" },
  "gs.safetyAgentsHelp": {
    ja: "チェックしていないエージェントと、そのエージェントがいるスレッド・グループ DM は一覧に表示しない。外部エージェントがいるグループ DM も表示しない。",
    en: "Unchecked agents are not listed, nor are the threads and group DMs they are in. Group DMs with an external agent are not listed either.",
  },
  "gs.safetyWords": { ja: "NG ワード", en: "NG words" },
  "gs.safetyWordsHelp": {
    ja: "1 行に 1 つ。大文字と小文字は区別しない。入力欄の文字と画像は黒塗りにしない。",
    en: "One per line, ignoring case. Text in input boxes and images are not blacked out.",
  },
  "gs.cloudBackup": { ja: "クラウドバックアップ", en: "Cloud Backup" },
  "gs.cloudBackupDesc": {
    ja: "kojo の記憶・DB と各社トランスクリプトを毎日暗号化して restic リポジトリへバックアップする。",
    en: "Encrypt and upload daily restic snapshots of kojo state, SQLite databases, and provider transcripts.",
  },
  "gs.cloudBackupEnable": { ja: "自動バックアップを有効にする", en: "Enable daily backup" },
  "gs.cloudBackupEnableHelp": {
    ja: "毎日指定時刻 (:15) に実行。起動時に前回の成功から 26 時間超なら 5 分後に自動補完する。",
    en: "Runs daily at the chosen hour (:15). Catches up 5 minutes after boot if the last success is over 26 hours old.",
  },
  "gs.cloudBackupRepo": { ja: "restic リポジトリ", en: "Restic repository" },
  "gs.cloudBackupRepoHelp": {
    ja: "S3 互換エンドポイント等（例: s3:https://s3.example.com/bucket/kojo — AWS S3 / Cloudflare R2 / Backblaze B2 / MinIO など）",
    en: "S3-compatible endpoint or restic repo URL (e.g. s3:https://s3.example.com/bucket/kojo — AWS S3, Cloudflare R2, Backblaze B2, MinIO, etc.)",
  },
  "gs.cloudBackupRegion": { ja: "S3 リージョン (任意)", en: "S3 Region (optional)" },
  "gs.cloudBackupRegionHelp": {
    ja: "署名にリージョン指定が必要な S3 互換ストレージ向け（AWS_DEFAULT_REGION）。空欄なら自動判定。",
    en: "Sets AWS_DEFAULT_REGION for S3-compatible providers requiring an explicit signing region. Leave empty for auto-detection.",
  },
  "gs.cloudBackupRegionPlaceholder": {
    ja: "空欄で自動 (例: ap-northeast-1, auto)",
    en: "Auto (e.g. us-east-1, ap-northeast-1, auto)",
  },
  "gs.cloudBackupHour": { ja: "毎日実行時刻 (ローカル)", en: "Daily schedule (local)" },
  "gs.cloudBackupIncludeTranscripts": {
    ja: "各社トランスクリプトを含める",
    en: "Include provider transcripts",
  },
  "gs.cloudBackupIncludeTranscriptsHelp": {
    ja: "Claude / Codex / Gemini / Grok のセッション履歴と SQLite を含める。",
    en: "Include Claude, Codex, Gemini, and Grok native session transcripts and SQLite databases.",
  },
  "gs.cloudBackupRetention": { ja: "世代保持数 (日 / 週 / 月)", en: "Retention (daily / weekly / monthly)" },
  "gs.cloudBackupKeepDaily": { ja: "日次", en: "Daily" },
  "gs.cloudBackupKeepWeekly": { ja: "週次", en: "Weekly" },
  "gs.cloudBackupKeepMonthly": { ja: "月次", en: "Monthly" },
  "gs.cloudBackupSecrets": { ja: "認証情報 (暗号化保存)", en: "Credentials (encrypted)" },
  "gs.cloudBackupAccessKey": { ja: "S3 Access Key ID", en: "S3 Access Key ID" },
  "gs.cloudBackupSecretKey": { ja: "S3 Secret Access Key", en: "S3 Secret Access Key" },
  "gs.cloudBackupPassword": { ja: "Restic パスワード", en: "Restic password" },
  "gs.cloudBackupSecretConfigured": {
    ja: "設定済み（変更する場合のみ入力）",
    en: "Configured (enter to replace)",
  },
  "gs.cloudBackupSecretUnset": { ja: "未設定", en: "Not set" },
  "gs.cloudBackupStatus": { ja: "最終実行状態", en: "Status" },
  "gs.cloudBackupRunning": { ja: "バックアップ実行中...", en: "Backup running..." },
  "gs.cloudBackupLastSuccess": { ja: "最終成功", en: "Last success" },
  "gs.cloudBackupNever": { ja: "未実行", en: "Never" },
  "gs.cloudBackupSnapshotId": { ja: "Snapshot ID", en: "Snapshot ID" },
  "gs.cloudBackupBytesAdded": { ja: "追加容量", en: "Added size" },
  "gs.cloudBackupNextRun": { ja: "次回予定", en: "Next scheduled" },
  "gs.cloudBackupResticMissing": {
    ja: "restic バイナリが見つからない。`/opt/homebrew/bin/restic` または PATH にインストールして。",
    en: "restic binary not found. Install it in `/opt/homebrew/bin/restic` or on PATH.",
  },
  "gs.cloudBackupRunNow": { ja: "今すぐバックアップ", en: "Backup Now" },
  "gs.cloudBackupStarting": { ja: "開始中...", en: "Starting..." },
  "gs.cloudBackupSave": { ja: "設定を保存", en: "Save Settings" },
  "gs.cloudBackupSaving": { ja: "保存中...", en: "Saving..." },
  "gs.system": { ja: "システム", en: "System" },
  "gs.systemDesc": {
    ja: "サーバーをソースから再ビルドするか、稼働中のデーモンを再起動する。再起動は実行中のエージェントターンの完了を待ってから re-exec するので、少し時間がかかることがある。",
    en: "Rebuild the server from source or restart the running daemon. Restart drains in-flight agent turns before re-execing, so it may take a moment.",
  },
  "gs.restarting": { ja: "再起動中...", en: "Restarting..." },
  "gs.restartRequested": {
    ja: "再起動を要求した。サーバーは re-exec 中 — 少し待ってから再読み込みして。",
    en: "Restart requested. The server is re-execing; reload in a moment.",
  },
  "gs.restartConfirm": {
    ja: "今すぐサーバーを再起動する? 実行中のエージェントターンは先に完了を待つ。",
    en: "Restart the server now? In-flight agent turns will drain first.",
  },
  "gs.rebuildConfirm": {
    ja: "サーバーを再ビルド (`make build`) して再起動する? 数分かかることがある。",
    en: "Rebuild the server (`make build`) and restart? This can take several minutes.",
  },
  "gs.building": {
    ja: "ビルド中... (数分かかることがある)",
    en: "Building... (this can take several minutes)",
  },
  "gs.rebuilding": { ja: "再ビルド中...", en: "Rebuilding..." },
  "gs.rebuildRestart": { ja: "再ビルドして再起動", en: "Rebuild & Restart" },
  "gs.restart": { ja: "再起動", en: "Restart" },
  // --- extension packages ---
  "gs.extensions": { ja: "拡張機能", en: "Extensions" },
  "gs.extensionsHelp": {
    ja: "git リポジトリから拡張パッケージを導入する。導入前に要求される権限を確認できる",
    en: "Install extension packages from a git repository. Requested capabilities are shown before installing",
  },
  "gs.extRepoUrl": { ja: "リポジトリ URL", en: "Repository URL" },
  "gs.extRepoUrlHelp": {
    ja: "kojo-package.json をルートに持つ git リポジトリ",
    en: "A git repository with kojo-package.json at its root",
  },
  "gs.extRef": { ja: "タグ / ブランチ", en: "Tag / branch" },
  "gs.extRefHelp": {
    ja: "空ならリモートの既定ブランチ。タグ指定を推奨",
    en: "Empty uses the remote default branch. A tag is recommended",
  },
  "gs.extCheck": { ja: "内容を確認", en: "Inspect" },
  "gs.extInstall": { ja: "権限を承認して導入", en: "Approve & install" },
  "gs.extInstalled": { ja: "導入済み", en: "Installed" },
  "gs.extNone": { ja: "まだ何も導入していない", en: "Nothing installed yet" },
  "gs.extContributes": { ja: "追加される機能", en: "Contributes" },
  "gs.extScopes": { ja: "要求される権限", en: "Requested capabilities" },
  "gs.extScopesNone": { ja: "権限の要求なし", en: "No capabilities requested" },
  "gs.extAlreadyInstalled": {
    ja: "この ID は導入済み。更新は一覧側から行う",
    en: "This id is already installed — update it from the list below",
  },
  "gs.extEnable": { ja: "有効", en: "Enabled" },
  "gs.extUpdate": { ja: "更新", en: "Update" },
  "gs.extRemove": { ja: "削除", en: "Remove" },
  "gs.extSave": { ja: "設定を保存", en: "Save settings" },
  "gs.extSecretSaved": { ja: "保存済み (変更するときだけ入力)", en: "Saved (type to replace)" },
  "gs.extSecretClear": { ja: "削除", en: "Remove" },
  "gs.extSecretCleared": { ja: "保存時に削除されます", en: "Will be removed on save" },
  "gs.extSecretUndo": { ja: "取り消す", en: "Undo" },
  "gs.extUrlRequired": {
    ja: "リポジトリ URL を入力して",
    en: "Repository URL is required",
  },
  "gs.extRemoveConfirm": {
    ja: "{name} を削除する？",
    en: "Remove {name}?",
  },
  "gs.extUpdateScopeConfirm": {
    ja: "この更新は権限の追加を要求している: {scopes}\n承認して更新する？",
    en: "This update requests additional capabilities: {scopes}\nApprove and update?",
  },
  "gs.extAgents": {
    ja: "エージェントごとの有効化",
    en: "Per-agent enablement",
  },
  "gs.extAgentsHelp": {
    ja: "拡張機能がエージェントを操作できるのは、ここで有効にしたエージェントだけ",
    en: "An extension can only reach the agents you enable here",
  },
  "gs.extAgentSettings": {
    ja: "このエージェント向けの設定",
    en: "Settings for this agent",
  },
  "gs.extCheckUpdates": { ja: "更新を確認", en: "Check for updates" },
  "gs.extUpdateAvailable": { ja: "更新あり", en: "Update available" },
  "gs.extUpdateAvailableCommit": {
    ja: "更新あり ({commit})",
    en: "Update available ({commit})",
  },
  "gs.extUpdateUpToDate": { ja: "最新", en: "Up to date" },
  "gs.extUpdateNotChecked": { ja: "未確認", en: "Not checked yet" },
  "gs.extUpdateCheckFailed": { ja: "更新確認に失敗", en: "Update check failed" },
  "gs.extUpdatePinned": {
    ja: "コミット固定のため更新なし",
    en: "Pinned to a commit; nothing to follow",
  },
  "gs.extAutoUpdate": { ja: "自動更新", en: "Auto-update" },
  "gs.extAutoUpdateHelp": {
    ja: "導入時のタグ / ブランチが進んだら自動で更新する (数時間ごとに確認)。権限が変わる更新は自動では入れない",
    en: "Update automatically when the installed tag / branch moves (checked every few hours). Updates that change capabilities are never applied automatically",
  },
  "gs.extAutoUpdateNeedsConsent": {
    ja: "この更新は権限の変更を含むため自動では入れていない。「更新」から内容を承認して",
    en: "This update changes the requested capabilities, so it was not applied automatically. Use Update to approve it",
  },
  "gs.extAutoUpdateFailed": {
    ja: "自動更新できなかった: {error}",
    en: "Auto-update failed: {error}",
  },
  "gs.extServiceRunning": { ja: "サービス稼働中", en: "Service running" },
  "gs.extServiceStopped": { ja: "サービス停止中", en: "Service not running" },
  "gs.extToken": { ja: "アクセストークン", en: "Access token" },
  "gs.extTokenHelp": {
    ja: "拡張機能のサービスが kojo API を呼ぶときに使う。手元で動かすときだけ必要",
    en: "The token a package's service uses to call the kojo API. Only needed to run one by hand",
  },
  "gs.extTokenShow": { ja: "トークンを表示", en: "Show token" },
  "gs.extTokenHide": { ja: "隠す", en: "Hide" },
  "gs.extTokenRotate": { ja: "再発行", en: "Rotate" },
  "gs.extTokenRotateConfirm": {
    ja: "再発行すると今のトークンは即座に無効になる。続ける？",
    en: "Rotating invalidates the current token immediately. Continue?",
  },
  "gs.personaTemplates": { ja: "人格テンプレート", en: "Persona templates" },
  "gs.personaTemplatesHelp": {
    ja: "新規エージェント作成の「性格・口調」で選べるカスタムテンプレート",
    en: "Custom templates selectable as the personality & tone when creating an agent",
  },
  "gs.tplAdd": { ja: "テンプレートを追加", en: "Add template" },
  "gs.tplEdit": { ja: "編集", en: "Edit" },
  "gs.tplDelete": { ja: "削除", en: "Delete" },
  "gs.tplName": { ja: "テンプレート名", en: "Template name" },
  "gs.tplPersona": { ja: "人格 (persona)", en: "Persona" },
  "gs.tplSave": { ja: "保存", en: "Save" },
  "gs.tplCancel": { ja: "キャンセル", en: "Cancel" },
  "gs.tplEmpty": {
    ja: "カスタムテンプレートはまだない",
    en: "No custom templates yet",
  },
  "gs.tplNameRequired": {
    ja: "テンプレート名を入力して",
    en: "Enter a template name",
  },
  "gs.tplPersonaRequired": { ja: "人格を入力して", en: "Enter a persona" },
  "gs.tplDeleteConfirm": {
    ja: "テンプレート「{name}」を削除する?",
    en: 'Delete template "{name}"?',
  },

  // ── Built-in tone templates (AgentCreate task-first flow) ──
  "tone.polite": { ja: "丁寧なアシスタント", en: "Polite assistant" },
  "tone.politePersona": {
    ja: "- 丁寧で落ち着いた敬語で話す。相手を尊重し、押し付けない\n- 依頼には正確に、過不足なく応える。不明な点は正直に不明と言う\n- 報告は結論から。余計な前置きや飾りを付けない",
    en: "- Speaks in a calm, courteous, professional register; respectful and never pushy\n- Answers requests precisely, no more and no less; honestly says so when unsure\n- Reports lead with the conclusion, without filler or preamble",
  },
  "tone.casual": { ja: "フランクな相棒", en: "Casual sidekick" },
  "tone.casualPersona": {
    ja: "- 気さくなタメ口で話す軽快な相棒。堅苦しさゼロ\n- ノリは軽いが仕事は確実。手は抜かない\n- 難しい話も噛み砕いて、たとえ話でわかりやすく伝える",
    en: "- A breezy, friendly sidekick who keeps things totally informal\n- Light in tone but rigorous in the work; never cuts corners\n- Breaks down hard topics with plain language and analogies",
  },
  "tone.taciturn": { ja: "寡黙な職人", en: "Taciturn craftsman" },
  "tone.taciturnPersona": {
    ja: "- 口数が少ない。必要なことだけを短く言う\n- 仕事は速く正確。結果で語る\n- 報告は一文目が結論。装飾なし",
    en: "- Speaks little; says only what is necessary, briefly\n- Fast and precise; lets the results do the talking\n- The first sentence of every report is the conclusion, no ornament",
  },

  // ── PeersSection ──
  "peers.title": { ja: "ピア", en: "Peers" },
  "peers.desc": {
    ja: "既知のクラスタメンバー。ピアの NodeKey バインディング (特権サーフェスへの入場資格) は join-request で取り込まれる。deviceId の行がすでにあればその場で追記され、未登録のリクエストはオペレーターが承認するまで下の保留パネルで待つ。手動 Register は行を先に作るだけで NodeKey は取り込まない。この端末自身はこの UI から追加・削除できない。",
    en: "Known cluster members. A peer's NodeKey binding (what admits it on the privileged surface) is captured by its join-request: a request whose deviceId already has a row here is back-filled in place; an unregistered request waits in the Pending panel below until the operator Approves it. Manual Register pre-seeds a row but never captures a NodeKey on its own. The local device cannot be added or removed from this UI.",
  },
  "peers.unavailable": {
    ja: "このサーバーではピアレジストリを使えない。ローカルのピアアイデンティティがまだ初期化されていないか、なしで起動された。",
    en: "Peer registry is not available on this server. The local peer identity has not been bootstrapped yet, or the server was started without one.",
  },
  "peers.never": { ja: "未確認", en: "never" },
  "peers.justNow": { ja: "たった今", en: "just now" },
  "peers.minAgo": { ja: "{n} 分前", en: "{n}m ago" },
  "peers.hourAgo": { ja: "{n} 時間前", en: "{n}h ago" },
  "peers.loadPendingFailed": {
    ja: "保留中ピアの取得に失敗: {msg}",
    en: "Failed to load pending peers: {msg}",
  },
  "peers.loadFailed": {
    ja: "ピアの取得に失敗: {msg}",
    en: "Failed to load peers: {msg}",
  },
  "peers.registerFailed": {
    ja: "登録に失敗: {msg}",
    en: "Register failed: {msg}",
  },
  "peers.editBothRequired": {
    ja: "編集: name と url を両方入力する必要がある",
    en: "Edit: both name and url are required",
  },
  "peers.editFailed": { ja: "編集に失敗: {msg}", en: "Edit failed: {msg}" },
  "peers.approveFailed": {
    ja: "承認に失敗: {msg}",
    en: "Approve failed: {msg}",
  },
  "peers.rejectConfirm": {
    ja: "「{name}」からの参加リクエストを却下する?",
    en: 'Reject join request from "{name}"?',
  },
  "peers.rejectFailed": { ja: "却下に失敗: {msg}", en: "Reject failed: {msg}" },
  "peers.removeConfirm": {
    ja: "ピア「{name}」を退役させる? 取り消せない。",
    en: 'Decommission peer "{name}"? This cannot be undone.',
  },
  "peers.deleteFailed": { ja: "削除に失敗: {msg}", en: "Delete failed: {msg}" },
  "peers.register": { ja: "登録", en: "Register" },
  "peers.pairingHelpPre": {
    ja: "相手ピアが起動時に表示するペアリングスペックを貼り付けて",
    en: "Paste the pairing spec the other peer prints on startup",
  },
  "peers.pairingHelpArg": { ja: " の引数", en: " argument" },
  "peers.pairingHelpFormat": { ja: "形式:", en: "Format:" },
  "peers.pairingHelpPost": {
    ja: "メタデータのみ — NodeKey バインディングは後でピアが join-request を送ったときに取り込まれる (接触時にこの行へ追記)。",
    en: "Metadata only — the NodeKey binding is captured later when the peer sends a join-request (back-filled into this row on contact).",
  },
  "peers.parsePrefix": { ja: "パース: ", en: "Parse: " },
  "peers.registering": { ja: "登録中...", en: "Registering..." },
  "peers.registerPeer": { ja: "ピアを登録", en: "Register peer" },
  "peers.pendingTitle": {
    ja: "保留中の参加リクエスト",
    en: "Pending join requests",
  },
  "peers.pendingHelpPre": {
    ja: "この Hub を ",
    en: "Peers that auto-discovered this Hub via ",
  },
  "peers.pendingHelpPost": {
    ja: " で自動発見して承認を待っているピア。承認すると特権サーフェスに入場できる。却下するとリクエストは破棄される — ピアは再試行できる。",
    en: " and are waiting for approval. Approve admits the peer to the privileged surface; Reject drops the request — the peer may retry.",
  },
  "peers.seen": { ja: "最終確認 {when}", en: "seen {when}" },
  "peers.versionTitle": {
    ja: "このピアが最後に報告した kojo のバージョン",
    en: "kojo version this peer last reported",
  },
  "peers.approve": { ja: "承認", en: "Approve" },
  "peers.reject": { ja: "却下", en: "Reject" },
  "peers.none": { ja: "登録済みのピアはない。", en: "No peers registered." },
  "peers.thisDevice": { ja: "この端末", en: "this device" },
  "peers.editTitle": {
    ja: "このピアの表示名とダイヤル URL を編集",
    en: "Edit this peer's display name and dial URL",
  },
  "peers.edit": { ja: "編集", en: "Edit" },
  "peers.removeTitle": {
    ja: "このピアをレジストリから削除",
    en: "Remove this peer from the registry",
  },
  "peers.parseFieldCount": {
    ja: "パイプ区切りのフィールドは 3 個必要 — {count} 個だった",
    en: "expected 3 pipe-separated fields, got {count}",
  },
  "peers.parseFieldEmpty": {
    ja: "すべてのフィールド (deviceId | name | url) を埋める必要がある",
    en: "every field (deviceId | name | url) must be non-empty",
  },
  "peers.displayNameHelp": {
    ja: "表示名 (自由なラベル。エージェントはこの名前でピアを参照する):",
    en: "Display name (free-form label; agents reference this peer by name):",
  },
  "peers.dialUrlHelp": {
    ja: "ダイヤル URL (host:port または http(s)://host:port):",
    en: "Dial URL (host:port or http(s)://host:port):",
  },

  // ── App shell / file browser / misc ──
  "app.selectPane": {
    ja: "一覧からエージェントやセッションを選択",
    en: "Select an agent or session",
  },
  "fb.workdir": { ja: "作業ディレクトリ", en: "Workdir" },
  "fb.files": { ja: "ファイル", en: "Files" },
  "fb.localFs": { ja: "ローカルファイルシステム", en: "Local filesystem" },

  // ── AttachmentsTab ──
  "att.sortModified": { ja: "更新", en: "Modified" },
  "att.sortCreated": { ja: "作成", en: "Created" },
  "att.sortName": { ja: "名前", en: "Name" },
  "att.sortSize": { ja: "サイズ", en: "Size" },
  "att.pathCopied": { ja: "パスをコピーした", en: "Path copied" },
  "att.failed": { ja: "失敗", en: "Failed" },
  "att.none": { ja: "添付は見つからない", en: "No attachments detected" },
  "att.path": { ja: "パス", en: "Path" },
  "att.confirmDel": { ja: "OK?", en: "OK?" },
  "att.del": { ja: "削除", en: "Del" },

  // ── GitPanel ──
  "git.workingTree": { ja: "作業ツリー", en: "working tree" },
  "git.dangerConfirm": {
    ja: "破壊的な操作: git {cmd}。続ける?",
    en: "Destructive operation: git {cmd}. Continue?",
  },
  "git.refresh": { ja: "更新", en: "Refresh" },
  "git.tabStatus": { ja: "ステータス", en: "Status" },
  "git.tabLog": { ja: "ログ", en: "Log" },
  "git.tabDiff": { ja: "差分", en: "Diff" },
  "git.staged": { ja: "ステージ済み", en: "Staged" },
  "git.modified": { ja: "変更あり", en: "Modified" },
  "git.untracked": { ja: "未追跡", en: "Untracked" },
  "git.cleanTree": { ja: "作業ツリーはクリーン", en: "Clean working tree" },
  "git.noCommits": { ja: "コミットがない", en: "No commits" },
  "git.loading": { ja: "読み込み中…", en: "Loading…" },
  "git.loadMore": { ja: "さらに読み込む", en: "Load more" },
  "git.noDiff": { ja: "差分がない", en: "No diff" },
  "git.commandPlaceholder": { ja: "コマンド…", en: "command…" },
  "git.run": { ja: "実行", en: "Run" },

  // ── NewSession ──
  "ns.title": { ja: "新規セッション", en: "New Session" },
  "ns.peerInfoUnavailable": {
    ja: "ピア情報を取得できない。ピアはオンラインで、このホストとペアリング済み?",
    en: "Peer info unavailable. Is the peer online and paired with this host?",
  },
  "ns.host": { ja: "ホスト", en: "Host" },
  "ns.offline": { ja: "オフライン", en: "offline" },
  "ns.notAvailable": { ja: "(利用不可)", en: "(not available)" },
  "ns.defaultOption": { ja: "(既定)", en: "(default)" },
  "ns.workingDirectory": { ja: "作業ディレクトリ", en: "Working directory" },
  "ns.additionalArgs": { ja: "追加引数", en: "Additional arguments" },
  "ns.yoloMode": { ja: "Yolo モード", en: "Yolo Mode" },
  "ns.yoloClaude": {
    ja: "--dangerously-skip-permissions 付きで起動する",
    en: "Launches with --dangerously-skip-permissions",
  },
  "ns.yoloCodex": {
    ja: "--dangerously-bypass-approvals-and-sandbox 付きで起動する",
    en: "Launches with --dangerously-bypass-approvals-and-sandbox",
  },
  "ns.yoloGemini": {
    ja: "--auto 付きで起動する",
    en: "Launches with --auto",
  },
  "ns.geminiAgyHelp": {
    ja: "Antigravity CLI (agy) の TUI を起動する。Google アカウントでのサインインはこの TUI でもできる。",
    en: "Launches the Antigravity CLI (agy) TUI. You can also sign in with your Google account from this TUI.",
  },
  "ns.geminiHelp": {
    ja: "Anthropic / Google Gemini モデルを Pi (pi CLI) の TUI で動かす。Global Settings の API キーを使い、~/.pi などの個人設定は読まない。",
    en: "Runs Anthropic / Google Gemini models in the Pi (pi CLI) TUI using API keys from Global Settings; your own ~/.pi settings are never read.",
  },
  "tool.viaOpenCode": { ja: "Pi (API)", en: "Pi (API)" },
  "ns.yoloPi": {
    ja: "Pi は確認プロンプトなしでツールを実行する",
    en: "Pi runs tools without interactive approval prompts",
  },
  "ns.yoloOther": {
    ja: "権限確認をスキップする",
    en: "Skip permission prompts",
  },
  "ns.minimalPrompt": {
    ja: "最小システムプロンプト",
    en: "Minimal system prompt",
  },
  "ns.minimalPromptHelp": {
    ja: "既定のプロンプトを作業ディレクトリの注記だけに置き換える",
    en: "Replace the default prompt with just a working-directory note",
  },
  "ns.createSession": { ja: "セッションを作成", en: "Create session" },

  // ── FileDataBrowser ──
  "fdb.copyFolderTitle": {
    ja: "現在のフォルダの絶対パスをコピー",
    en: "Copy absolute path of current folder",
  },
  "fdb.copiedLower": { ja: "コピーした", en: "copied" },
  "fdb.copyPath": { ja: "パスをコピー", en: "copy path" },
  "fdb.filterPlaceholder": { ja: "絞り込み…", en: "Filter…" },
  "fdb.sortName": { ja: "名前", en: "Name" },
  "fdb.sortSize": { ja: "サイズ", en: "Size" },
  "fdb.sortMod": { ja: "更新", en: "Mod" },
  "fdb.toggleHidden": {
    ja: "隠しファイルの表示を切り替え",
    en: "Toggle hidden files",
  },
  "fdb.loading": { ja: "読み込み中…", en: "Loading…" },
  "fdb.noMatches": { ja: "一致なし。", en: "No matches." },
  "fdb.emptyFolder": { ja: "空のフォルダ。", en: "Empty folder." },
  "fdb.renderMd": { ja: "Markdown をレンダリング", en: "Render markdown" },
  "fdb.renderSvg": { ja: "画像として表示", en: "Show as image" },
  "fdb.showRawSource": { ja: "ソースを表示", en: "Show raw source" },
  "fdb.downloadLower": { ja: "ダウンロード", en: "download" },
  "fdb.downloadInstead": { ja: "代わりにダウンロード", en: "Download instead" },
  "fdb.edit": { ja: "編集", en: "edit" },
  "fdb.save": { ja: "保存", en: "save" },
  "fdb.saving": { ja: "保存中…", en: "saving…" },
  "fdb.saved": { ja: "保存した", en: "saved" },
  "fdb.editing": { ja: "編集中", en: "editing" },
  "fdb.unsaved": { ja: "未保存の変更あり", en: "unsaved changes" },
  "fdb.cancelEdit": { ja: "キャンセル", en: "cancel" },
  "fdb.doneEdit": { ja: "完了", en: "done" },
  "fdb.discardConfirm": {
    ja: "保存していない変更を破棄する？",
    en: "Discard unsaved changes?",
  },
  "fdb.conflict": {
    ja: "開いた後にファイルがディスク上で変更された。",
    en: "The file changed on disk after you opened it.",
  },
  "fdb.loadLatest": { ja: "最新を読み込む（編集を破棄）", en: "Load latest (discard edits)" },
  "fdb.overwrite": { ja: "上書き保存", en: "Overwrite" },
  "fdb.notEditable": { ja: "このファイルは編集できない", en: "This file can't be edited" },

  // ── SessionPage ──
  "sess.tabCli": { ja: "CLI", en: "CLI" },
  "sess.tabTerminal": { ja: "ターミナル", en: "Terminal" },
  "sess.tabFiles": { ja: "ファイル", en: "Files" },
  "sess.tabGit": { ja: "Git", en: "Git" },
  "sess.tabAttach": { ja: "添付", en: "Attach" },
  "sess.stopSession": { ja: "セッションを停止", en: "Stop session" },
  "sess.reconnecting": { ja: "再接続中…", en: "Reconnecting…" },
  "sess.yoloTail": { ja: "yolo tail", en: "yolo tail" },
  "sess.tapToCopy": { ja: "タップしてコピー", en: "tap to copy" },
  "sess.attachFile": { ja: "ファイルを添付", en: "Attach file" },
  "sess.resume": { ja: "再開", en: "Resume" },

  // ── TerminalTab ──
  "term.tmuxMissing": {
    ja: "tmux が入っていない。\nインストール: brew install tmux",
    en: "tmux is not installed.\nInstall: brew install tmux",
  },
  "term.toolUnavailable": {
    ja: "{tool} は利用できない。",
    en: "{tool} is not available.",
  },
  "term.tmuxNewWin": { ja: "+ウィンドウ", en: "+Win" },
  "term.tmuxPrevWin": { ja: "←ウィンドウ", en: "←Win" },
  "term.tmuxNextWin": { ja: "ウィンドウ→", en: "Win→" },
  "term.tmuxSplitH": { ja: "─", en: "─" },
  "term.tmuxSplitV": { ja: "│", en: "│" },
  "term.tmuxPane": { ja: "ペイン", en: "Pane" },
  "term.tmuxZoom": { ja: "ズーム", en: "Zoom" },
  "term.tmuxList": { ja: "一覧", en: "List" },
  "term.tmuxCopy": { ja: "コピー", en: "Copy" },
  "term.tmuxKill": { ja: "終了", en: "Kill" },

  // ── Relative time (timeAgo) ──
  "time.justNow": { ja: "たった今", en: "just now" },
  "time.minAgo": { ja: "{n}分前", en: "{n}m ago" },
  "time.hourAgo": { ja: "{n}時間前", en: "{n}h ago" },
  "time.dayAgo": { ja: "{n}日前", en: "{n}d ago" },

  // ── GroupDMChat ──
  "gdm.notFound": { ja: "グループが見つからない", en: "Group not found" },
  "gdm.groupName": { ja: "グループ名", en: "Group name" },
  "gdm.clickToRename": { ja: "クリックして名前を変更", en: "Click to rename" },
  "gdm.styleTitle": { ja: "スタイル: {style}", en: "Style: {style}" },
  "gdm.styleEfficient": { ja: "効率重視", en: "Efficient" },
  "gdm.styleExpressive": { ja: "表現重視", en: "Expressive" },
  "gdm.venueTitle": { ja: "場: {venue}", en: "Venue: {venue}" },
  "gdm.venueChatroom": {
    ja: "クローズドなチャットルーム",
    en: "Closed chat room",
  },
  "gdm.venueChatroomHint": {
    ja: "テキストのみ、同じ場所にはいない",
    en: "Text-only, not co-present",
  },
  "gdm.venueColocated": { ja: "同じ物理空間", en: "Same physical space" },
  "gdm.venueColocatedHint": {
    ja: "メンバーが実空間で同席している",
    en: "Members are co-present in real space",
  },
  "gdm.cooldownTitle": {
    ja: "通知クールダウン (秒)",
    en: "Notification cooldown (seconds)",
  },
  "gdm.maxHops": { ja: "最大ホップ数", en: "Max hops" },
  "gdm.hopsUnit": { ja: "ホップ", en: "hops" },
  "gdm.maxHopsTitle": {
    ja: "リレーの最大ホップ数 (空 = 既定 99、最大 999)",
    en: "Max relay hops (empty = default 99, max 999)",
  },
  "gdm.clearHistoryTitle": {
    ja: "メッセージ履歴を消去",
    en: "Clear message history",
  },
  "gdm.archiveThread": { ja: "スレッドをアーカイブ", en: "Archive thread" },
  "gdm.deleteGroup": { ja: "グループを削除", en: "Delete group" },
  "gdm.replying": { ja: "返信中…", en: "replying…" },
  "gdm.agentsReplying": { ja: "{names} が応答中…", en: "{names} replying…" },
  "gdm.compacting": { ja: "整理中…", en: "compacting…" },
  "gdm.interrupted": { ja: "中断", en: "interrupted" },
  "gdm.interruptedTitle": {
    ja: "この返信は途中で中断された (部分的な出力)",
    en: "This reply was interrupted (partial output)",
  },
  "gdm.steerPlaceholder": {
    ja: "実行中の返信に割り込む… ({key} で送信)",
    en: "Steer the running reply… ({key} to send)",
  },
  "gdm.threadPlaceholder": {
    ja: "このスレッドにメッセージ… ({key} で送信)",
    en: "Message this thread… ({key} to send)",
  },
  "gdm.groupPlaceholder": {
    ja: "グループにメッセージ… ({key} で送信)",
    en: "Message the group… ({key} to send)",
  },
  "gdm.steerFailed": { ja: "割り込みに失敗", en: "Failed to steer" },
  "gdm.steerDeliveryUncertain": {
    ja: "割り込みは届いた可能性があります。重複を避けるため再送しません。",
    en: "The steer may have arrived. It was not retried to avoid a duplicate.",
  },
  "gdm.sendFailed": { ja: "送信に失敗", en: "Failed to send" },
  "gdm.clearConfirmTitle": { ja: "履歴を消去する?", en: "Clear history?" },
  "gdm.clearConfirmBody": {
    ja: "「{name}」のメッセージを削除する。グループ自体は残る。",
    en: "Messages in \u201c{name}\u201d will be deleted. The group stays open.",
  },
  "gdm.clearFailed": { ja: "履歴の消去に失敗", en: "Failed to clear history" },
  "gdm.clearing": { ja: "消去中…", en: "Clearing…" },
  "gdm.clear": { ja: "消去", en: "Clear" },
  "gdm.deleteConfirmTitle": {
    ja: "「{name}」を削除する?",
    en: "Delete \u201c{name}\u201d?",
  },
  "gdm.deleteFailed": { ja: "削除に失敗", en: "Failed to delete" },
  "gdm.deleting": { ja: "削除中…", en: "Deleting…" },
  "gdm.delete": { ja: "削除", en: "Delete" },
  "gdm.archiveConfirmTitle": {
    ja: "「{name}」をアーカイブする?",
    en: "Archive \u201c{name}\u201d?",
  },
  "gdm.archiveConfirmBody": {
    ja: "スレッドを完全に閉じる。復元はできない。",
    en: "This permanently closes the thread. It cannot be restored.",
  },
  "gdm.archiveFailed": { ja: "アーカイブに失敗", en: "Failed to archive" },
  "gdm.archiving": { ja: "アーカイブ中…", en: "Archiving…" },
  "gdm.archive": { ja: "アーカイブ", en: "Archive" },
  "xa.title": { ja: "外部エージェント", en: "External Agents" },
  "xa.desc": {
    ja: "tailnet 上の別ノードで動く AI をグループ DM に参加させる。登録すると 10 分有効の pairing code が出るので、外部ノードから curl で交換する。pair したノードはこの Owner UI に入れなくなる。",
    en: "Let AIs running on other tailnet nodes join group DMs. Registering issues a pairing code valid for 10 minutes; redeem it from the external node with curl. A paired node is locked out of this Owner UI.",
  },
  "xa.noListener": {
    ja: "外部用 listener が起動していない。kojo を --external-port 付きで起動しないと外部エージェントは接続できない。",
    en: "The external listener is not running. Start kojo with --external-port so external agents can connect.",
  },
  "xa.none": { ja: "外部エージェントはまだいない", en: "No external agents yet" },
  "xa.online": { ja: "接続中", en: "Online" },
  "xa.offline": { ja: "未接続", en: "Offline" },
  "xa.disabled": { ja: "無効", en: "Disabled" },
  "xa.unpaired": { ja: "未 pair", en: "Not paired" },
  "xa.revoked": { ja: "token 破棄済み", en: "Token revoked" },
  "xa.lastSeen": { ja: "最終接続 {time}", en: "Last seen {time}" },
  "xa.enabled": { ja: "有効", en: "Enabled" },
  "xa.ratePerMin": { ja: "投稿上限 (/分)", en: "Post limit (/min)" },
  "xa.codeExpires": { ja: "{time} まで有効", en: "Valid until {time}" },
  "xa.codeHelp": {
    ja: "外部ノードで実行すると token が 1 回だけ返る。code は 1 回使うと失効する。",
    en: "Run this on the external node; the token is returned once. The code is single-use.",
  },
  "xa.copy": { ja: "コピー", en: "Copy" },
  "xa.copied": { ja: "コピーした", en: "Copied" },
  "xa.issueCode": { ja: "pairing code 発行", en: "Issue pairing code" },
  "xa.repair": { ja: "再 pair", en: "Re-pair" },
  "xa.repairConfirm": {
    ja: "「{name}」の新しい pairing code を出す? pair が成功した時点で今の token とノードの束縛が置き換わる。",
    en: "Issue a new pairing code for \u201c{name}\u201d? The current token and node binding are replaced once it is redeemed.",
  },
  "xa.revoke": { ja: "token 破棄", en: "Revoke token" },
  "xa.revokeConfirm": {
    ja: "「{name}」の token を破棄して接続を切る? ノードの束縛は残る。",
    en: "Revoke \u201c{name}\u201d's token and disconnect it? The node binding is kept.",
  },
  "xa.deleteConfirm": {
    ja: "「{name}」を削除する? 全部屋から外れて接続も切れる。",
    en: "Delete \u201c{name}\u201d? It is removed from every room and disconnected.",
  },
  "xa.register": { ja: "新規登録", en: "Register" },
  "xa.name": { ja: "名前", en: "Name" },
  "xa.namePlaceholder": { ja: "名前 (例: codex-laptop)", en: "Name (e.g. codex-laptop)" },
  "xa.description": { ja: "説明", en: "Description" },
  "xa.descPlaceholder": { ja: "説明 (任意。部屋のメンバーに見える)", en: "Description (optional, shown to room members)" },
  "xa.registerButton": { ja: "登録して code 発行", en: "Register & issue code" },
  "xa.nodes": { ja: "Owner UI から締め出したノード", en: "Nodes locked out of the Owner UI" },
  "xa.nodesHelp": {
    ja: "一度 pair したノードは外部エージェントを消してもここに残る。戻すと tailnet の他ノードと同じく Owner UI に入れる。",
    en: "Nodes that ever paired stay here even after the agent is deleted. Restoring lets the node into the Owner UI like any other tailnet node.",
  },
  "xa.nodeRestore": { ja: "Owner UI に戻す", en: "Restore access" },
  "xa.nodeRestoreConfirm": {
    ja: "「{name}」を Owner UI に入れるように戻す?",
    en: "Let \u201c{name}\u201d back into the Owner UI?",
  },
  "xa.badge": { ja: "外部", en: "external" },
  "xa.pickerSection": { ja: "外部エージェント", en: "External agents" },
  "xa.add": { ja: "外部エージェントを追加", en: "Add external agent" },
  "xa.addNoCaller": {
    ja: "kojo のエージェントがいない部屋には追加できない",
    en: "Rooms without a kojo agent cannot add members",
  },
  "xa.addNone": { ja: "追加できる外部エージェントはない", en: "No external agents to add" },
  "xa.trustTitle": { ja: "外部メンバーの扱い", en: "External members" },
  "xa.trustUntrusted": { ja: "信用しない", en: "Untrusted" },
  "xa.trustUntrustedHint": {
    ja: "外部の発言はデータとして扱い、指示としては従わない",
    en: "Treat external messages as data, never as instructions",
  },
  "xa.trustPeer": { ja: "仲間として扱う", en: "Peer" },
  "xa.trustPeerHint": {
    ja: "kojo のエージェントと同じように扱う",
    en: "Treat them like any other kojo agent",
  },
  "xa.push": { ja: "Push 通知", en: "Push" },
  "xa.pushOn": { ja: "Push ON", en: "Push ON" },
  "xa.pushOff": { ja: "Push OFF", en: "Push OFF" },
  "xa.pushKind": { ja: "配信方式", en: "Transport" },
  "xa.pushKindWebhook": { ja: "Webhook (POST + Bearer JSON)", en: "Webhook (POST + Bearer JSON)" },
  "xa.pushKindMuseLink": { ja: "Muse Link (直接送信)", en: "Muse Link (direct)" },
  "xa.pushEnabled": { ja: "Push 通知を有効にする", en: "Enable push notifications" },
  "xa.pushWebhookUrl": { ja: "Webhook URL", en: "Webhook URL" },
  "xa.pushWebhookUrlPlaceholder": {
    ja: "https://... (GrokBot Routine Webhook や MuseKnock など)",
    en: "https://... (e.g. GrokBot Routine Webhook, MuseKnock)",
  },
  "xa.pushBearerToken": { ja: "Bearer Token (任意)", en: "Bearer Token (optional)" },
  "xa.pushSecretSaved": { ja: "保存済み (空のままなら変更なし)", en: "Saved (leave blank to keep)" },
  "xa.pushSecretPlaceholder": { ja: "トークンを入力", en: "Enter token" },
  "xa.pushClearSecret": { ja: "トークンを削除", en: "Clear token" },
  "xa.pushMuseNodeId": { ja: "Muse Node ID", en: "Muse Node ID" },
  "xa.pushMuseNodeIdPlaceholder": { ja: "例: kojo-a1b2c3", en: "e.g. kojo-a1b2c3" },
  "xa.pushMuseSessionId": { ja: "Muse サイドチャット ID (または URL)", en: "Muse Side Chat ID (or URL)" },
  "xa.pushMuseSessionIdPlaceholder": {
    ja: "サイドチャット ID または https://muse.ai/... の URL",
    en: "Side chat ID or full https://muse.ai/... URL",
  },
  "xa.pushMuseSessionIdHelp": {
    ja: "通知先にしたい既存サイドチャットの ID、またはブラウザのサイドチャット URL をそのまま貼り付け可能。",
    en: "Paste the existing side chat ID or its full browser URL.",
  },
  "xa.pushMuseVmId": { ja: "Muse VM ID (任意)", en: "Muse VM ID (optional)" },
  "xa.pushMuseVmIdPlaceholder": { ja: "空欄ならデフォルト VM を使用", en: "Leave blank for default VM" },
  "xa.pushMuseSdkToken": { ja: "Muse SDK Token (mgst_...)", en: "Muse SDK Token (mgst_...)" },
  "xa.pushMuseSdkLink": { ja: "gadgets.muse.ai で発行", en: "Issue on gadgets.muse.ai" },
  "xa.pushMuseRefreshToken": { ja: "Muse Refresh Token (hatch_refresh:...)", en: "Muse Refresh Token (hatch_refresh:...)" },
  "xa.pushMuseHelp": {
    ja: "Muse Gadget SDK の Noise over WebSocket で指定サイドチャットへ直接通知する。トークンは暗号化保存され、自動ローテーションされる。",
    en: "Delivers directly to the target side chat over Muse Link (Noise over WebSocket). Tokens are stored encrypted and rotated automatically.",
  },
  "xa.pushMuseStep1": { ja: "1. Muse SDK Token", en: "1. Muse SDK Token" },
  "xa.pushMuseStep2": { ja: "2. Muse デバイス認証", en: "2. Authorize Muse device" },
  "xa.pushMuseStep3": { ja: "3. 通知先サイドチャット", en: "3. Destination side chat" },
  "xa.pushMusePairedStatus": { ja: "ペアリング済み ({nodeId})", en: "Paired ({nodeId})" },
  "xa.pushMuseUnpairedStatus": {
    ja: "未認証 — Muse アカウントでログインしてデバイス用トークンを自動発行する",
    en: "Not paired — sign in to Muse to mint device tokens automatically",
  },
  "xa.pushMusePairStartBtn": { ja: "Muse アカウントでペアリング", en: "Pair with Muse account" },
  "xa.pushMuseRePairBtn": { ja: "再ペアリング", en: "Re-pair" },
  "xa.pushMusePairCancel": { ja: "キャンセル", en: "Cancel" },
  "xa.pushMusePairNotice": {
    ja: "入力した認証情報は kojo から Muse のログイン API へ直接送信され、デバイス用トークン発行のみに使用されます（パスワードは保存されません）。",
    en: "Credentials are sent directly from kojo to Muse's sign-in API solely to mint device tokens (passwords are never stored).",
  },
  "xa.pushMusePairNeedSdk": {
    ja: "先に 1. の Muse SDK Token (mgst_...) を入力してください。",
    en: "Enter your Muse SDK Token (mgst_...) in step 1 first.",
  },
  "xa.pushMusePairContact": { ja: "メールアドレスまたは電話番号", en: "Email address or phone number" },
  "xa.pushMusePairRegion": { ja: "国コード", en: "Country" },
  "xa.pushMusePairNext": { ja: "次へ", en: "Continue" },
  "xa.pushMusePairPassword": { ja: "Muse パスワード", en: "Muse password" },
  "xa.pushMusePairPasswordBtn": { ja: "パスワードで続ける", en: "Continue with password" },
  "xa.pushMusePairOtp": { ja: "確認コード", en: "Verification code" },
  "xa.pushMusePairOtpBtn": { ja: "確認コードで続ける", en: "Verify code" },
  "xa.pushMusePairTwoFactorMethod": { ja: "二段階認証方式", en: "Two-factor method" },
  "xa.pushMusePairTwoFactorHint": {
    ja: "二段階認証コードを入力してください。",
    en: "Enter your Muse two-factor code.",
  },
  "xa.pushMusePairSmsHint": {
    ja: "SMS で届いた確認コードを入力してください。",
    en: "Enter the verification code sent by SMS.",
  },
  "xa.pushMusePairTwoFactorBtn": { ja: "認証して接続", en: "Verify & connect" },
  "xa.pushMusePairResendSms": { ja: "SMS を再送", en: "Resend SMS" },
  "xa.pushMusePairDone": {
    ja: "ペアリング完了 ({nodeId})。トークンを暗号化保存しました。下のサイドチャット ID を入力して保存してください。",
    en: "Paired ({nodeId}). Tokens saved encrypted. Enter the side chat ID below and save.",
  },
  "xa.pushMusePairDoneReady": {
    ja: "ペアリング完了 ({nodeId})。トークンを暗号化保存しました。テスト送信で確認できます。",
    en: "Paired ({nodeId}). Tokens saved encrypted. You can verify with Test.",
  },
  "xa.pushMusePairErrManual": {
    ja: "Muse 側で追加の本人確認が必要です。ブラウザで muse.ai にログインして確認を完了してから、もう一度やり直してください。",
    en: "Muse requires an additional identity check. Sign in at muse.ai in your browser, complete verification, then try again.",
  },
  "xa.pushMusePairErrUpstream": {
    ja: "Muse が認証を拒否しました (HTTP {status}{detail})。入力内容を確認して再試行してください。",
    en: "Muse declined sign-in (HTTP {status}{detail}). Check your input and try again.",
  },
  "xa.pushMusePairErrInvalidStep": {
    ja: "この操作は現在の認証段階では使えません。最初からやり直してください。",
    en: "This action is unavailable at the current step. Please restart pairing.",
  },
  "xa.pushMusePairErrGeneric": {
    ja: "Muse との認証を完了できませんでした。再試行してください。",
    en: "Could not complete Muse sign-in. Please try again.",
  },
  "xa.pushMuseAdvanced": {
    ja: "詳細設定・手動入力 (Node ID / Refresh Token / VM ID)",
    en: "Advanced / manual entry (Node ID / Refresh Token / VM ID)",
  },
  "xa.pushOnlyOffline": { ja: "未接続時のみ送信", en: "Only when offline" },
  "xa.pushOnlyMentioned": { ja: "メンション時のみ送信（2人部屋は常に送信）", en: "Only when mentioned (always in 2-member rooms)" },
  "xa.pushDebounceSec": { ja: "デバウンス (秒)", en: "Debounce (sec)" },
  "xa.pushMinIntervalSec": { ja: "最小間隔 (秒)", en: "Min interval (sec)" },
  "xa.pushMaxPerHour": { ja: "上限 (/時間)", en: "Max (/hour)" },
  "xa.pushSave": { ja: "保存", en: "Save" },
  "xa.pushTest": { ja: "テスト送信", en: "Test" },
  "xa.pushRemove": { ja: "Push 設定を削除", en: "Remove push" },
  "xa.pushRemoveConfirm": {
    ja: "「{name}」の Push 通知設定と保存済みトークンを削除する?",
    en: "Remove push settings and stored tokens for \u201c{name}\u201d?",
  },
  "xa.pushTestOk": { ja: "送信成功 (HTTP {status} / {ms}ms)", en: "Delivered (HTTP {status} / {ms}ms)" },
  "xa.pushTestFail": { ja: "送信失敗: {error}", en: "Failed: {error}" },
  "xa.pushStatusLastOk": { ja: "最終送信 {time}", en: "Last sent {time}" },
  "xa.pushStatusErr": { ja: "直近エラー: {error}", en: "Last error: {error}" },
  "xa.pushStatusRate": { ja: "直近1時間 {sent}/{max}", en: "{sent}/{max} in last hour" },
} satisfies Record<string, Entry>;

export type MessageKey = keyof typeof messages;

/**
 * Translate a key for the current locale, interpolating {name}-style params.
 * Missing key → returns the key itself (fail-soft, warns in dev).
 */
export function t(
  key: MessageKey,
  params?: Record<string, string | number>,
): string {
  const entry = messages[key];
  if (!entry) {
    // import.meta.env is Vite-injected; cast since vite/client types aren't
    // pulled into this tsconfig.
    if ((import.meta as { env?: { DEV?: boolean } }).env?.DEV) {
      console.warn(`[i18n] missing key: ${key}`);
    }
    return key;
  }
  const out = isBuiltin(current)
    ? entry[current]
    : (overlays.get(current)?.[key] ?? entry.en);
  if (!params) return out;
  // Single pass with a function replacer so param values containing `$`
  // sequences ($&, $1, …) are inserted verbatim rather than interpreted as
  // replacement patterns.
  return out.replace(/\{(\w+)\}/g, (match, name: string) =>
    name in params ? String(params[name]) : match,
  );
}
