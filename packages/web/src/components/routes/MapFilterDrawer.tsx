import { useEffect, useId, useRef } from "react";
import type { ReactNode, RefObject } from "react";
import { cn } from "@/lib/utils";
import { Button } from "../ui/button";
import { useDebouncedValue } from "../../hooks/useDebouncedValue";
import type { ActivityTotals } from "../../utils/routeFilters";
import { LoadingValue } from "../theme/LoadingValue";
import { NextHeadingLevel } from "../theme/NextHeadingLevel";
import { SectionLabel } from "../theme/SectionLabel";
import { MAP_CHROME_STYLE } from "./mapChrome";
import {
  formatNumber,
  convertDistance,
  getDistanceLabel,
  formatMetricDisplayValue,
  formatHoursMinutes,
  formatElevation,
  type DistanceUnit,
  type ElevationUnit,
} from "../../utils/units";

const DRAWER_ID = "map-filter-drawer";

export interface MapFilterDrawerProps {
  /** Whether the drawer is expanded. */
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** Hide the closed-state toggle even when collapsed — used on mobile while the
   *  other (insights) bottom sheet is open, so the dock pill doesn't float over it. */
  hideToggle?: boolean;
  /** Totals of the currently-filtered activity set (drives the summary). */
  totals: ActivityTotals;
  /** Size of the full dataset, for the "of N" context line. */
  totalCount: number;
  /** Number of dimensions actually constraining the set; shown as a badge. */
  activeFilterCount: number;
  /**
   * Whether the filters differ from the defaults, i.e. whether `onReset` would
   * change anything. Distinct from `activeFilterCount > 0`: a fresh load
   * constrains (badge) but has nothing to reset, and Show-all constrains nothing
   * (no badge) yet reset would still narrow back to this year. Gate reset
   * affordances on this so they never render as no-ops.
   */
  canReset: boolean;
  /** Reset filters to the defaults (current year, all sports/regions). */
  onReset: () => void;
  /** Widen to all activities (full date range, no filters) — the zero-result recourse. */
  onShowAll: () => void;
  distanceUnit: DistanceUnit;
  elevationUnit: ElevationUnit;
  /** Dataset still loading — show a quiet placeholder instead of zeros. */
  isLoading?: boolean;
  /** Dataset failed to load. */
  error?: Error | null;
  /** Pull the latest map data (Strava sync is backend-driven, so no push signal). */
  onRefresh?: () => void;
  /** A refresh is in flight — spins the refresh control. */
  isRefreshing?: boolean;
  /** Ref to the collapsed-state Filters toggle, so a parent (the on-map "Show all"
   *  banner) can return keyboard focus to it after clearing the filters. */
  toggleRef?: RefObject<HTMLButtonElement | null>;
  /** The scrolling body below the summary (the routes page puts its filter controls,
   *  activity list and date range here). */
  children?: ReactNode;
}

/** Collapse chevron — points left on desktop (panel slides left), down on mobile. */
function CollapseIcon({ className }: { className?: string }) {
  return (
    <svg
      className={className}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={2}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <polyline points="15 18 9 12 15 6" />
    </svg>
  );
}

/** Funnel glyph for the Filters toggle (mirrors the Charts toggle's icon). */
function FilterIcon({ className }: { className?: string }) {
  return (
    <svg
      className={className}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={2}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M22 3H2l8 9.46V19l4 2v-8.54L22 3z" />
    </svg>
  );
}

/** Circular-arrows glyph for the refresh control (spins while a refresh is in flight). */
function RefreshIcon({ className }: { className?: string }) {
  return (
    <svg
      className={className}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={2}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M3 12a9 9 0 0 1 15-6.7L21 8" />
      <path d="M21 3v5h-5" />
      <path d="M21 12a9 9 0 0 1-15 6.7L3 16" />
      <path d="M3 21v-5h5" />
    </svg>
  );
}

function Stat({ label, value }: { label: string; value: ReactNode }) {
  return (
    <div className="min-w-0">
      <div
        className="truncate font-semibold tabular-nums text-body-text"
        title={typeof value === "string" ? value : undefined}
      >
        {value}
      </div>
      <SectionLabel className="block">{label}</SectionLabel>
    </div>
  );
}

/**
 * Non-modal, collapsible map dashboard drawer. Left panel on desktop, bottom
 * sheet on mobile. Deliberately **not** built on the modal `Sheet`/`Dialog`
 * primitive: a modal sets `pointer-events:none` on `<body>` and freezes the
 * Mapbox canvas (see design spec). This panel renders inline in the map
 * container, so the map stays fully interactive alongside it.
 *
 * The header shows the live cross-filter **summary**: filtered totals that follow
 * the filter state in lockstep with the map. `children` render in the scrolling
 * body below it. The charts live in `MapInsightsDrawer`, not here.
 */
