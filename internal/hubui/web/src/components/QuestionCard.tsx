// One pending run question with its option buttons and answer form, shared by
// the per-repo Questions tab and the Supervisor screen's aggregated list.
import { useState, type FormEvent } from "react";
import { api } from "../api";
import { Ago, ErrorText, useAction } from "../ui";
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

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (await run(() => api.answer(clientId, q.run, q.questionId, text.trim()))) setSent(true);
  };

  return (
    <article className="question">
      <p className="muted small">
        {repo && (
          <>
            <span className="badge warn">{repo}</span>{" "}
          </>
        )}
        <span className="mono">{q.run}</span> · {q.askedBy} · <Ago iso={q.askedAt} />
      </p>
      <p className="question-text">{q.question}</p>
      {sent ? (
        <p className="ok">Answer sent.</p>
      ) : (
        <form onSubmit={submit}>
          {(q.options ?? []).length > 0 && (
            <div className="row">
              {(q.options ?? []).map((o) => (
                <button key={o} type="button" className="option" disabled={!live} onClick={() => setText(o)}>
                  {o}
                </button>
              ))}
            </div>
          )}
          <textarea
            aria-label={`Answer to ${q.questionId}`}
            value={text}
            onChange={(e) => setText(e.target.value)}
            disabled={!live}
            rows={2}
          />
          <button type="submit" disabled={!live || busy || text.trim() === ""}>
            Answer
          </button>
          <ErrorText error={error} />
        </form>
      )}
    </article>
  );
}
