import { useCallback, useEffect, useState } from "react";
import { agentApi } from "../../lib/agentApi";
import { errMsg } from "../../lib/utils";

export interface AnthropicApiKeyHook {
  configured: boolean;
  hasFallback: boolean;
  editing: boolean;
  input: string;
  saving: boolean;
  loaded: boolean;
  loadError: boolean;
  setInput: (value: string) => void;
  toggleEditing: () => void;
  save: () => Promise<void>;
  remove: () => Promise<void>;
}

export function useAnthropicApiKey(
  onError: (message: string) => void,
  onSuccess: () => void,
): AnthropicApiKeyHook {
  const [configured, setConfigured] = useState(false);
  const [hasFallback, setHasFallback] = useState(false);
  const [editing, setEditing] = useState(false);
  const [input, setInput] = useState("");
  const [saving, setSaving] = useState(false);
  const [loaded, setLoaded] = useState(false);
  const [loadError, setLoadError] = useState(false);

  useEffect(() => {
    let active = true;
    agentApi.apiKeys
      .get("anthropic")
      .then((result) => {
        if (!active) return;
        setConfigured(result.configured);
        setHasFallback(result.hasFallback ?? false);
        setLoadError(false);
      })
      .catch(() => {
        if (active) setLoadError(true);
      })
      .finally(() => {
        if (active) setLoaded(true);
      });
    return () => {
      active = false;
    };
  }, []);

  const toggleEditing = useCallback(() => {
    setEditing((current) => !current);
    setInput("");
    onError("");
  }, [onError]);

  const save = useCallback(async () => {
    if (!input.trim()) return;
    setSaving(true);
    onError("");
    try {
      await agentApi.apiKeys.set("anthropic", input.trim());
      setLoadError(false);
      setConfigured(true);
      setEditing(false);
      setInput("");
      onSuccess();
    } catch (error) {
      onError(errMsg(error));
    } finally {
      setSaving(false);
    }
  }, [input, onError, onSuccess]);

  const remove = useCallback(async () => {
    if (!confirm("Remove Anthropic API key?")) return;
    try {
      await agentApi.apiKeys.delete("anthropic");
      setLoadError(false);
      setConfigured(false);
    } catch (error) {
      onError(errMsg(error));
    }
  }, [onError]);

  return {
    configured,
    hasFallback,
    editing,
    input,
    saving,
    loaded,
    loadError,
    setInput,
    toggleEditing,
    save,
    remove,
  };
}
