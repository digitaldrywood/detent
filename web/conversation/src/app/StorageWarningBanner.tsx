import type * as React from "react";
import { TriangleAlertIcon } from "lucide-react";

import { Alert, AlertDescription, AlertTitle } from "../components/ui/alert.tsx";
import { basePath } from "../runtime/basePath.ts";
import { useAccountBootstrap } from "./account/context.ts";

export function StorageWarningBanner(): React.ReactElement | null {
  const warning = useAccountBootstrap()?.plan?.storage_warning;
  if (!warning) return null;
  const full = warning.used_bytes >= warning.allowance_bytes;
  return (
    <Alert variant={full ? "error" : "warning"} className="m-2 mb-0 shrink-0">
      <TriangleAlertIcon className="size-4" />
      <AlertTitle>{full ? "Storage is full" : "Storage is almost full"}</AlertTitle>
      <AlertDescription>
        {warning.message}{" "}
        <a className="underline" href={`${basePath()}/settings/billing`}>
          Review plan and usage
        </a>
      </AlertDescription>
    </Alert>
  );
}
