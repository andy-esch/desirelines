import { describe, expect, it } from "vitest";
import { AthleteProfileSchema } from "./userProfileService";

describe("AthleteProfileSchema", () => {
  it("leaves out the Strava athlete ID, which a JavaScript number can round", () => {
    const profile = AthleteProfileSchema.parse({
      strava_athlete_id: 123,
      first_name: "Jane",
      last_name: "Doe",
    });
    expect(profile).toEqual({ first_name: "Jane", last_name: "Doe" });
  });
});
