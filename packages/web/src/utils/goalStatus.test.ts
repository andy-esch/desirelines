import { describe, it, expect } from "vitest";
import { getGoalStatus } from "./goalStatus";

// 146 of 2026's 365 days: an even pace puts a goal of 1,000 at 400 today.
const YEAR = { year: 2026, daysElapsed: 146, isPastYear: false };
const PAST_YEAR = { year: 2025, daysElapsed: 365, isPastYear: true };
const NOT_BEGUN = { ...YEAR, daysElapsed: 0 };
const FIRST_DAY = { ...YEAR, daysElapsed: 1 };
const SECOND_DAY = { ...YEAR, daysElapsed: 2 };

describe("getGoalStatus", () => {
  it.each([
    ["an achieved goal", 1000, YEAR, "achieved"],
    ["110% of today's pace", 440, YEAR, "ahead"],
    ["just under 110%", 439, YEAR, "on-track"],
    ["90%", 360, YEAR, "on-track"],
    ["just under 90%", 359, YEAR, "slightly-behind"],
    ["75%", 300, YEAR, "slightly-behind"],
    ["just under 75%", 299, YEAR, "behind"],
    ["50%", 200, YEAR, "behind"],
    ["just under 50%", 199, YEAR, "far-behind"],
    ["nothing logged, well into the year", 0, YEAR, "far-behind"],
    ["a past year's achieved goal", 1000, PAST_YEAR, "achieved"],
    ["a past year's missed goal", 999, PAST_YEAR, "not-met"],
    ["progress before the year has begun", 5, NOT_BEGUN, "ahead"],
    ["nothing before the year has begun", 0, NOT_BEGUN, null],
    ["progress on the first day", 5, FIRST_DAY, "ahead"],
    ["nothing on the first day", 0, FIRST_DAY, null],
    ["nothing by the second day", 0, SECOND_DAY, "far-behind"],
  ] as const)("reads %s", (_, currentValue, yearContext, expected) => {
    expect(getGoalStatus(currentValue, 1000, yearContext)).toBe(expected);
  });

  it("has no status without a goal", () => {
    expect(getGoalStatus(400, 0, YEAR)).toBeNull();
  });
});
