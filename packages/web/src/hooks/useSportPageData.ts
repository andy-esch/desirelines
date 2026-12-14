/**
 * useSportPageData - Encapsulates all data logic for the authenticated sport page.
 *
 * Handles: data fetching, unit conversion, metric selection, goal management,
 * momentum tracking, sidebar data, and year context.
 *
 * Extracted from SportPage.tsx to keep the page component thin (~20 lines).
 *
 * Memoization strategy (React Compiler hybrid):
 *
 * Most derivations are left unmemoized — the React Compiler handles these.
 * Exception where explicit memoization is retained:
 *   - defaultGoalsForYear (useMemo): contains new Date().toISOString() calls that
 *     produce fresh values each render, making the object perpetually unstable.
 *     With nothing saved it is the goals the page shows, so an unstable one would
 *     re-run everything keyed on the goals (the metric check) on
 *     every render. The compiler's preserve-manual-memoization rule is suppressed
 *     here since the compiler cannot auto-memoize impure Date() calls.
 */
import { useState, useMemo, useEffect, useRef } from "react";
import {
  convertDistance,
  convertElevation,
  getDisplayUnitForMetric,
  minutesToHours,
  type MetricUnit,
  type DistanceUnit,
  type ElevationUnit,
} from "../utils/units";
import {
  generateDefaultGoals,
  estimateYearEndDistance,
  toDisplayGoal,
  toStoredGoal,
  toStoredGoals,
  type GoalUnitContext,
  type Goals,
} from "../utils/goalCalculations";
import { useGoals } from "./useGoals";
import { useUnitSettings } from "./usePreferences";
import { useTrainingMomentum } from "./useTrainingMomentum";
import { useGoalStats } from "./useGoalStats";
import { useSportData } from "./useSportData";
import { useSidebarSportData } from "./useSidebarSportData";
import { usePriorYearMetrics } from "./usePriorYearMetrics";
import { getMetricConfig, getMetricFieldName } from "../config/metricConfig";
import { getSportMetrics, getPrimaryMetric, isTimeSport } from "../utils/sportConfig";
import { GOAL_STORAGE_VERSION, type GoalsForYear } from "../services/userConfigService";
import { calculateAveragePace } from "../utils/dateCalculations";
import type { DistanceEntry } from "../types/activity";
import type { SportMetrics } from "../api/activities";
import { createYearContext, type YearContext } from "../utils/yearContext";
import { logger } from "../lib/logger";

export interface SportPageData {
  // Core
  currentYear: number;
  yearContext: YearContext;

  // Data
  chartData: DistanceEntry[];
  currentValue: number;
  /** Year-end estimate at the current pace, in the active metric; 0 with nothing logged. */
  estimatedYearEnd: number;
  isLoading: boolean;
  error: Error | null;
  retry: () => void;

  // Units
  unit: MetricUnit;

  // Sport metrics
  /** Sport's primary metric (e.g. "distance_meters"). Required by GoalControls
   * so newly-added goals carry the right `metric` from creation. */
  primaryMetric: string;

  // Goals
  goals: Goals;
  /**
   * Year-end estimate at the current pace in the goals' own metric, whichever metric the page
   * shows; 0 with nothing logged. Suggested and added goals start from it.
   */
  goalPaceEstimate: number;
  chartGoals: Goals;
  onGoalsChange: (goals: Goals) => Promise<void>;
  /**
   * The goals shown are suggestions (this year's pace, or starting goals), with none saved
   * for the sport and year. False while the goals load.
   */
  goalsSuggested: boolean;
  /** Save the suggested goals as they are. */
  onSaveSuggestedGoals: () => Promise<void>;
  /**
   * The saved goals couldn't be loaded, so none are shown and none can be changed: a save
   * now could put suggestions or an edit over goals that are saved.
   */
  goalsUnavailable: boolean;
  isGoalsSaving: boolean;
  goalsSaveError: Error | null;
  clearGoalsSaveError?: () => void;

  // Goal stats
  nextGoal: ReturnType<typeof useGoalStats>["nextGoal"];
  nextGoalProgress: number;
  nextGoalGap: number;
  paceNeededForNextGoal: number;

  // Pace & momentum
  averagePace: number;
  momentumLevel: ReturnType<typeof useTrainingMomentum>["momentumLevel"];
  trainingMomentum: ReturnType<typeof useTrainingMomentum>["trainingMomentum"];

  // Sidebar
  availableSports: string[];
  sportCounts: Record<string, number>;

  // Metric selector
  availableMetrics: string[];
  activeMetric: string;
  onMetricChange: (metric: string) => void;

  // Prior years
  priorYearData: Record<number, DistanceEntry[]>;
  showPriorYears: boolean;
  onPriorYearsChange: (show: boolean) => void;
}

