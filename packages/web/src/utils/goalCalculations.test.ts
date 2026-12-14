import { describe, it, expect } from "vitest";
import {
  legacyGoalToDisplay,
  buildGoal,
  calculateDesireLine,
  calculateCurrentAverageLine,
  estimateYearEndDistance,
  generateDefaultGoals,
  calculateActualPacing,
  calculateDynamicPacingGoal,
  goalToDisplay,
  goalToStorage,
  toStoredGoals,
  validateGoals,
  type GoalUnitContext,
  type Goals,
} from "./goalCalculations";
import { testGoals } from "./goalTestFixtures";
import type { DistanceEntry } from "../types/activity";

const FIXTURE_NOW = "2025-01-01T00:00:00.000Z";
const defaultOpts = { metric: "distance_meters", startingValue: 2500, now: FIXTURE_NOW };

describe("calculateDesireLine", () => {
  it("generates straight line from 0 to target", () => {
    // 365 miles over 365 days = 1 mile per day
    const line = calculateDesireLine(365, 2025, new Date(Date.UTC(2025, 0, 3)));

    expect(line).toHaveLength(3);
    expect(line[0]!.x).toBe("2025-01-01");
    expect(line[0]!.y).toBeCloseTo(1, 1); // Day 1: 1 mile
    expect(line[1]!.y).toBeCloseTo(2, 1); // Day 2: 2 miles
    expect(line[2]!.y).toBeCloseTo(3, 1); // Day 3: 3 miles
  });

  it("stops at maxDate", () => {
    const line = calculateDesireLine(3650, 2025, new Date(Date.UTC(2025, 0, 5)));
    expect(line).toHaveLength(5);
    expect(line[4]!.x).toBe("2025-01-05");
  });

  it("scales proportionally for full year", () => {
    const line = calculateDesireLine(1000, 2025, new Date(Date.UTC(2025, 11, 31)));
    const lastEntry = line.at(-1)!;
    // Last day should be close to 1000 miles
    expect(lastEntry.y).toBeCloseTo(1000, 0);
  });

  it("handles 0 target distance", () => {
    const line = calculateDesireLine(0, 2025, new Date(Date.UTC(2025, 0, 10)));
    expect(line).toHaveLength(10);
    expect(line[0]!.y).toBe(0);
    expect(line[9]!.y).toBe(0);
  });
});

describe("calculateCurrentAverageLine", () => {
  it("returns empty array for no data", () => {
    const line = calculateCurrentAverageLine([], 2025, new Date());
    expect(line).toEqual([]);
  });

  it("projects current pace to end of year", () => {
    const distanceTraveled = [
      { x: "2025-01-01", y: 10 },
      { x: "2025-01-02", y: 20 },
    ];
    // Average: 10 miles/day (20 miles in 2 days)
    // Projected: 10 * 365 = 3650 miles

    const line = calculateCurrentAverageLine(
      distanceTraveled,
      2025,
      new Date(Date.UTC(2025, 0, 2))
    );

    expect(line.length).toBeGreaterThan(0);
    // Day 1 should be (3650 * 1 / 365) ≈ 10 miles
    expect(line[0]!.y).toBeCloseTo(10, 0);
    // Day 2 should be (3650 * 2 / 365) ≈ 20 miles
    expect(line[1]!.y).toBeCloseTo(20, 0);
  });

  it("handles single day of data", () => {
    const distanceTraveled = [{ x: "2025-01-01", y: 15 }];
    // 15 miles in 1 day = 15 miles/day
    // Projected: 15 * 365 = 5475 miles

    const line = calculateCurrentAverageLine(
      distanceTraveled,
      2025,
      new Date(Date.UTC(2025, 0, 1))
    );

    expect(line).toHaveLength(1);
    expect(line[0]!.y).toBeCloseTo(15, 0);
  });
});

