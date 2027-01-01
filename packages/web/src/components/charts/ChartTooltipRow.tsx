/**
 * ChartTooltipRow - One line of a chart tooltip, inside a ChartTooltipFrame: an optional
 * color mark, what the value belongs to, and the value at the right edge.
 */
import type { ReactNode } from "react";

/** A `line` mark takes the theme's corner; a `sport` mark its sport shape and outline. */
export interface ChartTooltipMark {
  kind: "line" | "sport";
  color: string | undefined;
}

export interface ChartTooltipRowProps {
  label: ReactNode;
  value: ReactNode;
  mark?: ChartTooltipMark;
}

export default function ChartTooltipRow({ label, value, mark }: ChartTooltipRowProps) {
  return (
    <div style={{ display: "flex", alignItems: "center", gap: "8px", fontSize: "11px" }}>
      {mark && (
        <div
          aria-hidden="true"
          style={{
            width: "8px",
            height: "8px",
            flexShrink: 0,
            backgroundColor: mark.color,
            ...(mark.kind === "sport"
              ? {
                  // Square in Arcade, as on the charts and the map.
                  borderRadius: "min(var(--sport-mark-radius), 2px)",
                  // Same outline as the bars and legend. This one earns its keep on the
                  // near-white light tooltip, where an 8px neon square is ~1.3:1; in dark
                  // it's a faint hairline against the tooltip fill rather than invisible,
                  // which is the intended cost of keeping one token for all sport marks.
                  boxShadow: "0 0 0 1px var(--color-chart-mark-outline)",
                }
              : { borderRadius: "min(var(--radius), 2px)" }),
          }}
        />
      )}
      <span style={{ color: "var(--color-chart-tooltip-label)" }}>{label}</span>
      <span
        className="tabular-nums"
        style={{
          color: "var(--color-chart-tooltip-text)",
          fontWeight: 500,
          // Clear of a goal's name, which ends in its total ("Target 4,000").
          marginLeft: "auto",
          paddingLeft: "16px",
        }}
      >
        {value}
      </span>
    </div>
  );
}
