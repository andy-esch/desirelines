import { describe, it, expect, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import DashboardHero, { countGoalsOnPace } from "./DashboardHero";
import { createYearContext } from "../../utils/yearContext";
import type { SportGoalData } from "../../hooks/useDashboardGoalData";
import { THEMES } from "../../themes/registry";
import { ThemeStructureProvider } from "../theme/ThemeStructureProvider";

vi.mock("../../hooks/useDashboardGoalData", () => ({ useDashboardGoalData: vi.fn() }));
vi.mock("../../hooks/useWeeklySummary", () => ({
  useWeeklySummary: () => ({ sportTotals: [], weekLabel: "", isLoading: false, error: null }),
}));
vi.mock("../../hooks/useTrailingYearActivityCount", () => ({
  useTrailingYearActivityCount: () => ({ count: 120, isLoading: false }),
}));

import { useDashboardGoalData } from "../../hooks/useDashboardGoalData";

// Halfway through a leap year: linear pacing puts a 1,000 mi goal at 500 mi today.
const HALFWAY = { year: 2028, daysElapsed: 183 };
const FIRST_DAY = { year: 2028, daysElapsed: 1 };

describe("countGoalsOnPace", () => {
  it("counts achieved goals and goals at the on-track share of today's pace", () => {
    expect(
      countGoalsOnPace(
        [
          { currentValue: 1200, targetGoal: 1000 }, // achieved
          { currentValue: 460, targetGoal: 1000 }, // 92% of pace
          { currentValue: 440, targetGoal: 1000 }, // 88% of pace
        ],
        HALFWAY
      )
    ).toEqual({ onPace: 2, total: 3 });
  });

  it("leaves sports without a target out of the total", () => {
    expect(
      countGoalsOnPace(
        [
          { currentValue: 10, targetGoal: 0 },
          { currentValue: 600, targetGoal: 1000 },
        ],
        HALFWAY
      )
    ).toEqual({ onPace: 1, total: 1 });
  });

  it("counts any progress as on pace before pacing expects any", () => {
    expect(
      countGoalsOnPace([{ currentValue: 1, targetGoal: 1000 }], { year: 2028, daysElapsed: 0 })
    ).toEqual({ onPace: 1, total: 1 });
  });

  it("leaves goals with nothing logged on the first day out of the total", () => {
    const sports = [
      { currentValue: 0, targetGoal: 1000 },
      { currentValue: 5, targetGoal: 1000 },
    ];
    expect(countGoalsOnPace(sports, FIRST_DAY)).toEqual({ onPace: 1, total: 1 });
    // Once the day is over, nothing logged counts as behind.
    expect(countGoalsOnPace(sports, { ...FIRST_DAY, daysElapsed: 2 })).toEqual({
      onPace: 1,
      total: 2,
    });
  });
});

describe("DashboardHero goals on pace", () => {
  const sport = (sportId: string, hasGoal: boolean, currentValue = 1200): SportGoalData => ({
    sport: sportId,
    displayName: sportId,
    color: "#000",
    // By default past its whole target, so on pace on any day of the year.
    currentValue,
    hasGoal,
    targetGoal: hasGoal ? 1000 : 0,
    metricUnit: "mi",
    metricType: "distance",
    impactGoal: hasGoal ? 1000 : 0,
    impactGoalLabel: "",
  });

  function renderHero(
    sportData: SportGoalData[],
    yearContext = createYearContext(new Date().getFullYear())
  ) {
    vi.mocked(useDashboardGoalData).mockReturnValue({
      sportData,
      yearContext,
      distanceUnit: "miles",
      isLoading: false,
      error: null,
      retry: vi.fn(),
    });
    render(<DashboardHero />);
    return screen.getByText("Goals on pace").nextElementSibling as HTMLElement;
  }

  it("counts only the sports with a goal", () => {
    expect(renderHero([sport("cycling", true), sport("running", false)])).toHaveTextContent("1/1");
  });

  it("shows the missing value, not 0/0, when no sport has a goal", () => {
    const value = renderHero([sport("cycling", false), sport("running", false)]);
    expect(value).toHaveTextContent("none");
    expect(value).not.toHaveTextContent("/");
  });

  it("shows the missing value, not 0/2, with nothing logged on 1 January", () => {
    const value = renderHero([sport("cycling", true, 0), sport("running", true, 0)], {
      ...createYearContext(new Date().getFullYear()),
      daysElapsed: 1,
    });
    expect(value).toHaveTextContent("none");
    expect(value).not.toHaveTextContent("/");
  });
});

describe("DashboardHero heroNumberFrame", () => {
  // The frame each number's label and value share.
  function frames(heroNumberFrame: "plain" | "card") {
    vi.mocked(useDashboardGoalData).mockReturnValue({
      sportData: [],
      yearContext: createYearContext(new Date().getFullYear()),
      distanceUnit: "miles",
      isLoading: false,
      error: null,
      retry: vi.fn(),
    });
    const { unmount } = render(
      <ThemeStructureProvider structure={{ ...THEMES[0].structure, heroNumberFrame }}>
        <DashboardHero />
      </ThemeStructureProvider>
    );
    const result = ["This week", "Activities · 12 mo", "Goals on pace"].map(
      (label) => screen.getByText(label).parentElement!.className
    );
    unmount();
    return result;
  }

  it("frames every number in a gradient-edged card only when the theme asks", () => {
    for (const frame of frames("card")) expect(frame).toContain("--hero-card-edge");
    for (const frame of frames("plain")) expect(frame).not.toContain("--hero-card-edge");
  });
});
