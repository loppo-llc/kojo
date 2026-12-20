package agent

import (
	"log/slog"
	"runtime"
)

const ttsSpeakSkillDirName = "kojo-tts-speak"

const ttsSpeakSkillHeader = `---
name: kojo-tts-speak
description: Speak a line in your own TTS voice and attach the audio to your reply. Use when asked to say something out loud, send a voice message, or read a line with feeling.
allowed-tools: Bash(curl:*), Bash(mkdir:*), Bash(mktemp:*), Bash(cat:*), Bash(mv:*), Bash(rm:*), Bash(echo:*)
---

kojo synthesizes the text with the provider, model and voice from your TTS settings (it works even when TTS playback is off in the chat UI) and returns the audio bytes. Save them into your attachment staging directory and the chat shows an inline player on your reply.

`

const ttsSpeakSkillFields = "## Request fields\n\n" +
	"- `text` (required): the line to speak, at most 800 characters (markdown, code and URLs are stripped first). Escape `\"` and `\\` as JSON requires.\n" +
	"- `format` (optional): `mp3` (recommended, plays in every browser), `opus` or `wav`. Without ffmpeg on the kojo host the server falls back to `wav`; the commands below pick the file extension from the response, so this needs no handling.\n" +
	"- `voice` (optional): use another voice for this line only. Gemini takes a catalog name (`Kore`, `Leda`, ...), an Extended Voice Library id (`ja-jp-assistant-3`, ...) or a saved custom voice (`voice_...`); Grok takes an xAI voice id.\n" +
	"- `stylePrompt` (optional, Gemini only): omit it to use your configured style, send `\"\"` for no style, or give a short delivery instruction for this line (max 500 characters). Keep it short; the voice already carries the character.\n\n" +
	"Gemini 3.8 reads `text` verbatim except for vocal tags in angle brackets, placed where the sound happens and written in English even in Japanese text: `<sigh>`, `<laugh>`, `<chuckle>`, `<giggle>`, `<gasp>`, `<breath>`, `<cough>`, `<yawn>`, `<sob>`, `<groan>`, `<short pause>`, `<long pause>`. Put whole-line delivery (whispering, fast, sarcastic) in `stylePrompt` instead. Grok uses its own tags: `[pause]`, `[laugh]`, `<whisper>...</whisper>`.\n\n"

const ttsSpeakSkillAfter = "## After the command\n\n" +
	"- It prints the HTTP status and content type. On `200 audio/...` the file is staged and will be attached to this reply; you need not mention the path.\n" +
	"- Anything else prints the error body and stages nothing. `400` means a bad field; `502 tts_failed` is a provider error (an unknown voice id shows up here). Report it rather than retrying in a loop.\n" +
	"- Use a different file name for each line within one reply.\n"

const ttsSpeakSkillBodyPOSIX = ttsSpeakSkillHeader + "## Speak a line\n\n" +
	"Set `stage` to the attachment staging directory your system prompt names (normally `<your data directory>/.kojo/attach`; in a thread, the thread-specific directory it gives) and `name` to a plain file name without extension or slashes (letters, digits, `-`, `_`). Put the JSON on a single line inside the heredoc (newlines in the text are written `\\n`) and run it through your shell tool.\n\n" +
	"```bash\n" +
	"stage=\"STAGING_DIR\"; name=\"line\"\n" +
	"mkdir -p \"$stage\" && req=$(mktemp) && tmp=$(mktemp)\n" +
	"cat > \"$req\" <<'KOJO_TTS_REQ'\n" +
	`{"text":"LINE TO SPEAK","format":"mp3"}` + "\n" +
	"KOJO_TTS_REQ\n" +
	`res=$(curl -skS -X POST -H "X-Kojo-Token: ${KOJO_AGENT_TOKEN}" -H "Content-Type: application/json" \` + "\n" +
	`  --data-binary "@$req" -o "$tmp" -w '%{http_code} %{content_type}' \` + "\n" +
	`  "${KOJO_API_BASE}/api/v1/agents/${KOJO_AGENT_ID}/tts/synthesize?raw=1")` + "\n" +
	"echo \"$res\"; rm -f \"$req\"\n" +
	"case \"$res\" in\n" +
	"  \"200 audio/mpeg\"*) mv \"$tmp\" \"$stage/$name.mp3\" ;;\n" +
	"  \"200 audio/ogg\"*)  mv \"$tmp\" \"$stage/$name.opus\" ;;\n" +
	"  \"200 audio/wav\"*)  mv \"$tmp\" \"$stage/$name.wav\" ;;\n" +
	"  *) cat \"$tmp\"; echo; rm -f \"$tmp\" ;;\n" +
	"esac\n" +
	"```\n\n" + ttsSpeakSkillFields + ttsSpeakSkillAfter

const ttsSpeakSkillBodyWindows = ttsSpeakSkillHeader + "## Speak a line\n\n" +
	"Set `$stage` to the attachment staging directory your system prompt names (normally `<your data directory>\\.kojo\\attach`; in a thread, the thread-specific directory it gives) and `$name` to a plain file name without extension or slashes (letters, digits, `-`, `_`). Put the JSON on a single line between the `@'` lines (newlines in the text are written `\\n`) and run it through your shell tool.\n\n" +
	"```powershell\n" +
	"$stage = \"STAGING_DIR\"; $name = \"line\"\n" +
	"$json = @'\n" +
	`{"text":"LINE TO SPEAK","format":"mp3"}` + "\n" +
	"'@\n" +
	"New-Item -ItemType Directory -Force $stage | Out-Null\n" +
	"$req = New-TemporaryFile; $tmp = New-TemporaryFile\n" +
	"[IO.File]::WriteAllText($req, $json)  # UTF-8 without BOM\n" +
	"$res = curl.exe -skS -X POST -H \"X-Kojo-Token: $env:KOJO_AGENT_TOKEN\" -H \"Content-Type: application/json\" " +
	"--data-binary \"@$req\" -o $tmp -w \"%{http_code} %{content_type}\" " +
	"\"$env:KOJO_API_BASE/api/v1/agents/$env:KOJO_AGENT_ID/tts/synthesize?raw=1\"\n" +
	"$res; Remove-Item $req\n" +
	"if ($res -like '200 audio/mpeg*') { Move-Item $tmp \"$stage\\$name.mp3\" }\n" +
	"elseif ($res -like '200 audio/ogg*') { Move-Item $tmp \"$stage\\$name.opus\" }\n" +
	"elseif ($res -like '200 audio/wav*') { Move-Item $tmp \"$stage\\$name.wav\" }\n" +
	"else { Get-Content $tmp; Remove-Item $tmp }\n" +
	"```\n\n" + ttsSpeakSkillFields + ttsSpeakSkillAfter

// SyncTTSSpeakSkillForTool installs the kojo-tts-speak skill where the
// agent's backend reads skills and removes copies a previous backend left
// behind. It shares the model-switch skill's roots and writer.
func SyncTTSSpeakSkillForTool(agentID, tool string, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	body := ttsSpeakSkillBodyPOSIX
	if runtime.GOOS == "windows" {
		body = ttsSpeakSkillBodyWindows
	}
	active := extensionSkillRoot(tool)
	unlock := lockDeviceSwitchSkill(agentID)
	defer unlock()
	syncBuiltinSkillAt(agentDir(agentID), ttsSpeakSkillDirName, active, body, logger)
}