describe("estimateYearEndDistance", () => {
  it("projects current pace to year end", () => {
    const distanceTraveled = [
      { x: "2025-01-01", y: 10 },
      { x: "2025-01-02", y: 20 },
    ];
    // 10 miles/day * 365 days = 3650 miles
    const result = estimateYearEndDistance(distanceTraveled, 2025);
    expect(result).toBeCloseTo(3650, 0);
  });

  it("returns 0 for empty data", () => {
    expect(estimateYearEndDistance([], 2025)).toBe(0);
  });

  it("handles single day of data", () => {
    const distanceTraveled = [{ x: "2025-01-01", y: 15 }];
    // 15 miles/day * 365 days = 5475 miles
    const result = estimateYearEndDistance(distanceTraveled, 2025);
    expect(result).toBeCloseTo(5475, 0);
  });
});

describe("generateDefaultGoals", () => {
  it("generates 3 goals with 100-mile granularity", () => {
    const goals = generateDefaultGoals({
      paceEstimate: 2650,
      granularity: 100,
      ...defaultOpts,
    });
    // 2650 rounds UP to 2700 (Math.ceil(2650 / 100) * 100)
    expect(goals).toHaveLength(3);
    expect(goals[0]?.value).toBe(2600);
    expect(goals[0]?.label).toBe("Conservative");
    expect(goals[1]?.value).toBe(2700);
    expect(goals[1]?.label).toBe("Target");
    expect(goals[2]?.value).toBe(2800);
    expect(goals[2]?.label).toBe("Stretch");
  });

  it("handles exact multiples of 100", () => {
    const goals = generateDefaultGoals({
      paceEstimate: 2500,
      granularity: 100,
      ...defaultOpts,
    });
    expect(goals[0]?.value).toBe(2400);
    expect(goals[1]?.value).toBe(2500);
    expect(goals[2]?.value).toBe(2600);
  });

  it("supports custom granularity", () => {
    const goals = generateDefaultGoals({
      paceEstimate: 2650,
      granularity: 1000,
      ...defaultOpts,
    });
    // Rounds up to 3000
    expect(goals[0]?.value).toBe(2000);
    expect(goals[1]?.value).toBe(3000);
    expect(goals[2]?.value).toBe(4000);
  });

  it("ensures all goals are unique and > 0 for small estimates", () => {
    const goals = generateDefaultGoals({ paceEstimate: 50, granularity: 100, ...defaultOpts });
    // Rounds up to 100. Instead of 0 for conservative (which is invalid),
    // uses half-granularity (50) to ensure all goals are unique and > 0
    expect(goals[0]?.value).toBe(50);
    expect(goals[1]?.value).toBe(100);
    expect(goals[2]?.value).toBe(200);

    // Verify all goals pass validation
    goals.forEach((goal) => {
      expect(goal.value).toBeGreaterThan(0);
    });
    // Verify uniqueness
    const values = goals.map((g) => g.value);
    expect(new Set(values).size).toBe(values.length);
  });

  it("starts from startingValue when nothing has been logged", () => {
    // Simulates cycling with no data: paceEstimate=0, granularity=100, startingValue=2500
    const cyclingGoals = generateDefaultGoals({
      ...defaultOpts,
      paceEstimate: 0,
      granularity: 100,
      startingValue: 2500,
    });
    expect(cyclingGoals[0]?.value).toBe(2400); // Conservative
    expect(cyclingGoals[1]?.value).toBe(2500); // Target
    expect(cyclingGoals[2]?.value).toBe(2600); // Stretch

    // Simulates yoga with no data: paceEstimate=0, granularity=10, startingValue=100
    const yogaGoals = generateDefaultGoals({
      ...defaultOpts,
      paceEstimate: 0,
      granularity: 10,
      startingValue: 100,
    });
    expect(yogaGoals[0]?.value).toBe(90); // Conservative
    expect(yogaGoals[1]?.value).toBe(100); // Target
    expect(yogaGoals[2]?.value).toBe(110); // Stretch

    // Simulates running with no data: paceEstimate=0, granularity=10, startingValue=1000
    const runningGoals = generateDefaultGoals({
      ...defaultOpts,
      paceEstimate: 0,
      granularity: 10,
      startingValue: 1000,
    });
    expect(runningGoals[0]?.value).toBe(990); // Conservative
    expect(runningGoals[1]?.value).toBe(1000); // Target
    expect(runningGoals[2]?.value).toBe(1010); // Stretch
  });

  it("follows a pace below startingValue, which isn't a minimum", () => {
    const values = (paceEstimate: number, granularity: number, startingValue: number) =>
      generateDefaultGoals({ ...defaultOpts, paceEstimate, granularity, startingValue }).map(
        (g) => g.value
      );
    // A runner on pace for 800, and a cyclist on pace for 1,500.
    expect(values(800, 10, 1000)).toEqual([790, 800, 810]);
    expect(values(1500, 100, 2500)).toEqual([1400, 1500, 1600]);
  });

  it("stamps every required proto field on each goal", () => {
    // The shape returned by `generateDefaultGoals` is what the reset button in
    // GoalControls writes to Firestore. Pin every field so no future code path
    // can sneak a partial goal through this constructor.
    const goals = generateDefaultGoals({
      paceEstimate: 1000,
      granularity: 100,
      ...defaultOpts,
    });
    goals.forEach((goal) => {
      expect(goal.id).toEqual(expect.any(String));
      expect(goal.value).toEqual(expect.any(Number));
      expect(goal.label).toEqual(expect.any(String));
      expect(goal.metric).toBe("distance_meters");
      expect(goal.createdAt).toBe(FIXTURE_NOW);
      expect(goal.updatedAt).toBe(FIXTURE_NOW);
    });
  });

  it("respects the provided metric for sport-specific defaults", () => {
    const goals = generateDefaultGoals({
      ...defaultOpts,
      paceEstimate: 100,
      granularity: 10,
      metric: "time_minutes",
    });
    goals.forEach((goal) => {
      expect(goal.metric).toBe("time_minutes");
    });
  });
});

