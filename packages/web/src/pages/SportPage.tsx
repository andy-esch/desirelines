import { useNavigate } from "@tanstack/react-router";
import { useCurrentYear } from "../hooks/useCurrentYear";
import { useSportPageData } from "../hooks/useSportPageData";
import MomentumIndicator from "../components/MomentumIndicator";
import SportPageContent from "../components/SportPageContent";

interface SportPageProps {
  sport: string;
  year: string;
}

export default function SportPage({ sport, year }: SportPageProps) {
  const navigate = useNavigate();
  const fallbackYear = useCurrentYear();
  const parsedYear = year ? parseInt(year, 10) : NaN;
  const currentYear = Number.isFinite(parsedYear) ? parsedYear : fallbackYear;

  const data = useSportPageData(sport, currentYear);

  return (
    <SportPageContent
      sport={sport}
      currentYear={data.currentYear}
      yearContext={data.yearContext}
      chartData={data.chartData}
      hasActivities={data.hasActivities}
      currentValue={data.currentValue}
      estimatedYearEnd={data.estimatedYearEnd}
      isLoading={data.isLoading}
      error={data.error}
      onRetry={data.retry}
      unit={data.unit}
      primaryMetric={data.primaryMetric}
      goals={data.goals}
      goalUnit={data.goalUnit}
      goalCurrentValue={data.goalCurrentValue}
      goalPaceEstimate={data.goalPaceEstimate}
      chartGoals={data.chartGoals}
      onGoalsChange={data.onGoalsChange}
      goalsSuggested={data.goalsSuggested}
      onSaveSuggestedGoals={data.onSaveSuggestedGoals}
      goalsUnavailable={data.goalsUnavailable}
      isGoalsSaving={data.isGoalsSaving}
      goalsSaveError={data.goalsSaveError}
      onClearGoalsSaveError={data.clearGoalsSaveError}
      nextGoal={data.nextGoal}
      nextGoalProgress={data.nextGoalProgress}
      nextGoalGap={data.nextGoalGap}
      paceNeededForNextGoal={data.paceNeededForNextGoal}
      averagePace={data.averagePace}
      momentumIndicator={
        <MomentumIndicator
          momentumLevel={data.momentumLevel}
          trainingMomentum={data.trainingMomentum}
        />
      }
      availableSports={data.availableSports}
      sportCounts={data.sportCounts}
      showAuthButton={true}
      onSportChange={(newSport) => {
        void navigate({
          to: "/$sport/$year",
          params: { sport: newSport, year: String(currentYear) },
        });
      }}
      onYearChange={(newYear) => {
        void navigate({ to: "/$sport/$year", params: { sport, year: String(newYear) } });
      }}
      routePrefix=""
      availableMetrics={data.availableMetrics}
      activeMetric={data.activeMetric}
      onMetricChange={data.onMetricChange}
      priorYearData={data.priorYearData}
      showPriorYears={data.showPriorYears}
      onPriorYearsChange={data.onPriorYearsChange}
    />
  );
}
