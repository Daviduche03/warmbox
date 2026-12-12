import { Suspense, lazy, type ReactNode } from "react";
import { Spinner } from "@/components/spinner";
import { useStore } from "@/lib/stores";
import { LoginPage } from "@/modules/auth/login.page";

// Lazy so the setup wizard stays out of the entry chunk (and therefore out of
// the login screen's first paint). Login itself stays eager: it is the first
// thing an unauthenticated visitor sees.
const SetupPage = lazy(() =>
	import("@/modules/setup/setup.page").then((m) => ({ default: m.SetupPage })),
);

function GateFallback() {
	return (
		<div className="flex min-h-svh items-center justify-center">
			<Spinner className="size-5 text-muted-foreground" />
		</div>
	);
}

/**
 * Blocks the dashboard until there is a session. Fresh installs (no accounts
 * yet) get the setup wizard; everyone else gets the login form.
 */
export function AuthGate({ children }: { children: ReactNode }) {
	const { me, needsSetup, loading } = useStore();

	if (needsSetup) {
		return (
			<Suspense fallback={<GateFallback />}>
				<SetupPage />
			</Suspense>
		);
	}
	if (me) return <>{children}</>;
	if (loading) {
		return <GateFallback />;
	}
	return <LoginPage />;
}
