import { describe, it, expect, vi, beforeEach } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import SettingsPage from "./SettingsPage";
import { renderWithRouter } from "../test/renderWithRouter";
import { DEFAULT_PREFERENCES } from "../constants/settings";

// Mock hooks
vi.mock("../hooks/useAuth", () => ({
  useAuth: vi.fn(),
}));

vi.mock("../hooks/useUserProfile", () => ({
  useUserProfile: vi.fn(),
}));

vi.mock("../hooks/usePreferences", () => ({
  usePreferences: vi.fn(),
}));

// Mock child components that have their own complex state
vi.mock("../components/settings/SportVisibilitySettings", () => ({
  SportVisibilitySettings: () => <div data-testid="sport-visibility-settings" />,
}));

vi.mock("../components/settings/GoalManagementTable", () => ({
  GoalManagementTable: () => <div data-testid="goal-management-table" />,
}));

vi.mock("../components/settings/DeleteAccount", () => ({
  DeleteAccount: ({ uid }: { uid: string }) => <div data-testid="delete-account">{uid}</div>,
}));

import { useAuth } from "../hooks/useAuth";
import { useUserProfile } from "../hooks/useUserProfile";
import { usePreferences } from "../hooks/usePreferences";

const mockUseAuth = vi.mocked(useAuth);
const mockUseUserProfile = vi.mocked(useUserProfile);
const mockUsePreferences = vi.mocked(usePreferences);

