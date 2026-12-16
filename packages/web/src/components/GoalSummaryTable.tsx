import React from "react";
import type { Goals } from "../utils/goalCalculations";
import { getGoalStatus, GOAL_STATUS_LABELS } from "../utils/goalStatus";
import { GOAL_COLORS } from "../constants/chartColors";
import { formatPercent, formatNumber, type MetricUnit } from "../utils/units";
import { useDangerThresholds } from "../hooks/useDangerThresholds";
import { WarningIcon } from "./icons";
import { StatusSymbol } from "./theme/StatusSymbol";
import { formatDays, getYearElapsedShare, type YearContext } from "../utils/yearContext";
import { Panel } from "./theme/Panel";
import { LoadingValue } from "./theme/LoadingValue";
import { MissingValue } from "./theme/MissingValue";
import { Meter } from "./theme/Meter";
import { Alert } from "./ui/alert";
import { Table } from "./ui/table";

interface GoalSummaryTableProps {
  goals: Goals;
  /** Current cumulative value in the goals' unit. */
  currentValue: number;
  yearContext: YearContext;
  /** The goals' display unit, which needn't be the one the page's charts show. */
  unit: MetricUnit;
  /** Sport key (e.g., "cycling", "yoga") — drives the danger zone threshold lookup. */
  sport: string;
  isLoading?: boolean; // Whether data is still loading
}

const GoalSummaryTable: React.FC<GoalSummaryTableProps> = ({
  goals,
  currentValue,
  yearContext,
  unit,
  sport,
  isLoading = false,
}) => {
  const { year, isPastYear, daysRemaining } = yearContext;
  // Where linear pacing puts you today, as a share of the year: the goal track's pace tick.
  const paceShare = yearContext.shouldShowPacing ? getYearElapsedShare(yearContext) : undefined;

  // Get danger threshold for this sport
  const { getThreshold } = useDangerThresholds();
  const dangerThreshold = getThreshold(sport);

  const calculateDailyPaceNeeded = (goalValue: number): number => {
    if (daysRemaining <= 0) return 0;

    const remaining = Math.max(0, goalValue - currentValue);
    return remaining / daysRemaining;
  };

  // Helper to check if pace is in danger zone
  const isPaceDangerous = (paceNeeded: number): boolean => {
    return paceNeeded > dangerThreshold;
  };

  const calculateProgress = (goalValue: number): number => {
    return goalValue > 0 ? (currentValue / goalValue) * 100 : 0;
  };

  // Sort goals by value for display
  const sortedGoals = [...goals].sort((a, b) => a.value - b.value);

  // Danger state per goal, computed once: row cells look it up by id and the
  // warning banner reuses the aggregate instead of recomputing the pace check.
  const dangerousGoals = isLoading
    ? []
    : sortedGoals.filter((g) => isPaceDangerous(calculateDailyPaceNeeded(g.value)));
  const dangerousGoalIds = new Set(dangerousGoals.map((g) => g.id));
  const hasDangerousGoals = dangerousGoals.length > 0;

  return (
    <Panel title="Goal Achievability Summary" className="mb-8">
      <div className="overflow-x-auto">
        <Table hover className="mb-4">
          <caption className="sr-only">Goal achievability summary</caption>
          <thead>
            <tr>
              <th style={{ width: "10px" }}></th>
              <th>Goal</th>
              <th>Target</th>
              <th>Progress</th>
              <th>Remaining</th>
              {yearContext.shouldShowPacing && <th>Daily Pace Needed</th>}
              <th>Status</th>
            </tr>
          </thead>
          <tbody>
            {sortedGoals.map((goal) => {
              const progress = isLoading ? 0 : calculateProgress(goal.value);
              const remaining = isLoading ? 0 : Math.max(0, goal.value - currentValue);
              const paceNeeded = isLoading ? 0 : calculateDailyPaceNeeded(goal.value);
              const status = isLoading
                ? null
                : getGoalStatus(currentValue, goal.value, yearContext);
              let statusLabel: React.ReactNode = <MissingValue />;
              if (isLoading) statusLabel = "Loading…";
              else if (status) statusLabel = GOAL_STATUS_LABELS[status];
              const isDangerous = dangerousGoalIds.has(goal.id);

              // Find the original index in the unsorted goals array to get the correct color
              const originalIndex = goals.findIndex((g) => g.id === goal.id);
              const goalColor = GOAL_COLORS[originalIndex % GOAL_COLORS.length];

              return (
                <tr
                  key={goal.id}
                  className={isDangerous ? "bg-danger/8 hover:bg-danger/12" : undefined}
                >
                  <td
                    style={{
                      borderLeft: `4px solid ${goalColor}`,
                      padding: "0",
                      width: "10px",
                    }}
                  ></td>
                  <td>
                    <strong>{goal.label || "Unnamed"}</strong>
                  </td>
                  <td>
                    {formatNumber(goal.value)} {unit}
                  </td>
                  <td>
                    <div className="flex min-w-[140px] items-center gap-3">
                      <Meter
                        value={progress / 100}
                        marker={paceShare}
                        color={goalColor}
                        label={`${goal.label || "Unnamed"} progress`}
                        className="grow"
                      />
                      <span className="w-10 shrink-0 text-right tabular-nums">
                        {isLoading ? <LoadingValue /> : formatPercent(progress)}
                      </span>
                    </div>
                  </td>
                  <td>{isLoading ? <LoadingValue /> : `${formatNumber(remaining)} ${unit}`}</td>
                  {yearContext.shouldShowPacing && (
                    <td>
                      {isLoading ? (
                        <LoadingValue />
                      ) : (
                        <span className={isDangerous ? "font-bold text-danger" : ""}>
                          {formatNumber(paceNeeded, 1)} {unit}/day
                          {isDangerous && (
                            <span
                              className="ml-2 inline-flex items-center text-danger"
                              title="This pace exceeds sustainable limits"
                              style={{ cursor: "help" }}
                            >
                              <WarningIcon size={14} aria-hidden="true" />
                              <span className="sr-only">Warning: unsustainable pace</span>
                            </span>
                          )}
                        </span>
                      )}
                    </td>
                  )}
                  <td>
                    <StatusSymbol status={status ?? "no-activity"} label={statusLabel} />
                  </td>
                </tr>
              );
            })}
          </tbody>
        </Table>
      </div>

      {/* Warning banner - only if dangerous goals exist and data is loaded */}
      {hasDangerousGoals && (
        <Alert variant="warning" role="alert" className="mt-6">
          <small>
            <strong>
              <WarningIcon size={12} className="inline mr-1" aria-hidden="true" />
              Warning:
            </strong>{" "}
            Goals marked with <WarningIcon
              size={12}
              className="inline mx-0.5"
              aria-hidden="true"
            />{" "}
            require a pace exceeding{" "}
            <strong>
              {formatNumber(dangerThreshold, 1, { trimZeros: true })} {unit}/day
            </strong>
            , which may be unsustainable. Consider adjusting your targets.
          </small>
        </Alert>
      )}

      {yearContext.shouldShowPacing && (
        <p className="text-muted-text mt-2 mb-0">
          <small>
            {formatDays(daysRemaining)} remaining in {year}
          </small>
        </p>
      )}
      {isPastYear && (
        <p className="text-muted-text mt-2 mb-0">
          <small>Historical year - {year} complete</small>
        </p>
      )}
      {yearContext.isFutureYear && (
        <p className="text-muted-text mt-2 mb-0">
          <small>Future year - planning mode</small>
        </p>
      )}
    </Panel>
  );
};

export default GoalSummaryTable;
