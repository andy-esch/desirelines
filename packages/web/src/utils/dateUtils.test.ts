import { describe, it, expect } from "vitest";
import {
  toLocalDateString,
  toUtcDateString,
  parseLocalDate,
  parseLocalDateStrict,
  getTodayUtcAnchored,
  getTodayLocalMidnight,
  addDays,
  formatDisplayDate,
  formatActivityDate,
  generateDateRange,
} from "./dateUtils";

describe("toLocalDateString", () => {
  it("formats a date as YYYY-MM-DD", () => {
    const date = new Date(2026, 0, 15); // Jan 15, 2026
    expect(toLocalDateString(date)).toBe("2026-01-15");
  });

  it("pads single-digit months and days", () => {
    const date = new Date(2026, 0, 5); // Jan 5, 2026
    expect(toLocalDateString(date)).toBe("2026-01-05");

    const date2 = new Date(2026, 8, 9); // Sep 9, 2026
    expect(toLocalDateString(date2)).toBe("2026-09-09");
  });

  it("handles end of year", () => {
    const date = new Date(2026, 11, 31); // Dec 31, 2026
    expect(toLocalDateString(date)).toBe("2026-12-31");
  });

  it("handles beginning of year", () => {
    const date = new Date(2026, 0, 1); // Jan 1, 2026
    expect(toLocalDateString(date)).toBe("2026-01-01");
  });

  it("ignores time component", () => {
    const morning = new Date(2026, 0, 15, 6, 30);
    const evening = new Date(2026, 0, 15, 23, 59);
    expect(toLocalDateString(morning)).toBe("2026-01-15");
    expect(toLocalDateString(evening)).toBe("2026-01-15");
  });
});

describe("toUtcDateString", () => {
  // The suite runs in America/New_York, where local getters read these as the day before.
  it("keeps the UTC day of a UTC-anchored date", () => {
    expect(toUtcDateString(new Date(Date.UTC(2026, 11, 31)))).toBe("2026-12-31");
    expect(toUtcDateString(new Date("2026-01-05"))).toBe("2026-01-05");
  });

  it("differs from toLocalDateString west of UTC", () => {
    expect(toLocalDateString(new Date("2026-01-05"))).toBe("2026-01-04");
  });
});

describe("parseLocalDate", () => {
  it("parses valid YYYY-MM-DD string", () => {
    const result = parseLocalDate("2026-01-15");
    expect(result).not.toBeNull();
    expect(result!.getFullYear()).toBe(2026);
    expect(result!.getMonth()).toBe(0); // January
    expect(result!.getDate()).toBe(15);
  });

  it("creates date at local midnight", () => {
    const result = parseLocalDate("2026-01-15");
    expect(result).not.toBeNull();
    expect(result!.getHours()).toBe(0);
    expect(result!.getMinutes()).toBe(0);
    expect(result!.getSeconds()).toBe(0);
  });

  it("returns null for invalid format", () => {
    expect(parseLocalDate("2026/01/15")).toBeNull();
    expect(parseLocalDate("01-15-2026")).toBeNull();
    expect(parseLocalDate("2026-1-15")).toBeNull();
    expect(parseLocalDate("2026-01-5")).toBeNull();
    expect(parseLocalDate("invalid")).toBeNull();
    expect(parseLocalDate("")).toBeNull();
  });

  it("returns null for invalid month", () => {
    expect(parseLocalDate("2026-13-15")).toBeNull();
    expect(parseLocalDate("2026-00-15")).toBeNull();
  });

  it("returns null for invalid day", () => {
    expect(parseLocalDate("2026-01-32")).toBeNull();
    expect(parseLocalDate("2026-01-00")).toBeNull();
  });

  it("returns null for impossible dates like Feb 30", () => {
    expect(parseLocalDate("2026-02-30")).toBeNull();
    expect(parseLocalDate("2026-02-29")).toBeNull(); // 2026 is not a leap year
  });

  it("handles leap year correctly", () => {
    expect(parseLocalDate("2024-02-29")).not.toBeNull(); // 2024 is a leap year
    expect(parseLocalDate("2024-02-29")!.getDate()).toBe(29);
  });

  it("roundtrips with toLocalDateString", () => {
    const original = new Date(2026, 5, 20); // June 20, 2026
    const dateStr = toLocalDateString(original);
    const parsed = parseLocalDate(dateStr);
    expect(parsed).not.toBeNull();
    expect(toLocalDateString(parsed!)).toBe(dateStr);
  });
});

