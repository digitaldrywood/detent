import { CheckIcon, CopyIcon } from "lucide-react";
import { memo, useCallback, useLayoutEffect, useRef } from "react";

import { useCopyToClipboard } from "~/hooks/useCopyToClipboard";

import {
  ANCHORED_COPY_TOAST_TIMEOUT_MS,
  anchoredToastManager,
  showAnchoredCopyErrorToast,
  showAnchoredCopySuccessToast,
} from "./ui/anchoredCopyToast";
import { Button, type ButtonSize, type ButtonVariant } from "./ui/button";
import { Tooltip, TooltipPopup, TooltipTrigger } from "./ui/tooltip";

export const CopyButton = memo(function CopyButton({
  value,
  label,
  buttonText,
  showIcon = false,
  size,
  variant,
  className,
  onCopy,
  onError,
}: {
  value: string;
  label: string;
  buttonText?: string;
  showIcon?: boolean;
  size?: ButtonSize;
  variant?: ButtonVariant;
  className?: string;
  onCopy?: () => void;
  onError?: () => void;
}) {
  const iconOnly = buttonText === undefined;
  const anchor = useRef<HTMLButtonElement>(null);
  const toastId = useRef<string>(undefined);
  const closeToast = useCallback(() => {
    if (toastId.current) {
      anchoredToastManager.close(toastId.current);
      toastId.current = undefined;
    }
  }, []);
  const { copyToClipboard, status } = useCopyToClipboard({
    timeout: iconOnly ? ANCHORED_COPY_TOAST_TIMEOUT_MS : 2000,
    resetKey: value,
    onCopy: () => {
      if (iconOnly) toastId.current = showAnchoredCopySuccessToast(anchor);
      onCopy?.();
    },
    onError: () => {
      if (iconOnly) toastId.current = showAnchoredCopyErrorToast(anchor);
      onError?.();
    },
  });
  useLayoutEffect(() => closeToast, [closeToast, value]);

  const result = status === "copied" ? "Copied" : status === "failed" ? "Copy failed" : "";
  const icon = status === "copied"
    ? <CheckIcon aria-hidden className="text-success" />
    : <CopyIcon aria-hidden />;
  const button = (
    <Button
      ref={anchor}
      aria-label={label}
      size={size ?? (iconOnly ? "icon-sm" : "default")}
      variant={variant ?? (iconOnly ? "ghost-muted" : "default")}
      className={className}
      disabled={!value}
      onClick={() => {
        closeToast();
        copyToClipboard(value);
      }}
    >
      {iconOnly || showIcon ? icon : null}
      {iconOnly ? null : result || buttonText}
    </Button>
  );

  return iconOnly ? (
    <Tooltip disabled={status !== "idle"}>
      <TooltipTrigger render={button} />
      <TooltipPopup>{label}</TooltipPopup>
    </Tooltip>
  ) : (
    <>
      {button}
      <span aria-live="polite" className="sr-only">{result}</span>
    </>
  );
});
