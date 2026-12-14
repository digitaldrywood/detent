import { Toast } from "@base-ui/react/toast";
import type { RefObject } from "react";
import type { ThreadToastData } from "./toast";

export const ANCHORED_COPY_TOAST_TIMEOUT_MS = 1000;
export const anchoredToastManager = Toast.createToastManager<ThreadToastData>();

export function showAnchoredCopySuccessToast(ref: RefObject<HTMLButtonElement | null>) {
  if (!ref.current) return;
  return anchoredToastManager.add({
    data: {
      tooltipStyle: true,
    },
    positionerProps: {
      anchor: ref.current,
    },
    timeout: ANCHORED_COPY_TOAST_TIMEOUT_MS,
    title: "Copied",
  });
}

export function showAnchoredCopyErrorToast(ref: RefObject<HTMLButtonElement | null>) {
  if (!ref.current) return;
  return anchoredToastManager.add({
    data: {
      tooltipStyle: true,
    },
    positionerProps: {
      anchor: ref.current,
    },
    timeout: ANCHORED_COPY_TOAST_TIMEOUT_MS,
    title: "Copy failed",
  });
}
