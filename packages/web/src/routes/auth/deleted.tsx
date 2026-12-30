import { useEffect, useRef } from "react";
import { createFileRoute, Link } from "@tanstack/react-router";
import { Panel } from "../../components/theme/Panel";

/** Where someone lands, signed out, after deleting their account. */
function AuthDeleted() {
  const headingRef = useRef<HTMLHeadingElement>(null);
  // The button they pressed is gone. Focusing the heading also has screen readers read it.
  useEffect(() => headingRef.current?.focus(), []);

  return (
    <div className="flex items-center justify-center grow p-4">
      <Panel className="w-full max-w-md" bodyClassName="p-8">
        <h1 ref={headingRef} tabIndex={-1} className="text-xl font-semibold text-body-text mb-4">
          Your Account Is Being Deleted
        </h1>
        <p className="text-muted-text mb-6">
          You&apos;re signed out, and everything saved in your account is being removed. You
          don&apos;t need to do anything else.
        </p>
        <Link to="/">Go to the demo dashboard</Link>
      </Panel>
    </div>
  );
}

export const Route = createFileRoute("/auth/deleted")({ component: AuthDeleted });
