import { useState, useCallback, useEffect } from "react";
import { useLocation } from "@tanstack/react-router";
import { useAuth } from "../hooks/useAuth";
import { useUserProfile } from "../hooks/useUserProfile";
import { usePreferences } from "../hooks/usePreferences";
import { SettingsSection } from "../components/settings/SettingsSection";
import { SettingRow } from "../components/settings/SettingRow";
import { ThemePicker } from "../components/settings/ThemePicker";
import { DeleteAccount } from "../components/settings/DeleteAccount";
import { GoalManagementTable } from "../components/settings/GoalManagementTable";
import { SportVisibilitySettings } from "../components/settings/SportVisibilitySettings";
import { CheckIcon } from "../components/icons";
import Loader from "../components/Loader";
import StyledSelect from "../components/StyledSelect";
import { InlineAlert } from "../components/InlineAlert";
import { NarrowPageLayout } from "../components/layout/PageLayout";
import {
  COMMON_TIMEZONES,
  DEFAULT_PREFERENCES,
  DISTANCE_UNIT_OPTIONS,
  ELEVATION_UNIT_OPTIONS,
} from "../constants/settings";
import type { Preferences } from "../types/generated/user_config";
import { Button } from "../components/ui/button";
import { Panel } from "../components/theme/Panel";
import { PageTitle } from "../components/theme/PageTitle";

/**
 * Custom 80s-style avatar icon for the settings page
 */
const LargeUserAvatar = () => (
  <div className="relative w-24 h-24 md:w-32 md:h-32 flex-shrink-0">
    <svg width="100%" height="100%" viewBox="0 0 40 40" className="drop-shadow-lg">
      <circle cx="20" cy="20" r="19" fill="var(--color-surface-raised)" />
      <path
        d="M12 15 A8 8 0 1 0 28 15"
        fill="none"
        stroke="var(--color-neon-cyan)"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
      <path
        d="M11 15 L11 10 L29 10 L29 15"
        fill="none"
        stroke="var(--color-neon-magenta)"
        strokeWidth="1.5"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
      <path
        d="M8 34 C8 27 13 24 20 24 C27 24 32 27 32 34"
        fill="none"
        stroke="var(--color-neon-green)"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
    <div className="absolute -bottom-1 -right-1 bg-success rounded-full p-1 border-2 border-surface-raised shadow-[0_0_10px_var(--color-success)]">
      <CheckIcon size={12} className="text-surface-raised" />
    </div>
  </div>
);

interface PreferenceSelectProps {
  inputId?: string | undefined;
  descriptionId?: string | undefined;
  value: string;
  field: keyof Preferences;
  options: readonly { value: string; label: string }[];
  width: string;
  onPreferenceChange: (field: keyof Preferences, value: string | number) => Promise<void>;
}

/**
 * A single labelled preference dropdown used in the Display settings section.
 */
function PreferenceSelect({
  inputId,
  descriptionId,
  value,
  field,
  options,
  width,
  onPreferenceChange,
}: PreferenceSelectProps) {
  return (
    <StyledSelect
      id={inputId}
      value={value}
      onChange={(v) => void onPreferenceChange(field, v)}
      options={options}
      aria-describedby={descriptionId}
      style={{ width }}
    />
  );
}

