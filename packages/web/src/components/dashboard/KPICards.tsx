import React from "react";
import KPICard from "./KPICard";
import { LoadingValue } from "../theme/LoadingValue";
import { MissingValue } from "../theme/MissingValue";
import { StatRow } from "../theme/Stat";
import type { MetricUnit } from "../../utils/units";
import { formatDays, type YearContext } from "../../utils/yearContext";
import { getMetricDisplayLabel } from "../../config/metricConfig";

export interface KPICardsProps {
  /** Current cumulative value in display units (distance, time, sessions, or elevation). */
  currentValue: number;
  /** Average daily pace in the same units as currentValue. */
  averagePace: number;
  /** Year context (current/past/future year state) */
  yearContext: YearContext;
  /** The goals' display unit, which needn't be the current value's. */
  goalUnit: MetricUnit;
  /** Current cumulative value in the goals' unit. */
  goalCurrentValue: number;
  /** Next goal information */
  nextGoal: {
    label?: string;
    value: number;
  } | null;
  /** Progress towards next goal (0-100%) */
  nextGoalProgress: number;
  /** Gap to next goal */
  nextGoalGap: number;
  /** Pace needed to reach next goal */
  paceNeededForNextGoal: number;
  /** Optional momentum indicator component */
  momentumIndicator?: React.ReactNode;
  /** Unit label (e.g., "mi", "km", "sessions") */
  unit?: MetricUnit;
  /** Active metric ID (e.g., "distance_meters", "time_minutes"). Drives title text. */
  metric?: string | undefined;
  /** Whether data is still loading */
  isLoading?: boolean;
}

/** Derive the "Current ___" card title from the metric ID, with unit-based fallback. */
function getCurrentMetricTitle(metric: string | undefined, unit: MetricUnit): string {
  if (metric === "activities" || unit === "sessions") return "Current # Sessions";
  if (metric) return `Current ${getMetricDisplayLabel(metric)}`;
  if (unit === "hours" || unit === "minutes") return "Current Time";
  return "Current Distance";
}

/**
 * Dashboard KPI cards displaying key training metrics
 *
 * Displays three cards in a row:
 * 1. Current value - Total with average pace and momentum
 * 2. Next Goal - Progress percentage and remaining
 * 3. Pace to Goal - Required daily pace to reach goal
 */
function KPICards({
  currentValue,
  averagePace,
  yearContext,
  goalUnit,
  goalCurrentValue,
  nextGoal,
  nextGoalProgress,
  nextGoalGap,
  paceNeededForNextGoal,
  momentumIndicator,
  unit = "miles", // Default to miles
  metric,
  isLoading = false,
}: KPICardsProps) {
  const metricTitle = getCurrentMetricTitle(metric, unit);
  const hasData = !isLoading && currentValue > 0;
  const hasGoalData = !isLoading && goalCurrentValue > 0;

  // Helper functions for cleaner rendering — all branch on whether there's data
  // first to separate loading/empty state from data display logic. Loading keeps
  // its placeholder; no data is a missing value.
  const noValue = isLoading ? <LoadingValue /> : <MissingValue />;
  const getCurrentValueDisplay = () => {
    if (!hasData) return noValue;
    return (
      <>
        {currentValue.toFixed(0)} <span className="text-lg">{unit}</span>
      </>
    );
  };

  const getCurrentValueSubtitle = () => {
    if (isLoading) return "Loading…";

    if (!hasData) {
      const yearStatus = yearContext.isPastYear
        ? `${yearContext.year} complete · No data available`
        : `${formatDays(yearContext.daysElapsed)} elapsed · No data available`;
      return <>{yearStatus}</>;
    }

    const yearStatus = yearContext.isPastYear
      ? `${yearContext.year} complete`
      : `${formatDays(yearContext.daysElapsed)} elapsed`;

    return (
      <>
        {averagePace.toFixed(1)} {unit} / day avg ·{" "}
        {momentumIndicator && <>{momentumIndicator} · </>}
        {yearStatus}
      </>
    );
  };

  const getNextGoalValue = () => {
    if (!hasGoalData) return noValue;
    return `${nextGoalProgress.toFixed(0)}%`;
  };

  const getNextGoalSubtitle = () => {
    if (isLoading) return "Loading…";
    if (!hasGoalData) return "No data available";

    if (nextGoalGap > 0) {
      return `${nextGoalGap.toFixed(0)} ${goalUnit} to ${nextGoal?.value.toLocaleString()}`;
    }

    if (nextGoal) {
      return `${nextGoal.value.toLocaleString()} ${goalUnit} reached!`;
    }

    return "No goal set";
  };

  const getPaceToGoalValue = () => {
    if (!hasGoalData) return noValue;
    if (yearContext.shouldShowPacing && paceNeededForNextGoal > 0) {
      return paceNeededForNextGoal.toFixed(1);
    }
    return <MissingValue />;
  };

  const getPaceToGoalSubtitle = () => {
    if (isLoading) return "Loading…";
    if (yearContext.isPastYear) return "Historical data";
    if (yearContext.isFutureYear) return "Future year";

    if (paceNeededForNextGoal > 0) {
      return `${goalUnit} / day · ${formatDays(yearContext.daysRemaining)} left`;
    }

    return `${formatDays(yearContext.daysRemaining)} remaining`;
  };

  return (
    <StatRow className="mb-8">
      {/* Current value card */}
      <KPICard
        title={metricTitle}
        value={getCurrentValueDisplay()}
        subtitle={getCurrentValueSubtitle()}
      />

      {/* Next Goal Card */}
      <KPICard
        title={nextGoal?.label || "Next Goal"}
        value={getNextGoalValue()}
        subtitle={getNextGoalSubtitle()}
      />

      {/* Pace to Goal Card: full width on mobile when the row is two cards wide */}
      <KPICard
        title={`Pace to ${nextGoal?.label || "Goal"}`}
        value={getPaceToGoalValue()}
        subtitle={getPaceToGoalSubtitle()}
      />
    </StatRow>
  );
}

export default KPICards;
