import { useRouterState } from "@tanstack/react-router";

/**
 * Wraps route content with a subtle CSS fade-in on route changes.
 * Re-mounts its content, which replays the animation, when a different page is shown.
 *
 * The key comes from the rendered match, not useLocation(). The location changes
 * first, so keying on it re-mounts the outgoing page and runs its effects again.
 * Pathname (not href) avoids re-triggering on hash-only changes (e.g. anchor links).
 */
export default function PageTransition({ children }: { children: React.ReactNode }) {
  const pathname = useRouterState({ select: (state) => state.matches.at(-1)?.pathname });

  return (
    // grow flex flex-col so the page's own grow container fills the <main> area;
    // without it, short pages leave the main background showing below the page's
    // gradient (a bare strip above the footer).
    <div key={pathname} className="page-transition grow flex flex-col">
      {children}
    </div>
  );
}
