import React from "react";
import { LoaderCircleIcon } from "lucide-react";

import { Button } from "../../../components/ui/button.tsx";
import type { TriageSessionResponse } from "../lib/triageHttp.ts";
import { TriageSessionView, type TriageSessionViewProps } from "./TriageSessionView.tsx";

export function TriageUnavailable({
  message,
  onBack,
  onRetry,
}: {
  readonly message: string;
  readonly onBack: () => void;
  readonly onRetry?: () => void;
}): React.ReactElement {
  return (
    <div className="flex h-full min-h-0 flex-col items-center justify-center gap-3 p-6 text-center">
      <p role="alert" className="text-muted-foreground text-sm">{message}</p>
      <div className="flex gap-2">
        {onRetry ? <Button size="sm" variant="outline" onClick={onRetry}>Try again</Button> : null}
        <Button size="sm" onClick={onBack}>Back to Board</Button>
      </div>
    </div>
  );
}

export function TriageSessionRoute({
  sessionId,
  ...props
}: Omit<TriageSessionViewProps, "initialData"> & { readonly sessionId: string }): React.ReactElement {
  const { api, projectId } = props;
  const [data, setData] = React.useState<TriageSessionResponse | null>(null);
  const [error, setError] = React.useState<string | null>(null);
  const [attempt, setAttempt] = React.useState(0);

  React.useEffect(() => {
    let cancelled = false;
    setData(null);
    setError(null);
    api.getSession(projectId, sessionId).then(
      (loaded) => { if (!cancelled) setData(loaded); },
      (err: unknown) => {
        if (!cancelled) setError(err instanceof Error ? err.message : "Could not open this triage session");
      },
    );
    return () => { cancelled = true; };
  }, [api, projectId, sessionId, attempt]);

  if (error !== null) {
    return <TriageUnavailable message={error} onBack={props.onBack} onRetry={() => setAttempt((value) => value + 1)} />;
  }
  if (data === null || data.session.id !== sessionId) {
    return (
      <div className="flex h-full items-center justify-center gap-2 text-muted-foreground text-sm" role="status">
        <LoaderCircleIcon aria-hidden="true" className="size-4 animate-spin motion-reduce:animate-none" />
        Opening triage session…
      </div>
    );
  }
  return <TriageSessionView key={sessionId} {...props} initialData={data} />;
}
