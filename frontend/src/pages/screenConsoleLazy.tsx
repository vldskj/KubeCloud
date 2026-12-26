import { RefreshCw } from "lucide-react";
import { lazy, Suspense } from "react";
import { useI18n } from "../i18n";
import { Alert, Button, Empty, Spinner } from "../ui";

type ScreenConsoleProps = { projectId: string; vmId: string; running: boolean; standalone?: boolean };

// Shown when noVNC's file cannot be loaded, e.g. after a new version replaced it: the page has to load again.
function ScreenLoadFailed() {
  const { t } = useI18n();
  return (
    <Alert tone="error">
      <span className="row">
        {t.screenLoadFailed}
        <Button size="sm" icon={RefreshCw} onClick={() => window.location.reload()}>
          {t.screenReload}
        </Button>
      </span>
    </Alert>
  );
}

// noVNC is loaded when a screen is first shown, not with the rest of the console.
const LazyScreenConsole = lazy(() =>
  import("./VMScreen").then(
    (m) => ({ default: m.ScreenConsole }),
    () => ({ default: ScreenLoadFailed as (props: ScreenConsoleProps) => JSX.Element }),
  ),
);

export function ScreenConsole(props: ScreenConsoleProps) {
  const { t } = useI18n();
  return (
    <Suspense fallback={<Empty title={<Spinner label={t.loading} />} />}>
      <LazyScreenConsole {...props} />
    </Suspense>
  );
}
