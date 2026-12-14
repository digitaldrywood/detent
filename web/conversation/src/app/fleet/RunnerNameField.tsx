import React from "react";

import { Input } from "../../components/ui/input.tsx";
import { Label } from "../../components/ui/label.tsx";
import { MAX_RUNNER_NAME_BYTES, runnerNameFits, trimRunnerName } from "./EnrollRunner.tsx";

export function runnerNameError(name: string): string {
  if (!trimRunnerName(name)) return "Enter a name.";
  if (!runnerNameFits(name)) return `Enter a name of at most ${MAX_RUNNER_NAME_BYTES} bytes.`;
  if (/\p{Cc}/u.test(name)) return "Enter a name without control characters.";
  return "";
}

export function RunnerNameField({ value, onChange, error }: {
  readonly value: string;
  readonly onChange: (value: string) => void;
  readonly error: string;
}): React.ReactElement {
  const id = React.useId();
  return <div className="grid gap-2">
    <Label htmlFor={id}>Name</Label>
    <Input id={id} value={value} onChange={(event) => onChange(event.target.value)} aria-required="true" aria-invalid={Boolean(error)} aria-describedby={error ? `${id}-error` : undefined} />
    {error ? <p id={`${id}-error`} role="alert" className="text-sm text-destructive">{error}</p> : null}
  </div>;
}