describe("parseLocalDateStrict", () => {
  it("returns Date for valid input", () => {
    const result = parseLocalDateStrict("2026-01-15");
    expect(result.getFullYear()).toBe(2026);
    expect(result.getMonth()).toBe(0);
    expect(result.getDate()).toBe(15);
  });

  it("throws for invalid input", () => {
    expect(() => parseLocalDateStrict("invalid")).toThrow(
      'Invalid date string: "invalid". Expected YYYY-MM-DD format.'
    );
  });

  it("throws for invalid date like Feb 30", () => {
    expect(() => parseLocalDateStrict("2026-02-30")).toThrow();
  });
});

describe("getTodayUtcAnchored", () => {
  it("returns a Date object at UTC midnight", () => {
    const result = getTodayUtcAnchored();
    expect(result).toBeInstanceOf(Date);
    expect(result.getUTCHours()).toBe(0);
    expect(result.getUTCMinutes()).toBe(0);
    expect(result.getUTCSeconds()).toBe(0);
    expect(result.getUTCMilliseconds()).toBe(0);
  });

  it("matches the current local calendar date, read via UTC methods", () => {
    const now = new Date();
    const result = getTodayUtcAnchored();
    expect(result.getUTCFullYear()).toBe(now.getFullYear());
    expect(result.getUTCMonth()).toBe(now.getMonth());
    expect(result.getUTCDate()).toBe(now.getDate());
  });
});

describe("getTodayLocalMidnight", () => {
  it("returns a Date object at local midnight", () => {
    const result = getTodayLocalMidnight();
    expect(result).toBeInstanceOf(Date);
    expect(result.getHours()).toBe(0);
    expect(result.getMinutes()).toBe(0);
    expect(result.getSeconds()).toBe(0);
    expect(result.getMilliseconds()).toBe(0);
  });

  it("matches the current local calendar date, read via local methods", () => {
    const now = new Date();
    const result = getTodayLocalMidnight();
    expect(result.getFullYear()).toBe(now.getFullYear());
    expect(result.getMonth()).toBe(now.getMonth());
    expect(result.getDate()).toBe(now.getDate());
  });

  it("is safe with the local-time helpers: toLocalDateString round-trips to today", () => {
    // The reason this variant exists. In a UTC-negative timezone (the suite is pinned
    // to one — see vite.config.ts), the UTC-anchored variant would fail this, since
    // toLocalDateString reads its UTC-midnight instant back as the previous local day.
    expect(toLocalDateString(getTodayLocalMidnight())).toBe(toLocalDateString(new Date()));
    expect(toLocalDateString(addDays(getTodayLocalMidnight(), -1))).not.toBe(
      toLocalDateString(new Date())
    );
  });
});

describe("addDays", () => {
  it("adds positive days", () => {
    const date = new Date(2026, 0, 15); // Jan 15
    const result = addDays(date, 7);
    expect(result.getDate()).toBe(22);
    expect(result.getMonth()).toBe(0);
  });

  it("subtracts with negative days", () => {
    const date = new Date(2026, 0, 15); // Jan 15
    const result = addDays(date, -7);
    expect(result.getDate()).toBe(8);
    expect(result.getMonth()).toBe(0);
  });

  it("handles month boundaries", () => {
    const date = new Date(2026, 0, 30); // Jan 30
    const result = addDays(date, 5);
    expect(result.getMonth()).toBe(1); // February
    expect(result.getDate()).toBe(4);
  });

  it("handles year boundaries", () => {
    const date = new Date(2025, 11, 30); // Dec 30, 2025
    const result = addDays(date, 5);
    expect(result.getFullYear()).toBe(2026);
    expect(result.getMonth()).toBe(0); // January
    expect(result.getDate()).toBe(4);
  });

  it("does not mutate original date", () => {
    const date = new Date(2026, 0, 15);
    const originalTime = date.getTime();
    addDays(date, 7);
    expect(date.getTime()).toBe(originalTime);
  });

  it("handles zero days", () => {
    const date = new Date(2026, 0, 15);
    const result = addDays(date, 0);
    expect(toLocalDateString(result)).toBe(toLocalDateString(date));
  });
});

