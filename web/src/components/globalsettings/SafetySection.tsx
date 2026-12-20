import { useEffect, useState } from "react";
import { agentApi, type AgentInfo } from "../../lib/agentApi";
import { useT } from "../../lib/i18n";
import { setSafety, useSafety } from "../../lib/safety";
import { errMsg } from "../../lib/utils";
import { AgentAvatar } from "../agent/AgentAvatar";
import { Field } from "../ui/Field";
import { SectionCard } from "../ui/SectionCard";
import { Textarea } from "../ui/Textarea";
import { Toggle } from "../ui/Toggle";

/**
 * Safety section. The agent list and the words are exactly what safety is
 * there to hide, so they can only be seen and edited while it is off.
 */
export function SafetySection({ setError }: { setError: (msg: string) => void }) {
  const t = useT();
  const { enabled } = useSafety();

  return (
    <SectionCard title={t("gs.safety")}>
      <div className="flex items-center justify-between gap-3">
        <div className="min-w-0">
          <div className="text-[13px] text-ink">{t("gs.safetyEnable")}</div>
          <div className="mt-0.5 text-[12px] text-ink-faint">
            {enabled ? t("gs.safetyOnHelp") : t("gs.safetyOffHelp")}
          </div>
        </div>
        <Toggle
          checked={enabled}
          onChange={(v) => setSafety({ enabled: v })}
          aria-label={t("gs.safetyEnable")}
        />
      </div>
      {!enabled && <SafetyRules setError={setError} />}
    </SectionCard>
  );
}

function SafetyRules({ setError }: { setError: (msg: string) => void }) {
  const t = useT();
  const { allowedAgentIds, ngWords } = useSafety();
  const [agents, setAgents] = useState<AgentInfo[]>([]);

  useEffect(() => {
    agentApi
      .list()
      .then((rows) => setAgents([...rows].sort((a, b) => a.name.localeCompare(b.name))))
      .catch((err) => setError(errMsg(err)));
  }, [setError]);

  const toggleAgent = (id: string) =>
    setSafety({
      allowedAgentIds: allowedAgentIds.includes(id)
        ? allowedAgentIds.filter((x) => x !== id)
        : [...allowedAgentIds, id],
    });

  return (
    <>
      <Field className="mt-4" label={t("gs.safetyAgents")} help={t("gs.safetyAgentsHelp")}>
        <div className="max-h-64 space-y-1 overflow-y-auto rounded-lg border border-hairline p-1">
          {agents.map((a) => (
            <label
              key={a.id}
              className="flex cursor-pointer select-none items-center gap-3 rounded-md px-2 py-1.5 transition-colors hover:bg-hover"
            >
              <input
                type="checkbox"
                checked={allowedAgentIds.includes(a.id)}
                onChange={() => toggleAgent(a.id)}
                className="rounded border-hairline bg-raised accent-[color:var(--color-copper)]"
              />
              <AgentAvatar agentId={a.id} name={a.name} size="xs" cacheBust={a.avatarHash} />
              <span className="min-w-0 truncate text-sm text-ink">{a.name}</span>
            </label>
          ))}
        </div>
      </Field>
      <Field
        className="mt-4"
        label={t("gs.safetyWords")}
        htmlFor="gs-safety-words"
        help={t("gs.safetyWordsHelp")}
      >
        <Textarea
          id="gs-safety-words"
          rows={4}
          value={ngWords}
          onChange={(e) => setSafety({ ngWords: e.target.value })}
        />
      </Field>
    </>
  );
}
