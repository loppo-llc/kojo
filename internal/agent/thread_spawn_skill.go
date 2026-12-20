package agent

import (
	"log/slog"
	"runtime"
)

const threadSpawnSkillDirName = "kojo-spawn-thread"

const threadSpawnSkillHeader = `---
name: kojo-spawn-thread
description: Move a piece of work out of the current conversation into a new thread (a new WebUI thread or a new Slack thread), where it runs on its own from a brief you write. Use ONLY when the user explicitly asks for the work to be done in a separate thread (e.g. "別スレでやって", "move this to a new thread"). Never use it on your own initiative, and never from a thread that was itself spawned.
allowed-tools: Bash(curl:*), Bash(mktemp:*), Bash(cat:*), Bash(rm:*)
---

kojo creates a new conversation on the same surface as this one (main chat or WebUI thread → a new WebUI thread; Slack thread → a new Slack thread in the same channel), marks it as branched from this conversation, and starts a turn there with your brief. This conversation stays free for the user's other requests.

The new conversation starts with no memory of this one beyond your brief and a pointer to this conversation's history, so the brief must stand on its own.

`

const threadSpawnSkillFields = "## Request fields\n\n" +
	"- `title` (required): a short name for the new thread, at most 80 characters, one line.\n" +
	"- `brief` (required): everything the new thread needs to do the work, at most 8000 characters: the goal, what is already decided or done, relevant paths/branches/URLs, constraints, and what to report back. Escape `\"`, `\\` and newlines (`\\n`) as JSON requires.\n\n"

const threadSpawnSkillAfter = "## After the response\n\n" +
	"- HTTP 201: the thread exists and its first turn has started. Tell the user in one or two lines that the work moved there, including for Slack the `url` (when Slack gave one; otherwise say it was posted to this channel), or for a WebUI thread its title and `path` (it also appears in the WebUI thread list), then stop working on that task in this conversation.\n" +
	"- HTTP 409 `nested_spawn`: this conversation was itself spawned; do the work here instead.\n" +
	"- HTTP 429: too many threads were spawned recently; tell the user.\n" +
	"- HTTP 502 `slack_spawn_failed`: the Slack thread may or may not have been posted. Report the error to the user and do not retry unless they ask after checking the channel.\n" +
	"- Any other error: no thread was created (or it was removed again). Report the error to the user.\n"

const threadSpawnSkillBodyPOSIX = threadSpawnSkillHeader + "## Spawn the thread\n\n" +
	"Put the JSON on a single line inside the heredoc and run it through your shell tool.\n\n" +
	"```bash\n" +
	"req=$(mktemp)\n" +
	"cat > \"$req\" <<'KOJO_SPAWN_REQ'\n" +
	`{"title":"SHORT TITLE","brief":"WHAT TO DO, WITH ALL NEEDED CONTEXT"}` + "\n" +
	"KOJO_SPAWN_REQ\n" +
	`curl -skS -X POST -H "X-Kojo-Token: ${KOJO_AGENT_TOKEN}" -H "X-Kojo-Session-Key: ${KOJO_SESSION_KEY}" \` + "\n" +
	`  -H "Content-Type: application/json" --data-binary "@$req" -w '\nHTTP_STATUS:%{http_code}\n' \` + "\n" +
	`  "${KOJO_API_BASE}/api/v1/agents/${KOJO_AGENT_ID}/thread-spawn"` + "\n" +
	"rm -f \"$req\"\n" +
	"```\n\n" + threadSpawnSkillFields + threadSpawnSkillAfter

const threadSpawnSkillBodyWindows = threadSpawnSkillHeader + "## Spawn the thread\n\n" +
	"Put the JSON on a single line between the `@'` lines and run it through your shell tool.\n\n" +
	"```powershell\n" +
	"$json = @'\n" +
	`{"title":"SHORT TITLE","brief":"WHAT TO DO, WITH ALL NEEDED CONTEXT"}` + "\n" +
	"'@\n" +
	"$req = New-TemporaryFile\n" +
	"[IO.File]::WriteAllText($req, $json)  # UTF-8 without BOM\n" +
	"curl.exe -skS -X POST -H \"X-Kojo-Token: $env:KOJO_AGENT_TOKEN\" -H \"X-Kojo-Session-Key: $env:KOJO_SESSION_KEY\" " +
	"-H \"Content-Type: application/json\" --data-binary \"@$req\" -w \"`nHTTP_STATUS:%{http_code}`n\" " +
	"\"$env:KOJO_API_BASE/api/v1/agents/$env:KOJO_AGENT_ID/thread-spawn\"\n" +
	"Remove-Item $req\n" +
	"```\n\n" + threadSpawnSkillFields + threadSpawnSkillAfter

// SyncThreadSpawnSkillForTool installs the kojo-spawn-thread skill where the
// agent's backend reads skills and removes copies a previous backend left
// behind. It shares the model-switch skill's roots and writer.
func SyncThreadSpawnSkillForTool(agentID, tool string, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	body := threadSpawnSkillBodyPOSIX
	if runtime.GOOS == "windows" {
		body = threadSpawnSkillBodyWindows
	}
	active := extensionSkillRoot(tool)
	unlock := lockDeviceSwitchSkill(agentID)
	defer unlock()
	syncBuiltinSkillAt(agentDir(agentID), threadSpawnSkillDirName, active, body, logger)
}