describe("buildGoal", () => {
  it("populates createdAt and updatedAt from the supplied timestamp", () => {
    const goal = buildGoal(
      { id: "1", value: 100, label: "Conservative", metric: "distance_meters" },
      FIXTURE_NOW
    );
    expect(goal.createdAt).toBe(FIXTURE_NOW);
    expect(goal.updatedAt).toBe(FIXTURE_NOW);
  });

  it("defaults the timestamp to the wall clock when not provided", () => {
    const before = Date.now();
    const goal = buildGoal({ id: "1", value: 100, label: "x", metric: "distance_meters" });
    const after = Date.now();
    expect(new Date(goal.createdAt).getTime()).toBeGreaterThanOrEqual(before);
    expect(new Date(goal.createdAt).getTime()).toBeLessThanOrEqual(after);
    expect(goal.createdAt).toBe(goal.updatedAt);
  });
});

describe("validateGoals", () => {
  it("validates correct goals", () => {
    const goals: Goals = testGoals([
      { id: "1", value: 1000 },
      { id: "2", value: 2000 },
      { id: "3", value: 3000 },
    ]);
    const result = validateGoals(goals);
    expect(result.valid).toBe(true);
    expect(result.error).toBeUndefined();
  });

  it("rejects empty goals array", () => {
    const result = validateGoals([]);
    expect(result.valid).toBe(false);
    expect(result.error).toBe("At least one goal required");
  });

  it("rejects more than 5 goals", () => {
    const goals: Goals = testGoals([
      { id: "1", value: 1000 },
      { id: "2", value: 2000 },
      { id: "3", value: 3000 },
      { id: "4", value: 4000 },
      { id: "5", value: 5000 },
      { id: "6", value: 6000 },
    ]);
    const result = validateGoals(goals);
    expect(result.valid).toBe(false);
    expect(result.error).toBe("Maximum 5 goals allowed");
  });

  it("rejects duplicate goal values", () => {
    const goals: Goals = testGoals([
      { id: "1", value: 2000 },
      { id: "2", value: 2000 },
      { id: "3", value: 3000 },
    ]);
    const result = validateGoals(goals);
    expect(result.valid).toBe(false);
    expect(result.error).toBe("All goal values must be unique");
  });

  it("accepts 1-5 goals with unique values", () => {
    const oneGoal: Goals = testGoals([{ id: "1", value: 1000 }]);
    expect(validateGoals(oneGoal).valid).toBe(true);

    const fiveGoals: Goals = testGoals([
      { id: "1", value: 1000 },
      { id: "2", value: 2000 },
      { id: "3", value: 3000 },
      { id: "4", value: 4000 },
      { id: "5", value: 5000 },
    ]);
    expect(validateGoals(fiveGoals).valid).toBe(true);
  });
});

