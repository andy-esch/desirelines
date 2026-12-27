import { Suspense, use, useEffect, useRef, lazy } from "react";
import {
  createRootRoute,
  type ErrorComponentProps,
  Navigate,
  Outlet,
  useLocation,
  useRouter,
} from "@tanstack/react-router";
import Header from "../components/layout/Header";
import { Footer } from "../components/layout/Footer";
import { AuthErrorBanner } from "../components/AuthErrorBanner";
import { AdmissionNotice } from "../components/AdmissionNotice";
import PageLoader from "../components/PageLoader";
import PageTransition from "../components/PageTransition";
import { PageErrorFallback } from "../components/PageErrorFallback";
import { AdmissionContext } from "../contexts/AuthContext";
import { useScrolled } from "../hooks/useScrolled";
import { handleChunkLoadError } from "../utils/chunkLoadHandler";

// Lazy-load devtools
const ReactQueryDevtools = lazy(() =>
  import("@tanstack/react-query-devtools").then((mod) => ({
    default: mod.ReactQueryDevtools,
  }))
);

const TanStackRouterDevtools = lazy(() =>
  import("@tanstack/react-router-devtools").then((mod) => ({
    default: mod.TanStackRouterDevtools,
  }))
);

const FOOTERLESS_ROUTES = ["/routes"];

function RootLayout() {
  const scrolled = useScrolled(4);
  const location = useLocation();
  const admission = use(AdmissionContext);
  const mainRef = useRef<HTMLElement>(null);
  const isFirstRender = useRef(true);
  const hideFooter = FOOTERLESS_ROUTES.includes(location.pathname);
  const isDemoRoute = location.pathname === "/demo" || location.pathname.startsWith("/demo/");

  useEffect(() => {
    // Skip initial mount — only focus on subsequent navigations
    if (isFirstRender.current) {
      isFirstRender.current = false;
      return;
    }
    mainRef.current?.focus();
  }, [location.pathname]);

  return (
    <div className="App flex flex-col min-h-screen bg-bg-body">
      <a
        href="#main-content"
        className="sr-only focus:not-sr-only focus:fixed focus:top-2 focus:left-2 focus:z-50 focus:px-4 focus:py-2 focus:bg-bg-body focus:text-accent-cyan focus:rounded"
      >
        Skip to content
      </a>
      <Header scrolled={scrolled} />
      <main
        id="main-content"
        ref={mainRef}
        tabIndex={-1}
        className="grow flex flex-col outline-none"
      >
        {!isDemoRoute && <AuthErrorBanner />}
        {admission ? (
          // No page mounts for a login without confirmed access.
          <AdmissionNotice admission={admission} />
        ) : (
          <Suspense fallback={<PageLoader />}>
            <PageTransition>
              <Outlet />
            </PageTransition>
          </Suspense>
        )}
      </main>
      {!hideFooter && <Footer />}

      {/* Devtools — only in development */}
      {import.meta.env.DEV && (
        <Suspense fallback={null}>
          <ReactQueryDevtools initialIsOpen={false} />
          <TanStackRouterDevtools />
        </Suspense>
      )}
    </div>
  );
}

function RootErrorComponent({ error, reset }: ErrorComponentProps) {
  const router = useRouter();

  // Auto-reload for stale chunk errors (after a deploy)
  try {
    if (handleChunkLoadError(error)) return null;
  } catch {
    // Not a chunk error or reload already attempted — show fallback UI
  }

  return (
    <PageErrorFallback
      error={error}
      onReset={() => {
        reset?.();
        void router.invalidate();
      }}
    />
  );
}

function NotFoundComponent() {
  return <Navigate to="/" replace />;
}

export const Route = createRootRoute({
  component: RootLayout,
  errorComponent: RootErrorComponent,
  notFoundComponent: NotFoundComponent,
});