export default function MapFilterDrawer({
  open,
  onOpenChange,
  hideToggle = false,
  totals,
  totalCount,
  activeFilterCount,
  canReset,
  onReset,
  onShowAll,
  distanceUnit,
  elevationUnit,
  isLoading = false,
  error = null,
  onRefresh,
  isRefreshing = false,
  toggleRef,
  children,
}: MapFilterDrawerProps) {
  const internalToggleRef = useRef<HTMLButtonElement>(null);
  // Use the parent's ref when provided (so it can return focus to this toggle after the
  // on-map "Show all" banner clears the filters); otherwise a private one.
  const toggleButtonRef = toggleRef ?? internalToggleRef;
  const panelRef = useRef<HTMLElement>(null);
  const headingId = useId();

  // Esc collapses the drawer. Non-modal: scoped so it ignores key events
  // originating inside an open inner overlay (Popover/Combobox/Select set
  // `aria-expanded` on their trigger / use `[role=listbox]`/`[role=dialog]`),
  // which should dismiss themselves first rather than collapse the whole panel.
  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      // Only collapse when focus is within the drawer (or on its toggle) — not when
      // the user is interacting with the map or unrelated page controls.
      const active = document.activeElement;
      const focusInside = panelRef.current?.contains(active) || toggleButtonRef.current === active;
      if (!focusInside) return;
      const target = e.target as HTMLElement | null;
      if (target?.closest('[role="listbox"],[role="dialog"],[aria-expanded="true"]')) return;
      onOpenChange(false);
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, onOpenChange, toggleButtonRef]);

  // APG *disclosure* pattern, not a modal dialog. On an EXPLICIT open (user toggled
  // closed → open) we move focus into the panel so keyboard users land on the revealed
  // content; on the default-open mount focus is left alone (open was already true → no
  // transition), so we never steal focus on load. The panel joins the natural tab order
  // via `inert` toggling below. On collapse we return focus to the toggle only if focus
  // was inside the panel, so closing it keeps the user oriented.
  const prevOpen = useRef(open);
  useEffect(() => {
    if (open && !prevOpen.current) {
      // EXPLICIT open (user toggled closed → open): move focus into the panel so keyboard
      // users land on the revealed content instead of the now-hidden toggle. This does NOT
      // fire on the default-open mount (open was already true → no transition), preserving
      // the APG-disclosure choice not to steal focus on load.
      panelRef.current?.focus();
    } else if (!open && prevOpen.current && panelRef.current?.contains(document.activeElement)) {
      toggleButtonRef.current?.focus();
    }
    prevOpen.current = open;
  }, [open, toggleButtonRef]);

  const distanceLabel = getDistanceLabel(distanceUnit);
  const stats = {
    count: formatNumber(totals.count),
    distance: formatMetricDisplayValue(
      convertDistance(totals.distanceMeters, distanceUnit),
      "distance",
      distanceLabel
    ),
    time: formatHoursMinutes(totals.movingTimeSeconds / 3600),
    elevation: formatElevation(totals.elevationMeters, elevationUnit),
  };
  const loading = <LoadingValue />;
  const shownStats = isLoading
    ? { count: loading, distance: loading, time: loading, elevation: loading }
    : stats;

  // Three "nothing to total" states, shown kindly in place of the stats grid:
  //   error          — the fetch failed (gentle, not an alarming red alert);
  //   empty dataset  — the user has no geo-bearing routes at all;
  //   zero result    — routes exist but the current filters exclude them all
  //                    (offers "Show all activities" recourse, since the default
  //                    is the current year with no in-panel year picker yet).
  const isEmptyDataset = !isLoading && !error && totalCount === 0;
  const isZeroResult = !isLoading && !error && totalCount > 0 && totals.count === 0;
  const filteredOut = !isLoading && !error && totals.count > 0 && totals.count < totalCount;

  const statusMessage = error
    ? "We couldn't load your activities right now — please try again shortly."
    : isEmptyDataset
      ? "No routes recorded yet. Go ride, run, or walk one!"
      : isZeroResult
        ? "No activities match these filters."
        : null;

  // One plain-text sentence announced to AT as the result changes — sighted users
  // read the grid/message; this gives screen readers the same update politely.
  const liveSummary = isLoading
    ? ""
    : (statusMessage ??
      `${stats.count} ${totals.count === 1 ? "activity" : "activities"}` +
        `${activeFilterCount > 0 ? " filtered" : ""} · ${stats.distance} · ` +
        `${stats.time} · ${stats.elevation}`);
  // Debounced so a slider drag doesn't flood the `aria-live` region with every
  // intermediate readout — announce only once the filtering settles.
  const announcedSummary = useDebouncedValue(liveSummary, 500);

  // Keep keyboard focus in the drawer when a reset control unmounts on activation
  // (canReset → false, or zero-result → stats view) — otherwise focus falls to
  // <body>. The panel region is always present + labelled ("Activity filters") while
  // open, so it's a safe, orienting anchor.
  const resetAndKeepFocus = () => {
    onReset();
    panelRef.current?.focus();
  };
  const showAllAndKeepFocus = () => {
    onShowAll();
    panelRef.current?.focus();
  };

  return (
    <>
      {/* Closed-state toggle handle: top-left on desktop; on mobile it sits just left
          of center in the bottom dock (the Insights toggle sits just right).
          Fades/scales out as the panel takes over, so the two never overlap. */}
      <button
        ref={toggleButtonRef}
        type="button"
        onClick={() => onOpenChange(true)}
        aria-expanded={open}
        aria-controls={DRAWER_ID}
        // When open the handle is visually hidden (opacity-0/pointer-events-none) —
        // also drop it from the tab order so keyboard users don't hit a ghost button.
        tabIndex={open || hideToggle ? -1 : undefined}
        style={MAP_CHROME_STYLE}
        className={cn(
          // Square corners match the panel and sit cleanly under the nav header.
          "absolute z-30 inline-flex items-center gap-2 rounded-md [border:var(--map-chrome-edge)]",
          "bg-(--map-chrome-bg) px-4 py-2 text-sm font-medium text-body-text shadow-lg",
          "transition-all duration-200 ease-out",
          "hover:border-accent-cyan/50 hover:text-accent-cyan",
          "motion-reduce:transition-none",
          // Mobile: bottom dock, right edge just left of center. Fixed width (matching
          // the Insights pill) so the two anchor symmetrically around center and the
          // active-filter badge can't shift the pair. Safe-area-aware.
          "bottom-[calc(1rem+env(safe-area-inset-bottom))] right-1/2 mr-1 w-32 justify-center",
          // Desktop: top-left corner, content-width.
          "sm:bottom-auto sm:right-auto sm:left-4 sm:top-4 sm:mr-0 sm:w-auto sm:justify-start",
          open || hideToggle
            ? "pointer-events-none scale-95 opacity-0"
            : "pointer-events-auto scale-100 opacity-100"
        )}
      >
        <FilterIcon className="h-4 w-4" />
        Filters
        {activeFilterCount > 0 && (
          <span className="inline-flex h-5 min-w-5 items-center justify-center rounded-full bg-accent-magenta px-1.5 text-xs font-bold text-bg-body">
            {activeFilterCount}
          </span>
        )}
      </button>

      <aside
        ref={panelRef}
        id={DRAWER_ID}
        role="region"
        aria-labelledby={headingId}
        // Programmatically focusable (not in the tab order) so a reset action can park
        // focus on the region instead of dropping it to <body> (see resetAndKeepFocus).
        tabIndex={-1}
        style={MAP_CHROME_STYLE}
        // `inert` (not `aria-hidden`) when closed: removes the offscreen panel from
        // BOTH the a11y tree and the focus/pointer order in one deterministic step,
        // so the collapsed panel can't trap Tab focus or swallow clicks over the map
        // (aria-hidden alone leaves children focusable — a keyboard dead-end).
        inert={!open}
        className={cn(
          // Square corners: rounded ones read poorly against the nav header.
          "absolute z-20 flex flex-col bg-(--map-chrome-bg) [box-shadow:var(--map-chrome-shadow)]",
          "transition-transform duration-300 ease-out motion-reduce:transition-none",
          // Mobile: bottom sheet (safe-area-aware bottom padding for notched devices).
          "inset-x-0 bottom-0 max-h-[70%] [border-top:var(--map-chrome-edge)]",
          "pb-[env(safe-area-inset-bottom)]",
          // Desktop: full-height left panel, edged on the map side.
          "sm:inset-y-0 sm:bottom-auto sm:right-auto sm:left-0 sm:h-full sm:w-80 sm:max-h-none",
          "sm:[border-top:0] sm:[border-right:var(--map-chrome-edge)] sm:pb-0",
          open
            ? "translate-y-0 sm:translate-x-0"
            : "translate-y-full sm:translate-y-0 sm:-translate-x-[120%]"
        )}
      >
        {/* No dedicated header row — the collapse control shares the summary block's
            top-right (it doesn't conflict with the KPI readout below it), saving the
            row's vertical space. sr-only heading keeps the region's accessible name. */}
        <h2 id={headingId} className="sr-only">
          Activity filters
        </h2>

        {/* Hero summary — the live cross-filter readout. */}
        <div className="relative border-b border-border/60 px-4 py-4">
          {/* Top-right control cluster: refresh (pull the latest after a Strava sync)
              + collapse. 44px touch targets on mobile; compact on desktop where a mouse
              is precise. Lives here (not floating on the map) so it never overlaps the
              open drawer; the status message below uses `pr-24` to clear it. */}
          <div className="absolute right-2 top-2 flex items-center gap-1">
            {onRefresh && (
              <Button
                variant="ghost"
                size="icon"
                onClick={onRefresh}
                // Not disabled while refreshing — invalidation is idempotent, and a
                // disabled button wouldn't announce the label change to AT.
                aria-label={isRefreshing ? "Refreshing map data" : "Refresh map data"}
                className="h-11 w-11 text-muted-text sm:h-7 sm:w-7"
              >
                <RefreshIcon
                  className={cn(
                    "h-4 w-4",
                    isRefreshing && "animate-spin motion-reduce:animate-none"
                  )}
                />
              </Button>
            )}
            <Button
              variant="ghost"
              size="icon"
              onClick={() => onOpenChange(false)}
              aria-label="Collapse panel"
              aria-expanded={open}
              aria-controls={DRAWER_ID}
              className="h-11 w-11 text-muted-text sm:h-7 sm:w-7"
            >
              <CollapseIcon className="h-4 w-4 -rotate-90 sm:rotate-0" />
            </Button>
          </div>
          {/* Screen-reader mirror of the visual stats; announced politely as the
              filtered set changes (the visual grid is aria-hidden to avoid a
              piecemeal, number-by-number readout). */}
          <p className="sr-only" role="status" aria-live="polite">
            {announcedSummary}
          </p>
          {statusMessage ? (
            <>
              {/* Kind, non-alarming message (the sr-only status above announces it).
                  `pr-24` keeps the wrapped text clear of the top-right control cluster
                  (refresh + collapse, 44px each on mobile). */}
              <p aria-hidden="true" className="pr-24 text-sm text-muted-text">
                {statusMessage}
              </p>
              {/* Recourse for a filtered-to-zero set: widen to everything. The default
                  is the current year and there's no in-panel year picker yet, so
                  this is the only way out of an empty current year. */}
              {isZeroResult && (
                <div className="mt-3 flex flex-wrap gap-2">
                  <Button variant="outline" size="sm" onClick={showAllAndKeepFocus}>
                    Show all activities
                  </Button>
                  {canReset && (
                    <Button variant="ghost" size="sm" onClick={resetAndKeepFocus}>
                      Reset to this year
                    </Button>
                  )}
                </div>
              )}
            </>
          ) : (
            <>
              {/* Visual stats only (aria-hidden — the sr-only status above is the
                  announced equivalent). Interactive controls stay OUTSIDE this. */}
              <div aria-hidden="true">
                <div className="flex items-baseline gap-2">
                  <span className="font-display font-(weight:--display-weight) text-3xl tabular-nums text-accent-cyan [text-shadow:var(--stat-value-shadow)]">
                    {shownStats.count}
                  </span>
                  <span className="text-sm text-muted-text">
                    {totals.count === 1 && !isLoading ? "activity" : "activities"}
                  </span>
                </div>
                <p className="mt-0.5 text-xs text-muted-text">
                  {isLoading
                    ? "Loading your routes…"
                    : filteredOut
                      ? `of ${formatNumber(totalCount)} · filtered`
                      : activeFilterCount > 0
                        ? "filtered"
                        : "this year"}
                </p>
                <div className="mt-3 grid grid-cols-3 gap-3 text-sm">
                  <Stat label="Distance" value={shownStats.distance} />
                  <Stat label="Time" value={shownStats.time} />
                  <Stat label="Elevation" value={shownStats.elevation} />
                </div>
              </div>
              {canReset && (
                <Button
                  variant="link"
                  onClick={resetAndKeepFocus}
                  className="mt-3 h-auto p-0 text-xs text-accent-cyan"
                >
                  Reset filters
                </Button>
              )}
            </>
          )}
        </div>

        {/* Scrolling body for `children`. `overscroll-contain` stops scroll-chaining
            into the map/page behind it. */}
        {/* The filter groups inside title themselves one level below the "Activity filters" heading. */}
        <div className="flex-1 overflow-y-auto overscroll-contain">
          <NextHeadingLevel>{children}</NextHeadingLevel>
        </div>
      </aside>
    </>
  );
}
