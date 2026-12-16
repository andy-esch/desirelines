import { useMemo, useState } from "react";
import { useCurrentYear } from "../../hooks/useCurrentYear";
import { useDailySportData } from "../../hooks/useDailySportData";
import { useVisibleSports } from "../../hooks/useVisibleSports";
import { useSportConfig } from "../../hooks/useSportConfig";
import { filterValidSports } from "../../utils/sportConfig";
import { toLocalDateString } from "../../utils/dateUtils";
import { getCalendarRange, type TimeRangeOption } from "../../utils/calendarRange";
import Loader from "../Loader";
import { ErrorState } from "../ErrorState";
import StyledSelect from "../StyledSelect";
import type { TuningParams } from "../../utils/demoDataGenerator";
import { ToggleGroup, ToggleGroupItem } from "../ui/toggle-group";
import { Panel } from "../theme/Panel";
import { formatCount } from "../../utils/units";

interface ActivityCalendarHeatmapProps {
  className?: string | undefined;
  tuningParams?: TuningParams | undefined;
}

/** Time range option for the heatmap */

/** Sport filter mode for the heatmap */
type SportFilterMode = "all" | "visible";

/**
 * A day's color by how many activities it holds: the theme's empty step, then four busier
 * steps fixed across themes (`FIXED_COLORS` in themes/contract.ts).
 */
const INTENSITY_COLORS = [
  "var(--color-intensity-0)", // none
  "var(--color-intensity-1)", // 1
  "var(--color-intensity-2)", // 2-3
  "var(--color-intensity-3)", // 4-5
  "var(--color-intensity-4)", // 6+
] as const;

/**
 * Get color for activity count.
 *
 * Defence in depth: the sole caller already floors its input with `|| 0`, so a
 * non-finite count cannot reach here today. The guard exists because the
 * fallthrough returns the *brightest* bucket — if that `|| 0` were ever removed,
 * a NaN would silently paint a day as the busiest of the year rather than fail.
 */
function getIntensityColor(count: number): string {
  if (!Number.isFinite(count) || count <= 0) return INTENSITY_COLORS[0];
  if (count === 1) return INTENSITY_COLORS[1];
  if (count <= 3) return INTENSITY_COLORS[2];
  if (count <= 5) return INTENSITY_COLORS[3];
  return INTENSITY_COLORS[4];
}

/** Day of week labels (Sun-Sat) */
const DAY_LABELS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];

/** Month labels */
const MONTH_LABELS = [
  "Jan",
  "Feb",
  "Mar",
  "Apr",
  "May",
  "Jun",
  "Jul",
  "Aug",
  "Sep",
  "Oct",
  "Nov",
  "Dec",
];

/**
 * Calendar grid layout constants.
 * These values are tuned for a compact, readable GitHub-style calendar.
 */
/** Size of each day cell in pixels */
const CELL_SIZE = 11;
/** Gap between cells in pixels */
const CELL_GAP = 3;
/** Width reserved for day labels (Sun, Mon, etc.) */
const DAY_LABEL_WIDTH = 28;
/** Height reserved for month labels header */
const HEADER_HEIGHT = 14;

/**
 * Generate weeks for a date range, organized by weeks.
 * Returns array of weeks, each containing 7 days (or nulls for padding).
 */
function generateWeeksForRange(startDate: Date, endDate: Date): (Date | null)[][] {
  const weeks: (Date | null)[][] = [];

  // Find the first day of the first week
  const firstDay = startDate.getDay();

  // Add padding for days before start date
  const firstWeek: (Date | null)[] = Array<Date | null>(firstDay).fill(null);

  // Build weeks
  let currentWeek = firstWeek;
  const current = new Date(startDate);

  while (current <= endDate) {
    currentWeek.push(new Date(current));

    if (currentWeek.length === 7) {
      weeks.push(currentWeek);
      currentWeek = [];
    }

    current.setDate(current.getDate() + 1);
  }

  // Add final partial week with trailing nulls
  if (currentWeek.length > 0) {
    while (currentWeek.length < 7) {
      currentWeek.push(null);
    }
    weeks.push(currentWeek);
  }

  return weeks;
}

/**
 * Get month labels positioned above the calendar.
 * Returns array of { label, weekIndex, year } for months that start in that week.
 */
function getMonthLabels(
  weeks: (Date | null)[][]
): { label: string; weekIndex: number; showYear: boolean; year: number }[] {
  const labels: { label: string; weekIndex: number; showYear: boolean; year: number }[] = [];
  let lastMonthKey = "";
  let lastYear = 0;

  weeks.forEach((week, weekIndex) => {
    // Find the first non-null date in the week
    const firstDate = week.find((d) => d !== null);
    if (firstDate) {
      const month = firstDate.getMonth();
      const year = firstDate.getFullYear();
      const monthKey = `${year}-${month}`;
      if (monthKey !== lastMonthKey) {
        // Show year when it changes (January or first occurrence of a new year)
        const showYear = year !== lastYear;
        labels.push({
          label: MONTH_LABELS[month] ?? "",
          weekIndex,
          showYear,
          year,
        });
        lastMonthKey = monthKey;
        lastYear = year;
      }
    }
  });

  return labels;
}

