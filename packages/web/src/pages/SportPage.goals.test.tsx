import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import SportPage from "./SportPage";
import { renderWithRouter } from "../test/renderWithRouter";
import { mockSportConfig } from "../test/fixtures/sportConfig";
import { getUserSettings } from "../utils/units";
import type { MetricsEntry, SportConfig } from "../api/activities";
import type { Preferences } from "../services/userConfigService";

// The page's goals run for real here, from the year's metrics to the goals and their statuses
// on screen; SportPage.test.tsx stubs them out. Nothing is saved, so the goals are suggestions.

let metrics: MetricsEntry[] = [];

/** Running with the registry's goal tuning, which the shared fixture leaves out. */
const sportConfig: SportConfig = {
  ...mockSportConfig,
  sportCategories: {
    ...mockSportConfig.sportCategories,
    running: {
      ...mockSportConfig.sportCategories.running!,
      goalDefaults: { increment: 10, rounding: 10, defaultValue: 1000 },
    },
  },
};

vi.mock("@tanstack/react-router", async () => {
  const actual = await vi.importActual("@tanstack/react-router");
  return { ...actual, useNavigate: () => vi.fn() };
});
vi.mock("../hooks/useSportData", () => ({
  useSportData: () => ({
    metrics,
    sportConfig,
    isLoading: false,
    error: null,
    retry: vi.fn(),
  }),
}));
vi.mock("../hooks/useSportConfig", () => ({
  useSportConfig: () => ({ sportConfig, isLoading: false, error: null }),
}));
vi.mock("../hooks/useGoals", () => ({
  useGoals: (_year: number, _sport: string, suggested: unknown) => ({
    goalsForYear: suggested,
    loading: false,
    error: null,
    isSaved: false,
    save: vi.fn().mockResolvedValue(undefined),
    isSaving: false,
    saveError: null,
    clearSaveError: vi.fn(),
  }),
}));
vi.mock("../hooks/usePreferences", () => ({
  useUnitSettings: () =>
    getUserSettings({ distanceUnit: "miles", elevationUnit: "feet" } as Preferences),
}));
vi.mock("../hooks/useSidebarSportData", () => ({
  useSidebarSportData: () => ({ availableSports: ["running"], sportCounts: { running: 1 } }),
}));
vi.mock("../hooks/usePriorYearMetrics", () => ({
  usePriorYearMetrics: () => ({ priorMetrics: {} }),
}));
vi.mock("../hooks/useDangerThresholds", () => ({
  useDangerThresholds: () => ({ getThreshold: () => Infinity }),
}));
vi.mock("../components/AuthButton", () => ({ default: () => null }));
vi.mock("../components/layout/FilterControls", () => ({ default: () => null }));
vi.mock("../components/charts/CumulativeMetricsChart", () => ({ default: () => null }));
vi.mock("../components/charts/PacingMetricsChart", () => ({ default: () => null }));

const METERS_PER_MILE = 1609.344;

/** Every day of 2026 up to and including the `days`th, at an even pace per day. */
function evenPace(days: number, perDay: { miles: number; activities: number }): MetricsEntry[] {
  return Array.from({ length: days }, (_, i) => ({
    date: new Date(Date.UTC(2026, 0, i + 1)).toISOString().slice(0, 10),
    distance: (i + 1) * perDay.miles * METERS_PER_MILE,
    time: (i + 1) * perDay.miles * 10,
    elevation: 0,
    activities: (i + 1) * perDay.activities,
  }));
}

const shownGoals = () =>
  screen
    .getAllByRole("textbox", { name: / value$/ })
    .map((field) => (field as HTMLInputElement).value);

const statuses = () =>
  within(screen.getByRole("table", { name: "Goal achievability summary" }))
    .getAllByRole("row")
    .slice(1)
    .map((row) => within(row).getAllByRole("cell").at(-1)!.textContent);

async function renderRunning(today: Date, loaded: MetricsEntry[]) {
  vi.setSystemTime(today);
  metrics = loaded;
  await renderWithRouter(<SportPage sport="running" year="2026" />);
}

describe("SportPage goals with none saved", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["Date"] });
    localStorage.clear();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  // 219 days at 2.19 miles: on pace for 799.35, under running's starting goal of 1,000.
  const AUGUST_7 = new Date(2026, 7, 7, 12);
  const BELOW_STARTING_GOAL = evenPace(219, { miles: 2.19, activities: 1 });

  it("suggests goals around a pace below the sport's starting goal, and says so", async () => {
    await renderRunning(AUGUST_7, BELOW_STARTING_GOAL);

    expect(shownGoals()).toEqual(["790 miles", "800 miles", "810 miles"]);
    expect(screen.getByText(/Suggested from your pace so far\./)).toBeInTheDocument();
  });

  it("keeps the same suggestions when another metric is on show", async () => {
    await renderRunning(AUGUST_7, BELOW_STARTING_GOAL);

    // An activity a day: 365 for the year, which isn't a distance to suggest.
    await userEvent.click(screen.getByRole("button", { name: "Sessions" }));

    expect(shownGoals().map((goal) => parseInt(goal, 10))).toEqual([790, 800, 810]);
  });

  describe("on 1 January with nothing logged", () => {
    const NOTHING = { miles: 0, activities: 0 };

    it("suggests the sport's starting goals, with no status and no year-end estimate", async () => {
      await renderRunning(new Date(2026, 0, 1, 12), evenPace(1, NOTHING));

      expect(shownGoals()).toEqual(["990 miles", "1,000 miles", "1,010 miles"]);
      expect(screen.getByText(/Suggested starting goals\./)).toBeInTheDocument();
      expect(statuses()).toEqual(["—none", "—none", "—none"]);
      expect(screen.getByText("Est. Year-End").parentElement).toHaveTextContent("none");
      expect(screen.getByText(/^1 day elapsed/)).toBeInTheDocument();
    });

    it("gives a status once something is logged, or the day is over", async () => {
      await renderRunning(new Date(2026, 0, 2, 12), evenPace(2, NOTHING));
      expect(statuses()).toEqual(["Far Behind", "Far Behind", "Far Behind"]);
    });

    it("gives a status the same day once something is logged", async () => {
      await renderRunning(new Date(2026, 0, 1, 12), evenPace(1, { miles: 5, activities: 1 }));
      // 5 miles on day one is on pace for 1,825, so the suggestions are near that.
      expect(shownGoals()).toEqual(["1,820 miles", "1,830 miles", "1,840 miles"]);
      expect(statuses()).toEqual(["On Track", "On Track", "On Track"]);
    });
  });
});