describe("SettingsPage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("shows loading spinner while data is loading", async () => {
    mockUseAuth.mockReturnValue({
      user: null,
      loading: true,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Guest",
      loading: true,
      profile: null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: DEFAULT_PREFERENCES,
      save: vi.fn(),
      loading: true,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: false,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    // Loader renders a div with role="status"
    await waitFor(() => {
      expect(screen.getByRole("status")).toBeInTheDocument();
    });

    // Should not render settings heading while loading
    expect(screen.queryByRole("heading", { name: "Settings" })).not.toBeInTheDocument();
  });

  it.each([
    { account: "Strava sign-in", uid: "42", viaEmail: false, athlete: 42 },
    { account: "Strava sign-in, profile not loaded", uid: "42", viaEmail: false, athlete: null },
    { account: "moved to email", uid: "aB3xYz", viaEmail: true, athlete: 42 },
    { account: "email, never connected", uid: "aB3xYz", viaEmail: true, athlete: null },
  ])("describes the account ($account)", async ({ uid, viaEmail, athlete }) => {
    mockUseAuth.mockReturnValue({
      user: {
        uid,
        email: "rider@example.com",
        displayName: null,
        ...(viaEmail && { viaEmail }),
      },
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Athlete",
      loading: false,
      profile: athlete ? { strava_athlete_id: athlete } : null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: DEFAULT_PREFERENCES,
      save: vi.fn(),
      loading: false,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: false,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    const [shown, hidden] = viaEmail
      ? ["rider@example.com", "Connected to Strava"]
      : ["Connected to Strava", "rider@example.com"];
    expect(screen.getByText(shown)).toBeInTheDocument();
    expect(screen.queryByText(hidden)).not.toBeInTheDocument();
    const links = screen.queryAllByRole("link", { name: /Strava Profile/ });
    expect(links.map((link) => link.getAttribute("href"))).toEqual(
      athlete ? ["https://www.strava.com/athletes/42"] : []
    );
    // A Strava account is deleted by disconnecting at Strava.
    expect(screen.queryAllByTestId("delete-account")).toHaveLength(viaEmail ? 1 : 0);
  });

  it("renders settings page for unauthenticated user", async () => {
    mockUseAuth.mockReturnValue({
      user: null,
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Guest",
      loading: false,
      profile: null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: DEFAULT_PREFERENCES,
      save: vi.fn(),
      loading: false,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: false,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    expect(screen.getByRole("heading", { name: "Settings" })).toBeInTheDocument();
    // No user card for unauthenticated
    expect(screen.queryByText("Authenticated Athlete")).not.toBeInTheDocument();
    expect(screen.queryByTestId("delete-account")).not.toBeInTheDocument();
  });

  it("renders user card for authenticated user", async () => {
    mockUseAuth.mockReturnValue({
      user: { uid: "u1", email: "a@b.com", displayName: "Jane", photoURL: null },
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Jane Doe",
      loading: false,
      profile: { first_name: "Jane", last_name: "Doe" },
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: DEFAULT_PREFERENCES,
      save: vi.fn(),
      loading: false,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: false,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    expect(screen.getByText("Authenticated Athlete")).toBeInTheDocument();
    expect(screen.getByText("Jane Doe")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Sign Out" })).toBeInTheDocument();
  });

  it("renders display settings section", async () => {
    mockUseAuth.mockReturnValue({
      user: null,
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Guest",
      loading: false,
      profile: null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: DEFAULT_PREFERENCES,
      save: vi.fn(),
      loading: false,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: false,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    expect(screen.getByText("Display")).toBeInTheDocument();
    expect(screen.getByText("Distance Unit")).toBeInTheDocument();
    expect(screen.getByText("Elevation Unit")).toBeInTheDocument();
    expect(screen.getByText("Timezone")).toBeInTheDocument();
  });

  it.each([
    [
      "signed in",
      { uid: "u1", email: "a@b.com", displayName: "Jane", photoURL: null },
      "Saved to your account, so every device matches",
    ],
    ["in demo mode", null, "Saved on this device"],
  ])("leads Display with the theme picker, saying where it saves %s", async (_, user, caption) => {
    mockUseAuth.mockReturnValue({
      user,
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Jane Doe",
      loading: false,
      profile: null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: DEFAULT_PREFERENCES,
      save: vi.fn(),
      loading: false,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: false,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    const picker = screen.getByRole("radiogroup", { name: "Theme" });
    expect(picker).toHaveAccessibleDescription(caption);
    // First in Display, ahead of the unit dropdowns.
    const distance = screen.getByRole("combobox", { name: "Distance Unit" });
    expect(
      picker.compareDocumentPosition(distance) & Node.DOCUMENT_POSITION_FOLLOWING
    ).toBeTruthy();
  });

  it("labels each display preference and saves the chosen option", async () => {
    const user = userEvent.setup();
    const updateData = vi.fn().mockResolvedValue(undefined);
    mockUseAuth.mockReturnValue({
      user: null,
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Guest",
      loading: false,
      profile: null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: DEFAULT_PREFERENCES,
      save: updateData,
      loading: false,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: false,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    const distance = screen.getByRole("combobox", { name: "Distance Unit" });
    expect(distance).toHaveAccessibleDescription("Used for all distance measurements");
    expect(distance).toHaveTextContent("Miles");

    await user.click(distance);
    await user.click(await screen.findByRole("option", { name: "Kilometers" }));

    await waitFor(() =>
      expect(updateData).toHaveBeenCalledWith(
        expect.objectContaining({ distanceUnit: "kilometers" })
      )
    );
  });

  it("switches the timezone back to the browser default, whose option value is empty", async () => {
    const user = userEvent.setup();
    const updateData = vi.fn().mockResolvedValue(undefined);
    mockUseAuth.mockReturnValue({
      user: null,
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Guest",
      loading: false,
      profile: null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: { ...DEFAULT_PREFERENCES, timezone: "America/New_York" },
      save: updateData,
      loading: false,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: true,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    const timezone = screen.getByRole("combobox", { name: "Timezone" });
    expect(timezone).toHaveTextContent("Eastern Time (US)");

    await user.click(timezone);
    await user.click(await screen.findByRole("option", { name: "Browser Default" }));

    await waitFor(() =>
      expect(updateData).toHaveBeenCalledWith(expect.objectContaining({ timezone: "" }))
    );
  });

  it("shows the browser default as the selected timezone when none is set", async () => {
    const user = userEvent.setup();
    mockUseAuth.mockReturnValue({
      user: null,
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Guest",
      loading: false,
      profile: null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: { ...DEFAULT_PREFERENCES, timezone: "" },
      save: vi.fn(),
      loading: false,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: true,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    const timezone = screen.getByRole("combobox", { name: "Timezone" });
    expect(timezone).toHaveTextContent("Browser Default");
    expect(timezone).not.toHaveAttribute("data-placeholder");

    await user.click(timezone);
    expect(await screen.findByRole("option", { name: "Browser Default" })).toHaveAttribute(
      "aria-selected",
      "true"
    );
  });

  it("keeps the display dropdowns enabled while saving and announces the save", async () => {
    mockUseAuth.mockReturnValue({
      user: null,
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Guest",
      loading: false,
      profile: null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: DEFAULT_PREFERENCES,
      save: vi.fn(),
      loading: false,
      error: null,
      isSaving: true,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: false,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    for (const name of ["Distance Unit", "Elevation Unit", "Timezone"]) {
      expect(screen.getByRole("combobox", { name })).toBeEnabled();
    }
    expect(screen.getByText("Saving…")).toHaveAttribute("role", "status");
  });

  it("renders sport visibility and goals sections", async () => {
    mockUseAuth.mockReturnValue({
      user: null,
      loading: false,
      error: null,
      signIn: vi.fn(),
      signOut: vi.fn(),
    });
    mockUseUserProfile.mockReturnValue({
      displayName: "Guest",
      loading: false,
      profile: null,
      error: null,
    });
    mockUsePreferences.mockReturnValue({
      preferences: DEFAULT_PREFERENCES,
      save: vi.fn(),
      loading: false,
      error: null,
      isSaving: false,
      saveError: null,
      clearSaveError: vi.fn(),
      isSaved: false,
      saveTheme: vi.fn(),
    });

    await renderWithRouter(<SettingsPage />);

    expect(screen.getByText("Visible Sports")).toBeInTheDocument();
    expect(screen.getByText("Goals")).toBeInTheDocument();
    expect(screen.getByTestId("sport-visibility-settings")).toBeInTheDocument();
    expect(screen.getByTestId("goal-management-table")).toBeInTheDocument();
  });
});