/**
 * Get available year options for the dropdown.
 * Returns current year back to 2020 (or earlier if needed).
 */
function getYearOptions(currentYear: number): number[] {
  const years: number[] = [];
  for (let year = currentYear; year >= 2020; year--) {
    years.push(year);
  }
  return years;
}

/**
 * GitHub-style activity calendar heatmap showing activity intensity by day.
 * Defaults to trailing 12 months, with dropdown to select specific years.
 * Supports filtering by visible sports or showing all sports.
 */
export default function ActivityCalendarHeatmap({
  className = "",
  tuningParams,
}: ActivityCalendarHeatmapProps) {
  const [timeRange, setTimeRange] = useState<TimeRangeOption>("trailing12");
  const [sportFilter, setSportFilter] = useState<SportFilterMode>("all");
  const currentYear = useCurrentYear();
  const timeRangeOptions = useMemo(
    () => [
      { value: "trailing12", label: "Past 12 months" },
      ...getYearOptions(currentYear).map((year) => ({ value: String(year), label: String(year) })),
    ],
    [currentYear]
  );

  // Get user's visible sports and sport config
  const { visibleSports, isLoading: prefsLoading } = useVisibleSports();
  const { sportConfig, isLoading: configLoading } = useSportConfig();

  // Determine which sports to include based on filter mode
  const allSports = useMemo(() => {
    if (!sportConfig?.sportCategories) {
      return ["cycling", "running", "yoga"]; // Fallback
    }
    return Object.keys(sportConfig.sportCategories);
  }, [sportConfig]);

  const validVisibleSports = useMemo(
    () => filterValidSports(visibleSports, sportConfig),
    [visibleSports, sportConfig]
  );

  const activeSports = sportFilter === "all" ? allSports : validVisibleSports;

  // Calculate date range based on selected option
  const { startDate, endDate, from, to } = useMemo(() => getCalendarRange(timeRange), [timeRange]);

  // Fetch daily data for selected sports
  // Note: year param is used for URL path, but from/to params filter the actual data
  const {
    data,
    isLoading: dataLoading,
    error,
    retry,
  } = useDailySportData({
    year: currentYear,
    from,
    to,
    sports: activeSports,
    tuningParams,
  });

  const isLoading = prefsLoading || configLoading || dataLoading;

  // Build activity count map: date -> total activities across selected sports
  const activityCounts = useMemo(() => {
    const counts: Record<string, number> = {};

    activeSports.forEach((sport) => {
      const sportData = data[sport];
      if (sportData) {
        Object.entries(sportData).forEach(([date, activity]) => {
          // `?? 0`: protojson omits proto3 defaults unless EmitUnpopulated is set, so a
          // DailyActivity with activities: 0 arrives with the field absent. Unguarded,
          // `undefined` poisons this date to NaN, which then propagates through
          // totalActivities into a "NaN activities" header.
          counts[date] = (counts[date] || 0) + (activity.activities ?? 0);
        });
      }
    });

    return counts;
  }, [data, activeSports]);

  // Generate calendar weeks for the date range
  const weeks = useMemo(() => generateWeeksForRange(startDate, endDate), [startDate, endDate]);
  const monthLabels = useMemo(() => getMonthLabels(weeks), [weeks]);

  // Calculate total activities in range
  const totalActivities = useMemo(() => {
    return Object.values(activityCounts).reduce((sum, count) => sum + count, 0);
  }, [activityCounts]);

  // Label for time range
  const rangeLabel = timeRange === "trailing12" ? "past 12 months" : String(timeRange);

  // Dropdown handler
  const handleTimeRangeChange = (value: string) => {
    if (value === "trailing12") {
      setTimeRange("trailing12");
    } else {
      setTimeRange(parseInt(value, 10));
    }
  };

  if (isLoading) {
    return (
      <div className={className}>
        <Panel
          title="Activity Calendar"
          bodyClassName="flex h-[120px] items-center justify-center p-2"
        >
          <Loader size="sm" />
        </Panel>
      </div>
    );
  }

  if (error) {
    return (
      <div className={className}>
        <Panel title="Activity Calendar" bodyClassName="p-4" tone="danger">
          <ErrorState title="Error loading calendar data" onRetry={retry}>
            {error.message}
          </ErrorState>
        </Panel>
      </div>
    );
  }

  return (
    <div className={className}>
      <Panel
        title="Activity Calendar"
        meta={`${totalActivities} activities in ${rangeLabel}`}
        bodyClassName="flex flex-col overflow-auto p-2"
        actions={
          <>
            {/* Sport filter toggle */}
            <ToggleGroup
              value={[sportFilter]}
              onValueChange={(values) =>
                setSportFilter((values[0] as SportFilterMode | undefined) ?? sportFilter)
              }
              aria-label="Sport filter"
              className="p-0.5"
            >
              <ToggleGroupItem value="all" className="px-2 py-0.5 text-xs">
                All
              </ToggleGroupItem>
              <ToggleGroupItem
                value="visible"
                className="px-2 py-0.5 text-xs"
                title={`Show only: ${validVisibleSports.join(", ")}`}
              >
                Visible
              </ToggleGroupItem>
            </ToggleGroup>
            {/* Time range selector */}
            <StyledSelect
              className="h-7 w-auto gap-1 px-2 py-0 text-xs"
              value={timeRange === "trailing12" ? "trailing12" : String(timeRange)}
              onChange={handleTimeRangeChange}
              options={timeRangeOptions}
              aria-label="Select time range"
            />
          </>
        }
      >
        <div
          style={{
            display: "inline-block",
            position: "relative",
            paddingLeft: DAY_LABEL_WIDTH,
            paddingTop: HEADER_HEIGHT,
          }}
        >
          {/* Month labels */}
          <div
            style={{
              position: "absolute",
              top: 0,
              left: DAY_LABEL_WIDTH,
              display: "flex",
              fontSize: "9px",
              color: "var(--color-muted-text)",
              whiteSpace: "nowrap",
            }}
          >
            {monthLabels.map(({ label, weekIndex, showYear, year }) => (
              <div
                key={`${label}-${weekIndex}`}
                style={{
                  position: "absolute",
                  left: weekIndex * (CELL_SIZE + CELL_GAP),
                }}
              >
                {showYear ? `${label} '${String(year).slice(2)}` : label}
              </div>
            ))}
          </div>

          {/* Day labels (Mon, Wed, Fri only for compactness) */}
          <div
            style={{
              position: "absolute",
              top: HEADER_HEIGHT,
              left: 0,
              display: "flex",
              flexDirection: "column",
              fontSize: "9px",
              color: "var(--color-muted-text)",
              gap: CELL_GAP,
            }}
          >
            {DAY_LABELS.map((label, i) => (
              <div
                key={label}
                style={{
                  height: CELL_SIZE,
                  lineHeight: `${CELL_SIZE}px`,
                  visibility: i % 2 === 1 ? "visible" : "hidden", // Only show Mon, Wed, Fri
                }}
              >
                {label}
              </div>
            ))}
          </div>

          {/* Calendar grid */}
          <div
            style={{
              display: "flex",
              gap: CELL_GAP,
            }}
          >
            {weeks.map((week, weekIndex) => (
              <div
                key={weekIndex}
                style={{
                  display: "flex",
                  flexDirection: "column",
                  gap: CELL_GAP,
                }}
              >
                {week.map((date, dayIndex) => {
                  if (!date) {
                    return (
                      <div
                        key={dayIndex}
                        style={{
                          width: CELL_SIZE,
                          height: CELL_SIZE,
                          background: "transparent",
                        }}
                      />
                    );
                  }

                  const dateStr = toLocalDateString(date);
                  const count = activityCounts[dateStr] || 0;
                  const color = getIntensityColor(count);
                  // Color alone can't convey the count to AT; expose the same text the
                  // hover `title` shows as an image label (the cell is a data point).
                  const cellLabel = `${dateStr}: ${formatCount(count, "activity", "activities")}`;

                  return (
                    <div
                      key={dateStr}
                      role="img"
                      aria-label={cellLabel}
                      title={cellLabel}
                      style={{
                        width: CELL_SIZE,
                        height: CELL_SIZE,
                        background: color,
                        border: count === 0 ? "var(--cell-empty-border)" : undefined,
                        borderRadius: "var(--cell-radius)",
                        cursor: "default",
                      }}
                    />
                  );
                })}
              </div>
            ))}
          </div>
        </div>

        {/* Legend */}
        <div
          className="flex items-center justify-end gap-1 mt-2"
          style={{ fontSize: "9px", color: "var(--color-muted-text)" }}
        >
          <span>Less</span>
          {INTENSITY_COLORS.map((color, i) => (
            <div
              key={i}
              style={{
                width: CELL_SIZE,
                height: CELL_SIZE,
                background: color,
                border: i === 0 ? "var(--cell-empty-border)" : undefined,
                borderRadius: "var(--cell-radius)",
              }}
            />
          ))}
          <span>More</span>
        </div>
      </Panel>
    </div>
  );
}
