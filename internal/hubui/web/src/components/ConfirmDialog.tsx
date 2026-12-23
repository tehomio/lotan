// The one confirmation pattern for destructive or irreversible actions: an
// accessible modal (Radix Dialog as role="alertdialog") with an explicit verb
// on the confirm button, an optional reason field the hub audit-logs, and
// busy/error states. Escape, Cancel and the backdrop dismiss it and focus
// returns to the trigger. Never use window.confirm().
import * as Dialog from "@radix-ui/react-dialog";
import { TriangleAlert, LoaderCircle } from "lucide-react";
import { useId, useState, type FormEvent, type ReactNode } from "react";
import { Button, ErrorText, useAction } from "../ui";

/** The hub caps reason/note fields at 256 bytes (UTF-8). */
export const MAX_REASON_BYTES = 256;

const utf8Length = (s: string) => new TextEncoder().encode(s).length;

export interface ConfirmDialogProps {
  /** The element that opens the dialog (uncontrolled use). */
  trigger?: ReactNode;
  /** Controlled open state; omit to let the trigger manage it. */
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  title: string;
  description: ReactNode;
  /** An explicit verb ("Forget client", "Kill pane"), never "OK". */
  confirmLabel: string;
  /** "danger" (default) paints the confirm button as destructive. */
  tone?: "danger" | "primary";
  /** When set, shows a reason field with this label (optional unless reasonRequired). */
  reasonLabel?: string;
  /** Requires a non-blank reason before confirming (the hub refuses a blank one). */
  reasonRequired?: boolean;
  /** The reason field's byte cap; defaults to MAX_REASON_BYTES. */
  maxReasonBytes?: number;
  /** Runs on confirm; a thrown error keeps the dialog open and shows it. */
  onConfirm: (reason: string) => Promise<unknown> | unknown;
}

export function ConfirmDialog({
  trigger,
  open: controlledOpen,
  onOpenChange,
  title,
  description,
  confirmLabel,
  tone = "danger",
  reasonLabel,
  reasonRequired = false,
  maxReasonBytes = MAX_REASON_BYTES,
  onConfirm,
}: ConfirmDialogProps) {
  const [uncontrolledOpen, setUncontrolledOpen] = useState(false);
  const open = controlledOpen ?? uncontrolledOpen;
  const [reason, setReason] = useState("");
  const { busy, error, run, clearError } = useAction();
  const reasonId = useId();
  const reasonHintId = useId();
  const tooLong = utf8Length(reason) > maxReasonBytes;
  const missing = reasonRequired && reason.trim() === "";

  const setOpen = (next: boolean) => {
    if (busy && !next) return;
    if (!next) {
      setReason("");
      clearError();
    }
    if (controlledOpen === undefined) setUncontrolledOpen(next);
    onOpenChange?.(next);
  };

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    // The dialog portals out of the DOM but React bubbles through the tree:
    // never let this submit reach a form the trigger sits in.
    e.stopPropagation();
    if (tooLong || missing) return;
    if (await run(async () => onConfirm(reason.trim()))) setOpen(false);
  };

  return (
    <Dialog.Root open={open} onOpenChange={setOpen}>
      {trigger && <Dialog.Trigger asChild>{trigger}</Dialog.Trigger>}
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-50 bg-scrim" />
        <Dialog.Content
          role="alertdialog"
          className="fixed top-1/2 left-1/2 z-50 w-[min(28rem,calc(100vw-2rem))] -translate-x-1/2 -translate-y-1/2 rounded-xl border border-line bg-elevated p-5 text-fg shadow-overlay"
        >
          <form onSubmit={submit}>
            <div className="flex gap-3">
              {tone === "danger" && (
                <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-full bg-danger-tint text-danger">
                  <TriangleAlert aria-hidden="true" className="size-4" />
                </span>
              )}
              <div className="min-w-0 flex-1">
                <Dialog.Title className="text-base font-semibold">{title}</Dialog.Title>
                <Dialog.Description asChild>
                  <div className="mt-1 text-sm text-muted">{description}</div>
                </Dialog.Description>
              </div>
            </div>
            {reasonLabel && (
              <div className="mt-4">
                <label htmlFor={reasonId} className="mb-1 block text-[0.8125rem] font-medium">
                  {reasonLabel} <span className="font-normal text-muted">{reasonRequired ? "(required)" : "(optional)"}</span>
                </label>
                <textarea
                  id={reasonId}
                  value={reason}
                  onChange={(e) => setReason(e.target.value)}
                  rows={2}
                  disabled={busy}
                  aria-invalid={tooLong || undefined}
                  aria-required={reasonRequired || undefined}
                  aria-describedby={reasonHintId}
                  className="block w-full resize-y rounded-md border border-line-strong bg-inset px-2.5 py-1.5 text-sm text-fg placeholder:text-subtle"
                />
                <p id={reasonHintId} className={tooLong ? "mt-1 text-xs text-danger" : "mt-1 text-xs text-muted"}>
                  {tooLong
                    ? `Too long: at most ${maxReasonBytes} bytes.`
                    : `Recorded with the action; up to ${maxReasonBytes} bytes.`}
                </p>
              </div>
            )}
            <div className="mt-3 text-sm">
              <ErrorText error={error} />
            </div>
            <div className="mt-4 flex flex-wrap justify-end gap-2">
              <Dialog.Close asChild>
                <Button variant="secondary" disabled={busy}>
                  Cancel
                </Button>
              </Dialog.Close>
              <Button type="submit" variant={tone === "danger" ? "danger" : "primary"} disabled={busy || tooLong || missing} aria-busy={busy || undefined}>
                {busy && <LoaderCircle aria-hidden="true" className="size-3.5 motion-safe:animate-spin" />}
                {confirmLabel}
              </Button>
            </div>
          </form>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
