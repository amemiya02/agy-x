// Inline result card: rendered under the chat message of a model tool. It
// switches on structuredContent.card, starts collapsed at the host's
// initial 150 px and expands up to 800 px.
import { useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { Skeleton, useBridge, useHostEvents } from "@shared/boot";
import { usePersistent } from "@shared/persist";
import { Button, Notice } from "@shared/ui";
import { cardKey } from "./parse";
import { BtwView, CheckpointsView, GateView, MergeView, PatchView, PolicyView, RewindView } from "./cards";
import type { BtwCard, CheckpointsCard, GateCard, MergeCard, PatchCard, PolicyCard, RewindCard } from "./types";

export const COLLAPSED_PX = 150;
export const EXPANDED_PX = 800;
/** Vertical chrome around the body: the card's padding (16) and the
 * expand bar (34). */
const PADDING_PX = 16;
const FOOT_PX = 34;

function Body({ card, data, text, tool }: { card: string; data: unknown; text: string; tool: string }): ReactNode {
  if (data == null || typeof data !== "object") return <pre className="x-pre x-small">{text || "No result."}</pre>;
  switch (card) {
    case "patch":
      return <PatchView data={data as PatchCard} title={tool} />;
    case "checkpoints":
      return <CheckpointsView data={data as CheckpointsCard} />;
    case "rewind":
      return <RewindView data={data as RewindCard} />;
    case "gate":
      return <GateView data={data as GateCard} />;
    case "policy":
      return <PolicyView data={data as PolicyCard} />;
    case "worktree-merge":
      return <MergeView data={data as MergeCard} />;
    case "btw":
      return <BtwView data={data as BtwCard} />;
    default:
      return <pre className="x-pre x-small">{text || JSON.stringify(data, null, 2)}</pre>;
  }
}

export function App() {
  const bridge = useBridge();
  const ev = useHostEvents();
  const r = ev.result;
  const card = r?.envelope.card ?? "";
  const key = r ? cardKey(card, r.text) : "pending";
  const [expanded, setExpanded] = usePersistent<boolean>(bridge, `expanded:${key}`, false);
  const inner = useRef<HTMLDivElement>(null);
  const [overflows, setOverflows] = useState(false);

  // Measure whether the content exceeds the collapsed height; the host
  // learns the frame size from the bridge's auto-resize. The unclamped
  // content wrapper is measured (rounded up, as the frame size is), so the
  // result does not depend on the clamp it decides about.
  const measure = () => {
    const el = inner.current;
    if (el) setOverflows(Math.ceil(el.getBoundingClientRect().height) > COLLAPSED_PX - PADDING_PX);
  };
  useLayoutEffect(() => {
    const el = inner.current;
    if (!el) return;
    measure();
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  // Re-measure synchronously when the result arrives so overflows settles
  // before paint and before bridge autoSize can send an unclamped height.
  useLayoutEffect(measure, [r, ev.cancelled]);

  let content: ReactNode;
  if (ev.cancelled) content = <Notice tone="warn">The tool call was cancelled.</Notice>;
  else if (!r) content = <Skeleton lines={3} />;
  else if (r.raw.isError) content = <Notice tone="danger">{r.text || r.envelope.error || "The tool failed."}</Notice>;
  else content = <Body card={card} data={r.envelope.data} text={r.text} tool={bridge.hostContext()?.toolInfo?.tool.name ?? ""} />;

  // Always cap the collapsed body so dynamic content growth cannot overshoot
  // COLLAPSED_PX even for one frame before ResizeObserver updates overflows.
  const maxHeight = expanded
    ? EXPANDED_PX - PADDING_PX - FOOT_PX
    : COLLAPSED_PX - PADDING_PX - (overflows ? FOOT_PX : 0);
  return (
    <div className="x-inline" data-testid="view-inline" data-card={card || undefined}>
      <div className={expanded ? "x-inline-body x-open" : "x-inline-body"} style={{ maxHeight }}>
        <div ref={inner}>{content}</div>
      </div>
      {overflows || expanded ? (
        <div className="x-inline-foot">
          <Button kind="ghost" testId="action-expand" onClick={() => setExpanded(!expanded)}>
            {expanded ? "Show less" : "Show more"}
          </Button>
        </div>
      ) : null}
    </div>
  );
}