describe("calculateActualPacing", () => {
  it("calculates average pace over time", () => {
    const distanceData: DistanceEntry[] = [
      { x: "2024-01-01", y: 10 }, // Day 1: 10 miles, pace = 10/1 = 10
      { x: "2024-01-02", y: 25 }, // Day 2: 25 miles, pace = 25/2 = 12.5
      { x: "2024-01-03", y: 45 }, // Day 3: 45 miles, pace = 45/3 = 15
    ];

    const pacing = calculateActualPacing(distanceData, new Date(Date.UTC(2024, 0, 3)));

    expect(pacing).toHaveLength(3);
    expect(pacing[0]).toEqual({ x: "2024-01-01", y: 10 });
    expect(pacing[1]).toEqual({ x: "2024-01-02", y: 12.5 });
    expect(pacing[2]).toEqual({ x: "2024-01-03", y: 15 });
  });

  it("respects maxDate cutoff", () => {
    const distanceData: DistanceEntry[] = [
      { x: "2024-01-01", y: 10 },
      { x: "2024-01-02", y: 25 },
      { x: "2024-01-03", y: 45 },
    ];

    const pacing = calculateActualPacing(distanceData, new Date(Date.UTC(2024, 0, 2)));

    expect(pacing).toHaveLength(2);
  });

  it("handles empty distance data", () => {
    const pacing = calculateActualPacing([], new Date(Date.UTC(2024, 11, 31)));
    expect(pacing).toEqual([]);
  });
});

describe("calculateDynamicPacingGoal", () => {
  it("calculates pace needed to reach goal", () => {
    const distanceData: DistanceEntry[] = [
      { x: "2024-01-01", y: 10 }, // 365 days remain, need 2490 more
      { x: "2024-01-02", y: 20 }, // 364 days remain, need 2480 more
    ];

    const pacing = calculateDynamicPacingGoal(
      distanceData,
      2500,
      2024,
      new Date(Date.UTC(2024, 0, 2))
    );

    expect(pacing).toHaveLength(2);
    // Day 1: (2500 - 10) / (366 - 1) = 2490 / 365 ≈ 6.82
    expect(pacing[0]?.y).toBeCloseTo(6.82, 2);
    // Day 2: (2500 - 20) / (366 - 2) = 2480 / 364 ≈ 6.81
    expect(pacing[1]?.y).toBeCloseTo(6.81, 2);
  });

  it("returns 0 pace when goal is already achieved", () => {
    const distanceData: DistanceEntry[] = [
      { x: "2024-01-01", y: 2500 }, // Already at goal
      { x: "2024-01-02", y: 2600 }, // Exceeded goal
    ];

    const pacing = calculateDynamicPacingGoal(
      distanceData,
      2500,
      2024,
      new Date(Date.UTC(2024, 0, 2))
    );

    expect(pacing[0]?.y).toBe(0);
    expect(pacing[1]?.y).toBe(0);
  });

  it("handles near end of year", () => {
    const distanceData: DistanceEntry[] = [{ x: "2024-12-31", y: 2000 }];

    const pacing = calculateDynamicPacingGoal(
      distanceData,
      2500,
      2024,
      new Date(Date.UTC(2024, 11, 31))
    );

    expect(pacing[0]?.y).toBeGreaterThan(0);
  });

  it("handles leap year", () => {
    const distanceData: DistanceEntry[] = [{ x: "2024-01-01", y: 0 }];

    const pacing = calculateDynamicPacingGoal(
      distanceData,
      3660,
      2024,
      new Date(Date.UTC(2024, 0, 1))
    );

    // 2024 is leap year (366 days), need 3660 miles
    // Day 1: (3660 - 0) / (366 - 1) = 3660 / 365 ≈ 10.027
    expect(pacing[0]?.y).toBeCloseTo(10.027, 2);
  });

  it("handles empty distance data", () => {
    const pacing = calculateDynamicPacingGoal([], 2500, 2024, new Date(Date.UTC(2024, 11, 31)));
    expect(pacing).toEqual([]);
  });
});

