import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import SportPage from "./SportPage";
import { renderWithRouter } from "../test/renderWithRouter";
import { mockSportConfig } from "../test/fixtures/sportConfig";
import { getUserSettings } from "../utils/units";
import type { MetricsEntry, SportConfig } from "../api/activities";
import {
  GOAL_STORAGE_VERSION,
  type GoalsForYear,
  type Preferences,
} from "../services/userConfigService";

// The page's goals and pace chart run for real here, from the year's metrics to what's on
// screen; SportPage.test.tsx stubs them out.

let metrics: MetricsEntry[] = [];
/** The goals saved for the sport and year; with none, the page suggests some. */
let saved: GoalsForYear | null = null;
const save = vi.fn().mockResolvedValue(undefined);

/** Running with the registry's goal tuning and danger pace, which the shared fixture leaves out. */
const sportConfig: SportConfig = {
  ...mockSportConfig,
  sportCategories: {
    ...mockSportConfig.sportCategories,
    running: {
      ...mockSportConfig.sportCategories.running!,
      goalDefaults: { increment: 10, rounding: 10, defaultValue: 1000 },
      dangerPace: { valuePerDay: 10, unit: "miles" },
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
    goalsForYear: saved ?? suggested,
    loading: false,
    error: null,
    isSaved: saved !== null,
    save,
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
vi.mock("../components/AuthButton", () => ({ default: () => null }));
vi.mock("../components/layout/FilterControls", () => ({ default: () => null }));
vi.mock("../components/charts/CumulativeMetricsChart", () => ({ default: () => null }));

const METERS_PER_MILE = 1609.344;

/** Every day of 2026 up to and including the `days`th, at an even pace per day. */
function evenPace(
  days: number,
  { feet = 0, ...perDay }: { miles: number; activities: number; feet?: number }
): MetricsEntry[] {
  return Array.from({ length: days }, (_, i) => ({
    date: new Date(Date.UTC(2026, 0, i + 1)).toISOString().slice(0, 10),
    distance: (i + 1) * perDay.miles * METERS_PER_MILE,
    time: (i + 1) * perDay.miles * 10,
    elevation: (i + 1) * feet * 0.3048,
    activities: (i + 1) * perDay.activities,
  }));
}

const shownGoals = () =>
  screen
    .getAllByRole("textbox", { name: / value$/ })
    .map((field) => (field as HTMLInputElement).value);

const goalTable = () => screen.getByRole("table", { name: "Goal achievability summary" });

const statuses = () =>
  within(goalTable())
    .getAllByRole("row")
    .slice(1)
    .map((row) => within(row).getAllByRole("cell").at(-1)!.textContent);

const card = (title: string | RegExp) => screen.getByText(title).closest("[data-frame]")!;

/** The next goal's card and the pace card after it, whose title is the only unique one. */
const goalCards = () => {
  const pace = card(/^Pace to /);
  return [pace.previousElementSibling!.textContent, pace.textContent];
};

async function renderSport(sport: string, today: Date, loaded: MetricsEntry[]) {
  vi.setSystemTime(today);
  metrics = loaded;
  await renderWithRouter(<SportPage sport={sport} year="2026" />);
}
const renderRunning = (today: Date, loaded: MetricsEntry[]) =>
  renderSport("running", today, loaded);

const showMetric = (name: string) => userEvent.click(screen.getByRole("button", { name }));

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  localStorage.clear();
  saved = null;
  save.mockClear();
});
afterEach(() => {
  vi.useRealTimers();
});

describe("SportPage goals with none saved", () => {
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
    await showMetric("Sessions");

    expect(shownGoals()).toEqual(["790 miles", "800 miles", "810 miles"]);
  });

  describe("on 1 January with nothing logged", () => {
    const NOTHING = { miles: 0, activities: 0 };

    it("suggests the sport's starting goals, with no status and no year-end estimate", async () => {
      await renderRunning(new Date(2026, 0, 1, 12), evenPace(1, NOTHING));

      expect(shownGoals()).toEqual(["990 miles", "1,000 miles", "1,010 miles"]);
      expect(screen.getByText(/Suggested starting goals\./)).toBeInTheDocument();
      expect(statuses()).toEqual(["—none", "—none", "—none"]);
      expect(screen.getByText("Est. Year-End").parentElement).toHaveTextContent("none");
      expect(screen.getByText(/No Running activities recorded/)).toBeInTheDocument();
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

describe("SportPage saved goals with another metric on show", () => {
  const JULY_19 = new Date(2026, 6, 19, 12); // Day 200 of 365.

  const goal = (value: number, label: string, metric: string) => ({
    id: label,
    value,
    label,
    metric,
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
  });
  const savedGoals = (...goals: ReturnType<typeof goal>[]): GoalsForYear => ({
    goals,
    storageVersion: GOAL_STORAGE_VERSION,
  });

  const everythingAboutGoals = () => ({
    sidebar: shownGoals(),
    cards: goalCards(),
    table: goalTable().textContent,
    warning: screen.queryByRole("alert")?.textContent,
  });

  it.each([
    {
      sport: "running",
      goals: savedGoals(
        goal(900 * METERS_PER_MILE, "Base", "distance_meters"),
        // Needs more than running's 10 miles a day from here, so the table warns.
        goal(3000 * METERS_PER_MILE, "Reach", "distance_meters")
      ),
      unit: "miles",
      others: ["Time", "Elevation", "Sessions"],
    },
    {
      sport: "yoga",
      goals: savedGoals(goal(400 * 60, "Base", "time_minutes")),
      unit: "hours",
      others: ["Sessions"],
    },
  ])("says the same about $sport goals", async ({ sport, goals, unit, others }) => {
    saved = goals;
    await renderSport(sport, JULY_19, evenPace(200, { miles: 5, activities: 1, feet: 300 }));
    const before = everythingAboutGoals();
    expect(before.sidebar[0]).toContain(unit);
    expect(before.cards[1]).toContain(`${unit} / day`);
    expect(before.table).toContain(`${unit}/day`);

    for (const metric of others) {
      await showMetric(metric);
      expect(everythingAboutGoals()).toEqual(before);
    }
  });

  it("still shows the chosen metric's own total", async () => {
    saved = savedGoals(goal(1500 * METERS_PER_MILE, "Base", "distance_meters"));
    await renderRunning(JULY_19, evenPace(200, { miles: 5, activities: 1 }));
    await showMetric("Sessions");

    expect(card("Current # Sessions")).toHaveTextContent("200 sessions");
    expect(screen.getByText("Current").parentElement).toHaveTextContent("200 sessions");
  });

  it("saves an edited goal as the number and unit shown", async () => {
    saved = savedGoals(goal(1500 * METERS_PER_MILE, "Base", "distance_meters"));
    await renderRunning(JULY_19, evenPace(200, { miles: 5, activities: 1 }));
    await showMetric("Elevation");

    const field = screen.getByRole("textbox", { name: "Base value" });
    await userEvent.click(field);
    await userEvent.clear(field);
    await userEvent.type(field, "1600{Enter}");

    expect(field).toHaveValue("1,500 miles"); // The saved goal, until the save comes back.
    const [edited] = (save.mock.calls[0]![0] as GoalsForYear).goals;
    expect(edited!.value / METERS_PER_MILE).toBeCloseTo(1600, 0);
  });

  it.each([
    ["no elevation climbed", (entry: MetricsEntry) => entry],
    ["no elevation recorded at all", ({ elevation: _, ...entry }: MetricsEntry) => entry],
  ])("keeps the goals and doesn't claim an empty year with %s", async (_, entry) => {
    saved = savedGoals(goal(1500 * METERS_PER_MILE, "Base", "distance_meters"));
    await renderRunning(
      JULY_19,
      evenPace(200, { miles: 5, activities: 1 }).map((e) => entry(e) as MetricsEntry)
    );
    await showMetric("Elevation");

    expect(statuses()).toEqual(["Ahead"]);
    expect(goalCards()[0]).toContain("67%");
    expect(screen.queryByText(/No Running activities recorded/)).toBeNull();
  });

  it("doesn't claim an empty year on sessions logged without a distance", async () => {
    saved = savedGoals(goal(1500 * METERS_PER_MILE, "Base", "distance_meters"));
    await renderRunning(JULY_19, evenPace(200, { miles: 0, activities: 1 }));
    expect(screen.queryByText(/No Running activities recorded/)).toBeNull();

    await showMetric("Sessions");
    expect(screen.queryByText(/No Running activities recorded/)).toBeNull();
  });

  it("only draws the danger zone on the metric its limit is in", async () => {
    // 11 miles a day is over running's limit of 10, and so is 300 feet if it's read as miles.
    await renderRunning(JULY_19, evenPace(200, { miles: 11, activities: 1, feet: 300 }));
    expect(screen.getByText("Danger zone")).toBeInTheDocument();

    await showMetric("Elevation");
    expect(screen.getByText(/^Daily Elevation/)).toBeInTheDocument();
    expect(screen.queryByText("Danger zone")).toBeNull();
  });
});
