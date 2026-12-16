import type { TriageSessionItemView, TriageSessionResponse } from "./triageHttp.ts";

type StagedFields = Pick<
  TriageSessionItemView,
  | "staged_action"
  | "staged_target_project_id"
  | "staged_priority"
  | "staged_note"
  | "decision_origin"
  | "last_error_code"
  | "last_error_message"
>;

export function stagedFields(item: TriageSessionItemView): StagedFields {
  return {
    staged_action: item.staged_action,
    staged_target_project_id: item.staged_target_project_id,
    staged_priority: item.staged_priority,
    staged_note: item.staged_note,
    decision_origin: item.decision_origin,
    last_error_code: item.last_error_code,
    last_error_message: item.last_error_message,
  };
}

export function mergeTriageRefresh(
  current: TriageSessionResponse,
  fresh: TriageSessionResponse,
  editedHere: (workItemId: string) => boolean,
): TriageSessionResponse {
  const local = new Map(current.items.map((item) => [item.work_item_id, item]));
  return {
    session: fresh.session,
    items: fresh.items.map((item) => {
      const mine = local.get(item.work_item_id);
      if (mine === undefined || item.applied_at || !editedHere(item.work_item_id)) return item;
      return { ...item, ...stagedFields(mine) };
    }),
  };
}