/** Convert raw sport metrics to chart-ready DistanceEntry[] based on the active metric and user settings. */
export function convertMetricsToChartData(
  metrics: SportMetrics,
  activeMetric: string,
  userSettings: { distanceUnit: DistanceUnit; elevationUnit: ElevationUnit }
): DistanceEntry[] {
  const fieldName = getMetricFieldName(activeMetric);

  return metrics
    .filter((entry) => entry[fieldName] !== undefined)
    .map((entry) => {
      const rawValue = entry[fieldName]!;

      let convertedValue: number;
      switch (activeMetric) {
        case "distance_meters":
          convertedValue = convertDistance(rawValue, userSettings.distanceUnit);
          break;
        case "elevation_meters":
          convertedValue = convertElevation(rawValue, userSettings.elevationUnit);
          break;
        case "time_minutes":
          convertedValue = minutesToHours(rawValue);
          break;
        case "activities":
        default:
          convertedValue = rawValue;
          break;
      }

      return { x: entry.date, y: convertedValue };
    });
}

export function useSportPageData(sport: string, year: number): SportPageData {
  const [metricSelection, setMetricSelection] = useState<{
    sport: string;
    metric: string;
  } | null>(null);
  const [showPriorYears, setShowPriorYears] = useState(false);

  // Fetch sport metrics and config
  const { metrics, sportConfig, isLoading, error, retry } = useSportData(year, sport);

  // Fetch sidebar sport data (available sports and counts)
  const { availableSports, sportCounts } = useSidebarSportData(year);

  const userSettings = useUnitSettings();

  // Determine sport type and primary metric
  const sportInfo = sportConfig?.sportCategories?.[sport] ?? null;
  const primaryMetric = getPrimaryMetric(sport, sportConfig);
  const availableMetrics = getSportMetrics(sport, sportConfig);
  const isTime = isTimeSport(sport, sportConfig);

  // Derive active metric: use selection if it's for the current sport, otherwise fall back to primary
  const activeMetric = metricSelection?.sport === sport ? metricSelection.metric : primaryMetric;

  // Determine the unit label based on selected metric
  const metricUnit: MetricUnit = getDisplayUnitForMetric(
    activeMetric,
    userSettings,
    sportInfo?.hasDistance ? userSettings.distanceUnit : "sessions"
  );

  // Convert metrics to chart data format based on selected metric
  const toChartData = (metric: string): DistanceEntry[] =>
    metrics && sportInfo ? convertMetricsToChartData(metrics, metric, userSettings) : [];
  const chartData = toChartData(activeMetric);

  // Fetch prior year metrics (only when toggle is on)
  const { priorMetrics } = usePriorYearMetrics({
    currentYear: year,
    sport,
    enabled: showPriorYears,
  });

  // Convert each prior year's metrics to chart data
  const priorYearData: Record<number, DistanceEntry[]> = {};
  if (showPriorYears) {
    for (const [yearStr, priorMetric] of Object.entries(priorMetrics)) {
      const converted = convertMetricsToChartData(priorMetric, activeMetric, userSettings);
      if (converted.length > 0) {
        priorYearData[Number(yearStr)] = converted;
      }
    }
  }

  // For goals, always use the sport's primary metric config
  const primaryMetricConfig = getMetricConfig(sport, sportConfig);

  // Check if we're viewing the primary metric (for goal visibility)
  const isViewingPrimaryMetric = activeMetric === primaryMetric;

  // Calculate current values
  const estimatedYearEnd = estimateYearEndDistance(chartData, year);

  // Goals are in the primary metric, so their estimate can't come from the metric on show:
  // a year's session count would otherwise be suggested as miles.
  const goalPaceEstimate = isViewingPrimaryMetric
    ? estimatedYearEnd
    : estimateYearEndDistance(toChartData(primaryMetric), year);

  const currentValue = chartData.length === 0 ? 0 : (chartData[chartData.length - 1]?.y ?? 0);

  // Capture mutable property accesses into stable locals for the React Compiler.
  // Without this, the compiler sees `userSettings.distanceUnit` and `sportInfo?.hasDistance`
  // as properties on mutable objects that could change between the memo check and usage.
  const distanceUnit = userSettings.distanceUnit;
  const hasDistance = sportInfo?.hasDistance ?? false;

  // Destructure the metric-config primitives the memo needs. getMetricConfig
  // returns a fresh object for override-sports, so depending on the whole
  // object below would defeat the memo (Object.is fails every render). Depend
  // on these stable primitives instead.
  const { roundingFactor, defaultGoalValue } = primaryMetricConfig;

  // Goals management
  // Explicit useMemo: contains new Date().toISOString() which would make the object
  // perpetually unstable. With nothing saved these are the goals shown, and the effects
  // keyed on the goals would re-run on every render.
  const defaultGoalsForYear: GoalsForYear = useMemo(() => {
    const now = new Date().toISOString();
    const goalMetric = getPrimaryMetric(sport, sportConfig);
    // generateDefaultGoals now stamps metric/createdAt/updatedAt itself, so the
    // map below only converts display→storage units.
    const generatedGoals = generateDefaultGoals({
      paceEstimate: goalPaceEstimate,
      metric: goalMetric,
      granularity: roundingFactor,
      startingValue: defaultGoalValue,
      now,
    });
    const ctx: GoalUnitContext = { hasDistance, isTime, distanceUnit };

    return {
      goals: generatedGoals.map((goal) => toStoredGoal(goal, ctx)),
      storageVersion: GOAL_STORAGE_VERSION,
    };
    /* eslint-disable react-hooks/preserve-manual-memoization -- intentional: new Date() is impure, compiler can't auto-memoize */
  }, [
    goalPaceEstimate,
    roundingFactor,
    defaultGoalValue,
    hasDistance,
    distanceUnit,
    isTime,
    sport,
    sportConfig,
  ]);
  /* eslint-enable react-hooks/preserve-manual-memoization */

  const {
    goalsForYear: goalsData,
    loading: goalsLoading,
    isSaved: goalsSaved,
    error: goalsError,
    save: updateGoals,
    isSaving: isGoalsSaving,
    saveError: goalsSaveError,
    clearSaveError: clearGoalsSaveError,
  } = useGoals(year, sport, defaultGoalsForYear);

  // What's saved isn't known when the goals couldn't be loaded: `goalsData` is then the
  // default standing in, which must be neither shown as goals nor saved.
  const goalsUnavailable = goalsError !== null && !goalsSaved;
  const knownGoals = goalsUnavailable ? null : goalsData;

  // Warn once per distinct goal when its stored `metric` disagrees with the
  // sport's primary metric (catches stale data, e.g. a goal copied across
  // sports). Lives in an effect — not the render-path map below — so a standing
  // mismatch logs once rather than on every render (twice per mount under
  // StrictMode), and render stays a pure function.
  const warnedMetricMismatchRef = useRef<Set<string>>(new Set());
  useEffect(() => {
    knownGoals?.goals?.forEach((g) => {
      if (g.metric && g.metric !== primaryMetric) {
        const key = `${sport}/${year}/${g.id}`;
        if (!warnedMetricMismatchRef.current.has(key)) {
          warnedMetricMismatchRef.current.add(key);
          logger.warn(
            `[useSportPageData] Goal ${g.id} for ${sport}/${year} has metric=${g.metric} but sport primary metric is ${primaryMetric}`
          );
        }
      }
    });
  }, [knownGoals, primaryMetric, sport, year]);

  // Convert goals from storage units to display units for UI.
  // Carries all proto fields through to the display layer so a later write
  // doesn't need to re-derive metric/createdAt/updatedAt — closes the bolt-on
  // gap from harden-user-config-goal-data-integrity #2.
  const goalCtx: GoalUnitContext = { hasDistance, isTime, distanceUnit };
  const goals: Goals = knownGoals?.goals
    ? knownGoals.goals.map((g) => toDisplayGoal(g, goalCtx))
    : [];

  // Handle goals change: pure unit conversion. All proto metadata
  // (metric/createdAt/updatedAt) is already on each Goal — useGoalManager
  // stamps it on creation and refreshes `updatedAt` on every mutation. This
  // hook no longer fabricates fields, which means any code path that calls
  // updateGoals with malformed data will surface the bug here (and via the
  // write-side schema guard in UserConfigService) instead of silently
  // persisting partial records.
  const handleGoalsChange = async (newGoals: Goals) => {
    // Untouched goals keep their stored values (see toStoredGoals). Every account section
    // is canonical: the last legacy ones were stamped before the migration was retired.
    const updatedGoalsForYear: GoalsForYear = {
      goals: toStoredGoals(newGoals, knownGoals?.goals ?? [], goalCtx),
      storageVersion: GOAL_STORAGE_VERSION,
    };
    await updateGoals(updatedGoalsForYear);
  };

  // Year context and pacing
  const yearContext = createYearContext(year);
  const averagePace = calculateAveragePace(currentValue, year);

  // Goal stats
  const { nextGoal, nextGoalProgress, nextGoalGap, paceNeededForNextGoal } = useGoalStats(
    goals,
    currentValue,
    yearContext.daysRemaining
  );

  // Momentum
  const { momentumLevel, trainingMomentum } = useTrainingMomentum(chartData, averagePace);

  return {
    currentYear: year,
    yearContext,
    chartData,
    currentValue,
    estimatedYearEnd,
    isLoading,
    error,
    retry,
    unit: metricUnit,
    primaryMetric,
    goals,
    goalPaceEstimate,
    chartGoals: isViewingPrimaryMetric ? goals : [],
    onGoalsChange: handleGoalsChange,
    goalsSuggested: !goalsLoading && goalsError === null && !goalsSaved,
    onSaveSuggestedGoals: () => updateGoals(defaultGoalsForYear),
    goalsUnavailable,
    isGoalsSaving,
    goalsSaveError,
    clearGoalsSaveError,
    nextGoal,
    nextGoalProgress,
    nextGoalGap,
    paceNeededForNextGoal,
    averagePace,
    momentumLevel,
    trainingMomentum,
    availableSports,
    sportCounts,
    availableMetrics,
    activeMetric,
    onMetricChange: (metric: string) => setMetricSelection({ sport, metric }),
    priorYearData,
    showPriorYears,
    onPriorYearsChange: setShowPriorYears,
  };
}
