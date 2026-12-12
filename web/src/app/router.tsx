import { Suspense, lazy, useEffect } from "react";
import { StoreProvider } from "@/lib/stores";
import { TooltipProvider } from "@/components/ui/tooltip";
import { AppShell } from "@/components/layout/app-shell";
import { AuthGate } from "@/modules/auth/auth-gate";
import { EmptyState } from "@/components/empty-state";
import { Spinner } from "@/components/spinner";
import { installRouter, useRoute } from "@/lib/router";
import { LoginPage } from "@/modules/auth/login.page";

// Route pages load on demand. Dashboard in particular must stay out of the
// entry chunk: it is the only route that pulls recharts, and the login/setup
// screens render before there is a session to show charts to.
const Dashboard = lazy(() =>
	import("@/modules/dashboard/dashboard.page").then((m) => ({ default: m.Dashboard })),
);
const DesktopsPage = lazy(() =>
	import("@/modules/desktops/desktops.page").then((m) => ({ default: m.DesktopsPage })),
);
const VolumesPage = lazy(() =>
	import("@/modules/volumes/volumes.page").then((m) => ({ default: m.VolumesPage })),
);
const SnapshotsPage = lazy(() =>
	import("@/modules/snapshots/snapshots.page").then((m) => ({ default: m.SnapshotsPage })),
);
const ImagesPage = lazy(() =>
	import("@/modules/images/images.page").then((m) => ({ default: m.ImagesPage })),
);
const ActivityPage = lazy(() =>
	import("@/modules/activity/activity.page").then((m) => ({ default: m.ActivityPage })),
);
const SettingsPage = lazy(() =>
	import("@/modules/settings/settings.page").then((m) => ({ default: m.SettingsPage })),
);
const SetupPage = lazy(() =>
	import("@/modules/setup/setup.page").then((m) => ({ default: m.SetupPage })),
);

function RouteFallback() {
	return (
		<div className="flex min-h-40 items-center justify-center">
			<Spinner className="size-5 text-muted-foreground" />
		</div>
	);
}

function NotFound({ path }: { path: string }) {
	return (
		<div className="shadow-none dark:ring-0">
			<EmptyState
				hint="Use the sidebar, or go back to the overview."
				title={`No page at ${path}`}
			/>
		</div>
	);
}

function Routes() {
	const route = useRoute();

	switch (route.path) {
		case "/":
			return <Dashboard />;
		case "/desktops":
			return <DesktopsPage />;
		case "/volumes":
			return <VolumesPage />;
		case "/snapshots":
			return <SnapshotsPage />;
		case "/images":
			return <ImagesPage />;
		case "/activity":
			return <ActivityPage />;
		case "/settings":
			return <SettingsPage />;
		case "/setup":
			return <SetupPage />;
		case "/login":
			return <LoginPage />;
		default:
			return <NotFound path={route.path} />;
	}
}

export default function App() {
	useEffect(() => installRouter(), []);

	return (
		<StoreProvider>
			<TooltipProvider>
				<AuthGate>
					<AppShell>
						<Suspense fallback={<RouteFallback />}>
							<Routes />
						</Suspense>
					</AppShell>
				</AuthGate>
			</TooltipProvider>
		</StoreProvider>
	);
}
