/**
 * Resolves the sustainable-pace ceiling ("danger zone") for a sport into the
 * user's preferred display units.
 *
 * Source of truth is `sportCategories[sport].dangerPace` in sport_types.json
 * (returned by the public /sports/config endpoint). With none, or for a metric
 * it doesn't measure, the hook returns Infinity, which the UI treats as "no ceiling".
 */
import type { DangerPace } from "../api/activities";
import {
  convertDistance,
  convertElevation,
  convertToMeters,
  METERS_TO_FEET,
  type DistanceUnit,
  type ElevationUnit,
} from "../utils/units";
import { DEFAULT_DANGER_PROXIMITY } from "../utils/chartScaling";
import { useSportConfig } from "./useSportConfig";
import { useUnitSettings } from "./usePreferences";

/** The metric each danger pace unit measures. */
const METRIC_FOR_UNIT: Record<DangerPace["unit"], string> = {
  miles: "distance_meters",
  kilometers: "distance_meters",
  meters: "distance_meters",
  feet: "elevation_meters",
  hours: "time_minutes",
  minutes: "time_minutes",
  sessions: "activities",
};

export function useDangerThresholds() {
  const { sportConfig } = useSportConfig();
  const { distanceUnit, elevationUnit } = useUnitSettings();

  /**
   * The sport's ceiling per day, for data in `metric`: a ceiling in miles has nothing to say
   * about feet climbed. Leave `metric` out for goals, which are in the ceiling's metric.
   */
  const getThreshold = (sport: string, metric?: string): number => {
    const pace = sportConfig?.sportCategories?.[sport]?.dangerPace;
    if (!pace || (metric && METRIC_FOR_UNIT[pace.unit] !== metric)) return Infinity;
    return resolveDangerPace(pace, distanceUnit, elevationUnit);
  };

  // Per-sport proximity for the pacing chart's danger-zone overlay; falls back
  // to the global default when a sport doesn't set `warnAtFraction`.
  const getWarnAtFraction = (sport: string): number => {
    const pace = sportConfig?.sportCategories?.[sport]?.dangerPace;
    return pace?.warnAtFraction ?? DEFAULT_DANGER_PROXIMITY;
  };

  return { getThreshold, getWarnAtFraction };
}

/**
 * Resolve a config-defined dangerPace into the user's display unit.
 * Exported (and isolated from React hooks) so callers can resolve a sport's
 * threshold from a snapshot of sportConfig without re-running the hook.
 */
export function resolveDangerPace(
  pace: DangerPace,
  distanceUnit: DistanceUnit,
  elevationUnit: ElevationUnit
): number {
  switch (pace.unit) {
    case "miles":
    case "kilometers":
    case "meters": {
      const meters = convertToMeters(pace.valuePerDay, pace.unit);
      return roundDp(convertDistance(meters, distanceUnit), 4);
    }
    case "feet": {
      const meters = pace.valuePerDay / METERS_TO_FEET;
      return roundDp(convertElevation(meters, elevationUnit), 4);
    }
    case "hours":
      return pace.valuePerDay;
    case "minutes":
      return pace.valuePerDay / 60;
    case "sessions":
      return pace.valuePerDay;
  }
}

function roundDp(value: number, dp: number): number {
  const factor = 10 ** dp;
  return Math.round(value * factor) / factor;
}
