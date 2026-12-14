import React from "react";

import { Button } from "../../components/ui/button.tsx";
import { Dialog, DialogFooter, DialogHeader, DialogPanel, DialogPopup, DialogTitle } from "../../components/ui/dialog.tsx";
import type { FleetRunner, RunnerRouting } from "../../contracts/account.ts";
import { AccountError } from "../account/api.ts";
import { trimRunnerName } from "./EnrollRunner.tsx";
import { RunnerNameField, runnerNameError } from "./RunnerNameField.tsx";

export function RunnerRename({ runner, onSave, onReload, onClose }: {
  readonly runner: FleetRunner;
  readonly onSave: (runner: FleetRunner, routing: Pick<RunnerRouting, "display_name">) => Promise<void>;
  readonly onReload?: () => Promise<void>;
  readonly onClose: () => void;
}): React.ReactElement {
  const formId = React.useId();
  const [editingRunner, setEditingRunner] = React.useState(runner);
  const [name, setName] = React.useState(runner.display_name);
  const [nameError, setNameError] = React.useState("");
  const [error, setError] = React.useState("");
  const [saving, setSaving] = React.useState(false);
  const [reloaded, setReloaded] = React.useState(false);
  const changed = runner.revision !== editingRunner.revision;

  function reviewLatest(): void {
    setEditingRunner(runner);
    setName(runner.display_name);
    setNameError("");
  }

  React.useEffect(() => {
    if (reloaded && changed) reviewLatest();
    if (reloaded) setReloaded(false);
  }, [reloaded, changed, runner]);

  async function save(event: React.FormEvent): Promise<void> {
    event.preventDefault();
    if (saving || !editingRunner.routing) return;
    if (changed) {
      setError("This runner changed while you were editing. Review the latest settings before saving.");
      return;
    }
    const invalid = runnerNameError(name);
    setNameError(invalid);
    setError("");
    if (invalid) return;
    setSaving(true);
    try {
      await onSave(editingRunner, { display_name: trimRunnerName(name) });
      onClose();
    } catch (cause) {
      if (cause instanceof AccountError && cause.isConflict && onReload) {
        try {
          await onReload();
          setReloaded(true);
          setError("This runner changed while you were editing. Review the current name and save again.");
        } catch (reloadCause) {
          setError(reloadCause instanceof Error ? reloadCause.message : "Runner settings could not be reloaded.");
        }
      } else {
        setError(cause instanceof Error ? cause.message : "Runner name could not be saved.");
      }
    } finally {
      setSaving(false);
    }
  }

  return <Dialog open onOpenChange={(open) => { if (!open && !saving) onClose(); }}>
    <DialogPopup className="max-w-sm" bottomStickOnMobile={false} showCloseButton={false}>
      <DialogHeader><DialogTitle>Rename runner</DialogTitle></DialogHeader>
      <DialogPanel>
        <form id={formId} onSubmit={save} className="grid gap-3">
          <fieldset disabled={saving}>
            <RunnerNameField value={name} onChange={(value) => { setName(value); setNameError(""); }} error={nameError} />
          </fieldset>
          {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
          {changed ? <Button type="button" variant="outline" onClick={reviewLatest} disabled={saving}>Review latest settings</Button> : null}
        </form>
      </DialogPanel>
      <DialogFooter variant="bare">
        <Button type="button" variant="outline" disabled={saving} onClick={onClose}>Cancel</Button>
        <Button type="submit" form={formId} disabled={saving}>Save name</Button>
      </DialogFooter>
    </DialogPopup>
  </Dialog>;
}
