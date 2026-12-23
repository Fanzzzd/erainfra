import { useConvexAuth } from "@convex-dev/auth/react";
import { createRootRoute, Navigate, Outlet, useLocation } from "@tanstack/react-router";
import { lazy, Suspense } from "react";

export const Route = createRootRoute({ component: RootComponent });

const AppShell = lazy(() =>
  import("@/components/app-shell").then((module) => ({ default: module.AppShell })),
);

function LoadingScreen() {
  return (
    <div className="grid min-h-screen place-items-center bg-background">
      <div className="flex items-center gap-3 text-sm text-muted-foreground" role="status">
        <span className="status-pulse size-2 rounded-full bg-primary" />
        Connecting to EraInfra
      </div>
    </div>
  );
}

function RootComponent() {
  const { isLoading, isAuthenticated } = useConvexAuth();
  const pathname = useLocation({ select: (location) => location.pathname });
  const isLogin = pathname === "/login";

  if (isLoading) return <LoadingScreen />;
  if (!isAuthenticated && !isLogin) return <Navigate to="/login" replace />;
  if (isAuthenticated && isLogin) return <Navigate to="/" replace />;
  if (isLogin) return <Outlet />;

  return (
    <Suspense fallback={<LoadingScreen />}>
      <AppShell />
    </Suspense>
  );
}