export default function SettingsPage() {
  const { user, loading: authLoading, signOut } = useAuth();
  const { displayName, loading: profileLoading } = useUserProfile();
  const [signingOut, setSigningOut] = useState(false);
  const location = useLocation();

  const {
    preferences,
    save: updatePreferences,
    loading: prefsLoading,
    isSaving,
    saveError,
    clearSaveError,
  } = usePreferences();

  // Scroll to anchor (e.g., #sport-visibility) after page loads
  useEffect(() => {
    if (authLoading || prefsLoading) return;
    const hash = location.hash.replace("#", "");
    if (hash) {
      // Small delay to ensure DOM is ready
      const timer = setTimeout(() => {
        const element = document.getElementById(hash);
        element?.scrollIntoView({ behavior: "smooth", block: "start" });
      }, 100);
      return () => clearTimeout(timer);
    }
  }, [location.hash, authLoading, prefsLoading]);

  // Single handler for all preference updates
  const handlePreferenceChange = useCallback(
    async (field: keyof Preferences, value: string | number) => {
      const updated: Preferences = {
        ...DEFAULT_PREFERENCES,
        ...preferences,
        [field]: value,
      };
      await updatePreferences(updated);
    },
    [preferences, updatePreferences]
  );

  const handleSignOut = useCallback(async () => {
    setSigningOut(true);
    try {
      await signOut();
    } finally {
      setSigningOut(false);
    }
  }, [signOut]);

  // Note: Settings page works for both authenticated users (Firestore) and
  // demo mode (localStorage) - no redirect needed

  // Show loading state
  if (authLoading || prefsLoading || profileLoading) {
    return (
      <NarrowPageLayout>
        <div className="flex justify-center items-center" style={{ minHeight: "60vh" }}>
          <Loader />
        </div>
      </NarrowPageLayout>
    );
  }

  const browserTimezone = Intl.DateTimeFormat().resolvedOptions().timeZone;

  return (
    <NarrowPageLayout>
      <PageTitle kicker="Account · Preferences" className="mb-3">
        Settings
      </PageTitle>

      {saveError && (
        <InlineAlert className="mb-6" onDismiss={clearSaveError}>
          {saveError.message}
        </InlineAlert>
      )}

      {user && (
        <Panel className="mb-8 overflow-hidden" bodyClassName="p-6 md:p-8">
          <div className="flex flex-col md:flex-row items-center md:items-start gap-8">
            <LargeUserAvatar />

            <div className="flex-grow text-center md:text-left">
              <div className="mb-1 text-subtle-text text-sm uppercase tracking-widest font-bold">
                Authenticated Athlete
              </div>
              <h2 className="mb-2 text-body-text font-display neon-gradient-text [text-shadow:var(--page-title-shadow)]">
                {displayName}
              </h2>

              <div className="flex flex-col gap-2 mt-4">
                {/* An email account's ID isn't a Strava athlete ID, and it may have no connection. */}
                {user.viaEmail ? (
                  <p className="m-0 text-muted-text text-sm break-words">{user.email}</p>
                ) : (
                  <>
                    <div className="flex items-center justify-center md:justify-start gap-2 text-muted-text text-sm">
                      <span className="w-2 h-2 rounded-full bg-success shadow-[0_0_8px_var(--color-success)]"></span>
                      Connected to Strava
                    </div>

                    <a
                      href={`https://www.strava.com/athletes/${user.uid}`}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="inline-flex items-center justify-center md:justify-start gap-1 text-accent-cyan hover:underline text-sm font-medium"
                    >
                      View Strava Profile
                      <span className="text-xs">↗</span>
                    </a>
                  </>
                )}
              </div>
            </div>

            <div className="flex-shrink-0 self-center md:self-start">
              <Button
                type="button"
                variant="outline-danger"
                size="sm"
                onClick={() => void handleSignOut()}
                disabled={signingOut}
              >
                {signingOut ? "Signing out…" : "Sign Out"}
              </Button>
            </div>
          </div>
        </Panel>
      )}

      <SettingsSection
        title="Display"
        description="Customize how data is displayed throughout the app"
      >
        {/* Signed in, ThemeSync keeps the choice on the account; in demo mode it stays in
            this browser. The caption says which. */}
        <SettingRow
          label="Theme"
          description={
            user ? "Saved to your account, so every device matches" : "Saved on this device"
          }
          group
        >
          {(descriptionId, _inputId, labelId) => (
            <ThemePicker labelledBy={labelId} describedBy={descriptionId} />
          )}
        </SettingRow>
        <SettingRow label="Distance Unit" description="Used for all distance measurements">
          {(descriptionId, inputId) => (
            <PreferenceSelect
              inputId={inputId}
              descriptionId={descriptionId}
              value={preferences.distanceUnit || "miles"}
              field="distanceUnit"
              options={DISTANCE_UNIT_OPTIONS}
              width="150px"
              onPreferenceChange={handlePreferenceChange}
            />
          )}
        </SettingRow>

        <SettingRow label="Elevation Unit" description="Used for elevation gain measurements">
          {(descriptionId, inputId) => (
            <PreferenceSelect
              inputId={inputId}
              descriptionId={descriptionId}
              value={preferences.elevationUnit || "feet"}
              field="elevationUnit"
              options={ELEVATION_UNIT_OPTIONS}
              width="150px"
              onPreferenceChange={handlePreferenceChange}
            />
          )}
        </SettingRow>

        <SettingRow label="Timezone" description={`Browser timezone: ${browserTimezone}`}>
          {(descriptionId, inputId) => (
            <PreferenceSelect
              inputId={inputId}
              descriptionId={descriptionId}
              value={preferences.timezone || ""}
              field="timezone"
              options={COMMON_TIMEZONES}
              width="200px"
              onPreferenceChange={handlePreferenceChange}
            />
          )}
        </SettingRow>
      </SettingsSection>

      <SettingsSection
        title="Visible Sports"
        description="Choose which sports appear in your dashboard and navigation"
        id="sport-visibility"
      >
        <SportVisibilitySettings />
      </SettingsSection>

      <SettingsSection title="Goals" description="Manage your goals across all sports and years">
        <GoalManagementTable />
      </SettingsSection>

      {/* An account from Strava sign-in is deleted by disconnecting there. */}
      {user?.viaEmail && (
        <SettingsSection title="Delete Account" description="Permanently remove your account">
          <DeleteAccount uid={user.uid} />
        </SettingsSection>
      )}

      {/* The dropdowns stay enabled while saving: disabling the focused one would drop
          keyboard focus to the page. */}
      <div role="status" className="text-muted-text text-sm text-right">
        {isSaving ? "Saving…" : ""}
      </div>
    </NarrowPageLayout>
  );
}
