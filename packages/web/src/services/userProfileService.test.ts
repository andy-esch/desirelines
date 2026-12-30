import { describe, expect, it } from "vitest";
import { AthleteProfileSchema } from "./userProfileService";

describe("AthleteProfileSchema", () => {
  it.each([
    [123, 123],
    [Number.MAX_SAFE_INTEGER, Number.MAX_SAFE_INTEGER],
    // A larger ID may already have been rounded to someone else's.
    [Number.MAX_SAFE_INTEGER + 1, null],
    [1.5, null],
    [0, null],
    ["123", null],
  ])("reads athlete ID %s as %s and keeps the name", (stored, read) => {
    const profile = AthleteProfileSchema.parse({ strava_athlete_id: stored, first_name: "Jane" });
    expect(profile).toEqual({ strava_athlete_id: read, first_name: "Jane" });
  });
});