describe("formatDisplayDate", () => {
  it("formats with default options (short month, numeric day)", () => {
    const date = new Date(2026, 0, 15);
    expect(formatDisplayDate(date)).toBe("Jan 15");
  });

  it("accepts custom format options", () => {
    const date = new Date(2026, 0, 15);
    const result = formatDisplayDate(date, {
      weekday: "short",
      month: "short",
      day: "numeric",
    });
    expect(result).toContain("Jan");
    expect(result).toContain("15");
  });

  it("handles different months", () => {
    expect(formatDisplayDate(new Date(2026, 5, 20))).toBe("Jun 20");
    expect(formatDisplayDate(new Date(2026, 11, 25))).toBe("Dec 25");
  });
});

describe("generateDateRange", () => {
  it("generates all dates in range (inclusive)", () => {
    const result = generateDateRange("2026-01-01", "2026-01-05");
    expect(result).toEqual(["2026-01-01", "2026-01-02", "2026-01-03", "2026-01-04", "2026-01-05"]);
  });

  it("returns single date when from equals to", () => {
    const result = generateDateRange("2026-01-15", "2026-01-15");
    expect(result).toEqual(["2026-01-15"]);
  });

  it("returns empty array for invalid from date", () => {
    const result = generateDateRange("invalid", "2026-01-05");
    expect(result).toEqual([]);
  });

  it("returns empty array for invalid to date", () => {
    const result = generateDateRange("2026-01-01", "invalid");
    expect(result).toEqual([]);
  });

  it("returns empty array when from is after to", () => {
    const result = generateDateRange("2026-01-10", "2026-01-05");
    expect(result).toEqual([]);
  });

  it("handles month boundaries", () => {
    const result = generateDateRange("2026-01-30", "2026-02-02");
    expect(result).toEqual(["2026-01-30", "2026-01-31", "2026-02-01", "2026-02-02"]);
  });

  it("handles year boundaries", () => {
    const result = generateDateRange("2025-12-30", "2026-01-02");
    expect(result).toEqual(["2025-12-30", "2025-12-31", "2026-01-01", "2026-01-02"]);
  });

  it("handles leap year February", () => {
    const result = generateDateRange("2024-02-28", "2024-03-01");
    expect(result).toEqual(["2024-02-28", "2024-02-29", "2024-03-01"]);
  });

  it("handles two-week range (typical sparkline use case)", () => {
    const result = generateDateRange("2026-01-01", "2026-01-14");
    expect(result).toHaveLength(14);
    expect(result[0]).toBe("2026-01-01");
    expect(result[13]).toBe("2026-01-14");
  });
});

describe("formatActivityDate", () => {
  it("formats month + day (no year) by default", () => {
    expect(formatActivityDate("2026-05-01T08:00:00")).toBe("May 1");
  });

  it("includes the year when asked", () => {
    expect(formatActivityDate("2026-05-01", { year: true })).toBe("May 1, 2026");
  });

  it("does not shift across timezones (parses Y-M-D parts, not a Date string)", () => {
    // A UTC-midnight parse would roll back a day in negative-offset zones; the
    // part-based parse keeps Jan 1 as Jan 1 regardless.
    expect(formatActivityDate("2026-01-01")).toBe("Jan 1");
  });

  it("keeps the calendar day for a small-hours Z-stamped start (the real API shape)", () => {
    // start_date_local arrives as wall-clock stamped with a misleading `Z`. Rendering
    // `new Date("2026-03-16T00:30:00Z")` in a UTC-negative zone (the suite is pinned to
    // one) would show Mar 15; slicing the Y-M-D keeps it Mar 16.
    expect(formatActivityDate("2026-03-16T00:30:00Z", { year: true })).toBe("Mar 16, 2026");
  });

  it("falls back to the raw date portion on malformed input", () => {
    expect(formatActivityDate("garbagey-input")).toBe("garbagey-i");
  });
});
