export function StravaSignInNotice({ id, className }: { id: string; className: string }) {
  return (
    <p id={id} className={className}>
      Revoking access in Strava deletes your Desirelines account, activities and settings.
    </p>
  );
}
