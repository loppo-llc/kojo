import { useLayoutEffect, useRef } from "react";
import { redact } from "../lib/redact";
import { parseWords, useSafety } from "../lib/safety";

/** A div whose text has the NG words blacked out while safety is on. */
export function Redacted({
  disabled = false,
  ...props
}: React.HTMLAttributes<HTMLDivElement> & { disabled?: boolean }) {
  const ref = useRef<HTMLDivElement>(null);
  const { enabled, ngWords } = useSafety();
  const active = enabled && !disabled;

  // A layout effect, so that the first paint is already redacted.
  useLayoutEffect(() => {
    if (!active) return;
    const words = parseWords(ngWords);
    if (words.length > 0) return redact(ref.current!, words);
  }, [active, ngWords]);

  return <div ref={ref} {...props} />;
}
