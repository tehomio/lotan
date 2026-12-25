// One pending run question with its option buttons and answer form, shared by
// the per-repo Questions tab and the Supervisor screen's aggregated list.
// Choosing an option fills the answer; Cmd/Ctrl+Enter in the answer sends it.
import { CircleCheck, LoaderCircle, Send, ShieldAlert } from "lucide-react";
import { useId, useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import { api } from "../api";
import { Ago, Button, cx, ErrorText, Kbd, modKey, useAction } from "../ui";
import type { QuestionView } from "../types";

export function QuestionCard({ q, clientId, live, repo }: {
  q: QuestionView;
  clientId: string;
  live: boolean;
  /** Repo/client label shown as a badge when questions from several repos are listed together. */
  repo?: string;
}) {
  const [text, setText] = useState("");
  const [sent, setSent] = useState(false);
  const { busy, error, run } = useAction();
  const formRef = useRef<HTMLFormElement>(null);
  const hintId = useId();
  const options = q.options ?? [];
  const canSend = live && !busy && text.trim() !== "";

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!canSend) return;
    if (await run(() => api.answer(clientId, q.run, q.questionId, text.trim()))) setSent(true);
  };

  const onKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      formRef.current?.requestSubmit();
    }
  };

  return (
    <article className="question">
      <p className="muted small flex flex-wrap items-center gap-x-1.5 gap-y-1">
        {repo && <span className="badge warn ml-0">{repo}</span>}
        <span className="mono">{q.run}</span>
        <span aria-hidden="true">·</span>
        <span>{q.askedBy}</span>
        {q.adminOnly && (
          <span
            title="Only an admin can answer this question."
            className="inline-flex shrink-0 items-center gap-1 rounded-full border border-danger/40 bg-danger-tint px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap text-danger"
          >
            <ShieldAlert aria-hidden="true" className="size-3 shrink-0" />
            admin only
          </span>
        )}
        <span aria-hidden="true">·</span>
        <Ago iso={q.askedAt} />
      </p>
      <p className="question-text text-fg">{q.question}</p>
      {sent ? (
        <p className="ok flex items-center gap-1.5" role="status">
          <CircleCheck aria-hidden="true" className="size-4" />
          Answer sent.
        </p>
      ) : (
        <form ref={formRef} onSubmit={submit}>
          {options.length > 0 && (
            <div className="mb-1 flex flex-wrap gap-1.5" role="group" aria-label="Suggested answers">
              {options.map((o) => {
                const chosen = text === o;
                return (
                  <button
                    key={o}
                    type="button"
                    disabled={!live}
                    aria-pressed={chosen}
                    onClick={() => setText(o)}
                    className={cx(
                      "option min-h-7 rounded-full border px-3 py-0.5 text-[0.8125rem] font-medium transition-colors",
                      chosen
                        ? "border-accent bg-accent-tint text-fg"
                        : "border-line-strong bg-elevated text-fg enabled:hover:bg-hover",
                    )}
                  >
                    {o}
                  </button>
                );
              })}
            </div>
          )}
          <textarea
            aria-label={`Answer to ${q.questionId}`}
            aria-describedby={hintId}
            value={text}
            onChange={(e) => setText(e.target.value)}
            onKeyDown={onKeyDown}
            disabled={!live}
            rows={2}
            className="min-h-16 rounded-md border border-line-strong bg-inset px-2.5 py-1.5 text-sm text-fg disabled:opacity-60"
          />
          <div className="flex flex-wrap items-center gap-3">
            <Button type="submit" variant="primary" size="sm" disabled={!canSend} aria-busy={busy || undefined}>
              {busy ? (
                <LoaderCircle aria-hidden="true" className="size-3.5 motion-safe:animate-spin" />
              ) : (
                <Send aria-hidden="true" className="size-3.5" />
              )}
              Answer
            </Button>
            <span id={hintId} className={cx("flex items-center gap-1 text-xs text-muted", live && "pointer-coarse:hidden")}>
              {live ? (
                <>
                  <Kbd>{modKey()}</Kbd>
                  <Kbd>Enter</Kbd> to send
                </>
              ) : (
                "Answering needs a live client."
              )}
            </span>
          </div>
          <ErrorText error={error} />
        </form>
      )}
    </article>
  );
}