// The chart hooks (useCumulativeChartData, usePacingChartData) pass maxDate
// UTC-anchored: `Date.UTC(year, 11, 31)` for the full-year view and
// `new Date("YYYY-MM-DD")` for the latest data day. West of UTC (the suite's
// default America/New_York zone), that instant is the previous evening locally,
// so a local-date cutoff dropped the final day.
describe("maxDate cutoff with UTC-anchored dates", () => {
  it("calculateDesireLine reaches Dec 31 in the full-year view", () => {
    const line = calculateDesireLine(1000, 2025, new Date(Date.UTC(2025, 11, 31)));
    expect(line).toHaveLength(365);
    expect(line.at(-1)).toEqual({ x: "2025-12-31", y: 1000 });
  });

  it("calculateDesireLine includes the latest data day", () => {
    const line = calculateDesireLine(365, 2025, new Date("2025-03-10"));
    expect(line.at(-1)!.x).toBe("2025-03-10");
  });

  it("calculateActualPacing includes the latest data day", () => {
    const distanceData: DistanceEntry[] = [
      { x: "2024-01-01", y: 10 },
      { x: "2024-01-02", y: 25 },
      { x: "2024-01-03", y: 45 },
    ];
    const pacing = calculateActualPacing(distanceData, new Date("2024-01-03"));
    expect(pacing.at(-1)).toEqual({ x: "2024-01-03", y: 15 });
  });

  it("calculateDynamicPacingGoal includes Dec 31 in the full-year view", () => {
    const distanceData: DistanceEntry[] = [{ x: "2024-12-31", y: 2000 }];
    const pacing = calculateDynamicPacingGoal(
      distanceData,
      2500,
      2024,
      new Date(Date.UTC(2024, 11, 31))
    );
    expect(pacing.at(-1)!.x).toBe("2024-12-31");
  });
});

describe("goal display ↔ storage round-trip", () => {
  // Goal values come through the UI as integer display units (parseInt in
  // useGoalManager.handleSaveEdit); these tests pin that storage→display
  // and display→storage are inverses up to rounding.
  const cyclingMi: GoalUnitContext = { hasDistance: true, isTime: false, distanceUnit: "miles" };
  const cyclingKm: GoalUnitContext = {
    hasDistance: true,
    isTime: false,
    distanceUnit: "kilometers",
  };
  const yoga: GoalUnitContext = { hasDistance: false, isTime: true, distanceUnit: "miles" };
  const sessions: GoalUnitContext = { hasDistance: false, isTime: false, distanceUnit: "miles" };

  // Realistic per-year goal values across the supported sports.
  const DISTANCE_GOALS_MI = [100, 500, 1000, 2000, 2400, 3000, 5000, 10000];
  const DISTANCE_GOALS_KM = [200, 1000, 1609, 2500, 5000, 10000];
  const TIME_GOALS_HR = [10, 25, 50, 100, 150, 200];
  const SESSION_GOALS = [10, 50, 100, 200];

  it.each(DISTANCE_GOALS_MI)("preserves %d mi after storage round-trip", (mi) => {
    const stored = goalToStorage(mi, cyclingMi);
    expect(goalToDisplay(stored, cyclingMi)).toBe(mi);
  });

  it.each(DISTANCE_GOALS_KM)("preserves %d km after storage round-trip", (km) => {
    const stored = goalToStorage(km, cyclingKm);
    expect(goalToDisplay(stored, cyclingKm)).toBe(km);
  });

  it.each(TIME_GOALS_HR)("preserves %d hours after storage round-trip", (hr) => {
    const stored = goalToStorage(hr, yoga);
    expect(goalToDisplay(stored, yoga)).toBe(hr);
  });

  it.each(SESSION_GOALS)("preserves %d sessions (unitless) after round-trip", (n) => {
    const stored = goalToStorage(n, sessions);
    expect(goalToDisplay(stored, sessions)).toBe(n);
  });

  it("converts between distance units via canonical storage", () => {
    // 1000 mi stored canonically should display as ~1609 km, and vice versa.
    const stored = goalToStorage(1000, cyclingMi);
    expect(goalToDisplay(stored, cyclingKm)).toBe(1609);

    const stored2 = goalToStorage(1609, cyclingKm);
    expect(goalToDisplay(stored2, cyclingMi)).toBe(1000);
  });

  it("stores distance in meters (canonical)", () => {
    // 1 mi = 1609.344 m, rounded to 1609
    expect(goalToStorage(1, cyclingMi)).toBe(1609);
    // 1 km = 1000 m exactly
    expect(goalToStorage(1, cyclingKm)).toBe(1000);
  });

  it("stores time in minutes (canonical)", () => {
    // 1 hr = 60 min
    expect(goalToStorage(1, yoga)).toBe(60);
    expect(goalToStorage(2, yoga)).toBe(120);
  });

  it("leaves session/unitless values unchanged in storage", () => {
    expect(goalToStorage(42, sessions)).toBe(42);
    expect(goalToDisplay(42, sessions)).toBe(42);
  });
});

