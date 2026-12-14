import { getYearElapsedShare, type YearContext } from "./yearContext";

/** How a goal stands against today's pace or, once its year is over, whether it was met. */
export type GoalPaceStatus =
  "achieved" | "ahead" | "on-track" | "slightly-behind" | "behind" | "far-behind" | "not-met";

export const GOAL_STATUS_LABELS: Record<GoalPaceStatus, string> = {
  achieved: "Achieved",
  ahead: "Ahead",
  "on-track": "On Track",
  "slightly-behind": "Slightly Behind",
  behind: "Behind",
  "far-behind": "Far Behind",
  "not-met": "Not Met",
};

/** The least share of today's pace that earns each status, best first. */
const PACE_THRESHOLDS = [
  ["ahead", 1.1],
  ["on-track", 0.9],
  ["slightly-behind", 0.75],
  ["behind", 0.5],
] as const;

/** Where an even pace through the year puts a goal by the end of today. */
export function getGoalPaceToday(
  goalValue: number,
  yearContext: Pick<YearContext, "year" | "daysElapsed">
): number {
  return goalValue * getYearElapsedShare(yearContext);
}

/**
 * A goal's status, or null when there's nothing to judge: no goal, or nothing logged before
 * the year's first day is over. That day counts as elapsed (see `getYearElapsedShare`), so by
 * pace alone every goal would read as behind from midnight on 1 January.
 *
 * Everything that shows a goal's status uses this, so the dashboard and the sport page agree.
 */
export function getGoalStatus(
  currentValue: number,
  goalValue: number,
  yearContext: Pick<YearContext, "year" | "daysElapsed" | "isPastYear">
): GoalPaceStatus | null {
  if (goalValue <= 0) return null;
  if (currentValue >= goalValue) return "achieved";
  if (yearContext.isPastYear) return "not-met";
  if (currentValue <= 0 && yearContext.daysElapsed <= 1) return null;

  const paceRatio = currentValue / getGoalPaceToday(goalValue, yearContext);
  return PACE_THRESHOLDS.find(([, least]) => paceRatio >= least)?.[0] ?? "far-behind";
}
