import { del, get, post } from "./httpClient";
import { appendTokenQuery } from "./auth";

export interface VoiceInfo {
  name: string;
  trait: string; // "Bright", "Upbeat", "Firm", ...
  gender?: "F" | "M" | "";
}

// GrokVoiceInfo mirrors an xAI /v1/tts/voices entry.
export interface GrokVoiceInfo {
  name: string; // voice_id, e.g. "eve"
  label: string; // display name, e.g. "Eve"
  gender?: "male" | "female" | "";
}

export type TTSProvider = "gemini" | "grok";

export interface TTSCapability {
  ffmpeg: boolean;
  formats: string[]; // ["opus", "mp3", "wav"] — server-supported
  voices: string[];  // flat list of voice ids (legacy)
  voiceCatalog: VoiceInfo[]; // gemini voice id + descriptive trait
  grokVoiceCatalog: GrokVoiceInfo[]; // xAI voice catalog
  models: string[];  // accepted model ids
  defaults: {
    model: string;
    voice: string;
    grokVoice: string;
  };
}

export interface TTSSynthesizeResponse {
  hash: string;
  format: string;
  url: string;     // server path; needs token query for direct <audio> use
  bytes: number;
  cached: boolean;
}

export type GeminiVoiceType = "prompted" | "prebuilt" | "replicated";
export type GeminiVoiceGender = "female" | "male" | "neutral";
export type GeminiVoicePitch = "high" | "medium" | "low";

export interface GeminiVoice {
  id: string;
  type?: string;
  display_name?: string;
  language_code?: string;
  region_code?: string;
  accent?: string;
  persona?: string;
  context?: string;
  gender?: string;
  pitch?: string;
  description?: string;
  model?: string;
  expire_time?: string;
  prompt?: string;
  base_voice?: string;
}

export interface GeminiVoiceListResponse {
  voices: GeminiVoice[];
  next_page_token?: string;
}

export interface GeminiVoiceListParams {
  type?: GeminiVoiceType;
  language_code?: string;
  gender?: GeminiVoiceGender;
  pitch?: GeminiVoicePitch;
  search?: string;
  page_size?: number;
  page_token?: string;
}

export interface GeminiVoiceDesignRequest {
  displayName: string;
  gender?: GeminiVoiceGender;
  languageCode?: string;
  prompt: string;
  baseVoice?: string;
  model?: string;
}

export const ttsApi = {
  capability: () => get<TTSCapability>("/api/v1/tts/capability"),

  synthesize: (
    agentId: string,
    text: string,
    format: "opus" | "mp3" | "wav",
  ) =>
    post<TTSSynthesizeResponse>(
      `/api/v1/agents/${agentId}/tts/synthesize`,
      { text, format },
    ),

  // preview synthesizes a sample line (custom text if supplied, else the
  // server's default Japanese sample) so the user can audition a voice
  // before saving it to the agent. Cached on the server like any other
  // synthesize request, so re-listening is essentially free.
  preview: (
    voice: string,
    opts: {
      provider?: TTSProvider;
      model?: string;
      stylePrompt?: string;
      text?: string;
      format?: "opus" | "mp3" | "wav";
    } = {},
  ) =>
    post<TTSSynthesizeResponse>("/api/v1/tts/preview", {
      provider: opts.provider,
      voice,
      model: opts.model,
      stylePrompt: opts.stylePrompt,
      text: opts.text?.trim() || undefined,
      format: opts.format ?? "opus",
    }),

  listVoices: (params: GeminiVoiceListParams = {}) => {
    const q = new URLSearchParams();
    if (params.type) q.set("type", params.type);
    if (params.language_code) q.set("language_code", params.language_code);
    if (params.gender) q.set("gender", params.gender);
    if (params.pitch) q.set("pitch", params.pitch);
    if (params.search) q.set("search", params.search);
    if (params.page_size) q.set("page_size", String(params.page_size));
    if (params.page_token) q.set("page_token", params.page_token);
    const qs = q.toString();
    return get<GeminiVoiceListResponse>(`/api/v1/tts/voices${qs ? `?${qs}` : ""}`);
  },

  designVoice: (body: GeminiVoiceDesignRequest) =>
    post<GeminiVoice>("/api/v1/tts/voices/design", body),

  deleteVoice: (voiceId: string) =>
    del<void>(`/api/v1/tts/voices/${encodeURIComponent(voiceId)}`),

  // audioUrl converts a server-relative URL into one that includes the
  // owner-token query parameter so it can go straight into <audio src>.
  audioUrl: (path: string) => appendTokenQuery(path),
};

// pickBestFormat picks the smallest format the *current browser* can
// actually play. The server's supported list narrows what we may ask for
// (e.g. ffmpeg-less servers can only emit wav).
export function pickBestFormat(
  serverFormats: string[],
): "opus" | "mp3" | "wav" {
  const audio = typeof Audio !== "undefined" ? new Audio() : null;
  const can = (mime: string) =>
    !!audio && audio.canPlayType(mime) !== "";

  if (serverFormats.includes("opus") && can("audio/ogg; codecs=opus")) {
    return "opus";
  }
  if (serverFormats.includes("mp3") && can("audio/mpeg")) {
    return "mp3";
  }
  return "wav";
}