describe("legacyGoalToDisplay", () => {
  const ctx = (distanceUnit: "miles" | "kilometers", hasDistance = true, isTime = false) => ({
    hasDistance,
    isTime,
    distanceUnit,
  });

  it("reads a distance goal as miles and shows it in the chosen unit", () => {
    expect(legacyGoalToDisplay(3000, ctx("miles"))).toBe(3000);
    expect(legacyGoalToDisplay(3000, ctx("kilometers"))).toBe(4828);
  });

  it("leaves hours and sessions as they were saved", () => {
    expect(legacyGoalToDisplay(250, ctx("kilometers", false, true))).toBe(250);
    expect(legacyGoalToDisplay(150, ctx("kilometers", false, false))).toBe(150);
  });
});

describe("toStoredGoals", () => {
  const miles: GoalUnitContext = { hasDistance: true, isTime: false, distanceUnit: "miles" };
  const hours: GoalUnitContext = { hasDistance: false, isTime: true, distanceUnit: "miles" };
  const shown = (values: [string, number][]) =>
    testGoals(values.map(([id, value]) => ({ id, value, label: id })));

  it("keeps an untouched goal's stored value, which a round trip would re-round", () => {
    // 3,000,000 m isn't a whole mile: it shows as 1,864 mi, which would save as 2,999,817 m.
    const saved = [
      { id: "base", value: 3_000_000 },
      { id: "target", value: 3_500_000 },
    ];

    const stored = toStoredGoals(
      shown([
        ["base", 1864],
        ["target", 2300],
      ]),
      saved,
      miles
    );

    expect(stored.map((g) => g.value)).toEqual([3_000_000, goalToStorage(2300, miles)]);
  });

  it("keeps an untouched time goal that isn't a whole hour", () => {
    // A stored 90 min shows as 2 h; converting it back would save 120.
    const saved = [
      { id: "a", value: 90 },
      { id: "b", value: 600 },
    ];

    const stored = toStoredGoals(
      shown([
        ["a", 2],
        ["b", 11],
      ]),
      saved,
      hours
    );

    expect(stored.map((g) => g.value)).toEqual([90, 660]);
  });

  it("converts a new goal, and carries every other field of the shown goal", () => {
    const saved = [{ id: "a", value: 90 }];
    const [kept, added] = toStoredGoals(
      shown([
        ["a", 2],
        ["new", 5],
      ]),
      saved,
      hours
    );

    expect(added!.value).toBe(300);
    expect(kept).toEqual({ ...shown([["a", 2]])[0], value: 90 });
  });

  it("converts every goal when nothing is saved in canonical units", () => {
    const stored = toStoredGoals(shown([["a", 2]]), [], hours);
    expect(stored.map((g) => g.value)).toEqual([120]);
  });
});
