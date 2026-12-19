// A small, safe Markdown renderer for supervisor chat. It parses the subset a
// model writes in a console (paragraphs, headings, lists, block quotes, rules,
// fenced code, inline code, bold, italic, strikethrough and links) straight
// into React elements. Nothing is ever injected as HTML: raw tags in the text
// render as literal text, and only absolute http(s) and mailto links become
// anchors (opened in a new tab, without opener or referrer). An unclosed code
// fence renders as code to the end, so a message still streaming in reads
// correctly before its closing fence arrives.
import { Fragment, type ReactNode } from "react";
import { cx } from "../ui";

type Block =
  | { kind: "code"; lang: string; text: string }
  | { kind: "heading"; level: number; text: string }
  | { kind: "list"; ordered: boolean; start: number; items: string[] }
  | { kind: "quote"; text: string }
  | { kind: "rule" }
  | { kind: "para"; lines: string[] };

// A backtick fence's opening line may not hold further backticks (CommonMark),
// so "```foo``` is inline" stays a paragraph.
const FENCE = /^ {0,3}(`{3,}(?=[^`]*$)|~{3,})\s*([^\s`]*)/;
const HEADING = /^ {0,3}(#{1,6})\s+(.*?)(?:\s+#+)?\s*$/;
const RULE = /^ {0,3}([-*_])(?:\s*\1){2,}\s*$/;
const ITEM = /^( {0,3})([-*+]|\d{1,9}[.)])\s+(.*)$/;
const QUOTE = /^ {0,3}>\s?(.*)$/;

const startsBlock = (line: string) =>
  FENCE.test(line) || HEADING.test(line) || RULE.test(line) || ITEM.test(line) || QUOTE.test(line);

/** Removes up to n leading spaces (a list item's continuation indent). */
const dedent = (line: string, n: number) => line.replace(new RegExp(`^ {0,${n}}`), "");

function parseBlocks(src: string): Block[] {
  const lines = src.replace(/\r\n?/g, "\n").split("\n");
  const out: Block[] = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (line.trim() === "") {
      i++;
      continue;
    }
    const fence = FENCE.exec(line);
    if (fence) {
      const marker = fence[1];
      const body: string[] = [];
      i++;
      while (i < lines.length) {
        const close = lines[i].trim();
        if (close.startsWith(marker[0].repeat(marker.length)) && /^(`+|~+)$/.test(close)) {
          i++;
          break;
        }
        body.push(lines[i]);
        i++;
      }
      out.push({ kind: "code", lang: fence[2], text: body.join("\n") });
      continue;
    }
    const heading = HEADING.exec(line);
    if (heading) {
      out.push({ kind: "heading", level: heading[1].length, text: heading[2] });
      i++;
      continue;
    }
    if (RULE.test(line)) {
      out.push({ kind: "rule" });
      i++;
      continue;
    }
    const item = ITEM.exec(line);
    if (item) {
      const ordered = /\d/.test(item[2]);
      const items: string[] = [];
      const start = ordered ? Number.parseInt(item[2], 10) : 1;
      while (i < lines.length) {
        const m = ITEM.exec(lines[i]);
        if (!m || /\d/.test(m[2]) !== ordered) break;
        const indent = m[1].length + m[2].length + 1;
        const body = [m[3]];
        i++;
        // Continuation: indented lines (nested lists, code) and lazy
        // paragraph lines, across blank lines only when indented after them.
        while (i < lines.length) {
          const next = lines[i];
          if (next.trim() === "") {
            const after = lines[i + 1];
            if (after !== undefined && /^\s{2,}\S/.test(after)) {
              body.push("");
              i++;
              continue;
            }
            break;
          }
          if (/^\s{2,}\S/.test(next)) {
            body.push(dedent(next, Math.max(indent, 2)));
            i++;
            continue;
          }
          if (startsBlock(next)) break;
          body.push(next);
          i++;
        }
        items.push(body.join("\n"));
      }
      out.push({ kind: "list", ordered, start, items });
      continue;
    }
    if (QUOTE.test(line)) {
      const body: string[] = [];
      while (i < lines.length) {
        const m = QUOTE.exec(lines[i]);
        if (!m) break;
        body.push(m[1]);
        i++;
      }
      out.push({ kind: "quote", text: body.join("\n") });
      continue;
    }
    const para: string[] = [];
    while (i < lines.length && lines[i].trim() !== "" && (para.length === 0 || !startsBlock(lines[i]))) {
      para.push(lines[i].trim());
      i++;
    }
    out.push({ kind: "para", lines: para });
  }
  return out;
}

/** The URL as an href when it is an absolute http(s) or mailto URL, else null. */
export function safeHref(raw: string): string | null {
  const url = raw.trim();
  // Control characters and whitespace can smuggle a scheme past a parser.
  if (url === "" || /[\u0000-\u0020\u007f]/.test(url)) return null;
  try {
    const u = new URL(url);
    return u.protocol === "http:" || u.protocol === "https:" || u.protocol === "mailto:" ? u.href : null;
  } catch {
    return null;
  }
}

// One pass over the text: the earliest match wins, then the rest is scanned
// again. Groups: 1-2 code span, 3-4 link, 5 bare URL, 6 bold **, 7 bold __,
// 8 strikethrough, 9 italic *, 10 italic _.
const INLINE = new RegExp(
  [
    /(`+)([^`]|[^`][\s\S]*?[^`])\1(?!`)/.source,
    /\[([^\]\n]+)\]\(\s*<?([^\s()<>]+)>?(?:\s+"[^"\n]*")?\s*\)/.source,
    /(https?:\/\/[^\s<>]*[^\s<>.,;:!?'")\]*_~])/.source,
    /\*\*(?=\S)([\s\S]*?\S)\*\*/.source,
    /__(?=\S)([\s\S]*?\S)__(?!\w)/.source,
    /~~(?=\S)([\s\S]*?\S)~~/.source,
    /\*(?=[^\s*])([\s\S]*?[^\s*])\*/.source,
    /(?<![\w])_(?=[^\s_])([\s\S]*?[^\s_])_(?![\w])/.source,
  ].join("|"),
  "g",
);

function Anchor({ href, children }: { href: string; children: ReactNode }) {
  return (
    <a
      href={href}
      target="_blank"
      rel="noopener noreferrer nofollow"
      className="break-words text-accent underline decoration-accent/40 underline-offset-2 hover:decoration-accent"
    >
      {children}
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
}

/** Inline markup as React nodes; links=false inside a link label (no nested anchors). */
function inline(text: string, key = "i", links = true): ReactNode[] {
  const out: ReactNode[] = [];
  const re = new RegExp(INLINE.source, "g");
  let last = 0;
  let n = 0;
  for (let m = re.exec(text); m; m = re.exec(text)) {
    if (m.index > last) out.push(text.slice(last, m.index));
    const k = `${key}.${n++}`;
    if (m[2] !== undefined) {
      out.push(
        <code key={k} className="rounded border border-line bg-inset px-1 py-px font-mono text-[0.8125em]">
          {m[2]}
        </code>,
      );
    } else if (m[3] !== undefined) {
      const href = links ? safeHref(m[4]) : null;
      // An unsafe or relative target stays literal text: never a live link.
      out.push(href ? <Anchor key={k} href={href}>{inline(m[3], k, false)}</Anchor> : m[0]);
    } else if (m[5] !== undefined) {
      const href = links ? safeHref(m[5]) : null;
      out.push(href ? <Anchor key={k} href={href}>{m[5]}</Anchor> : m[5]);
    } else if (m[6] !== undefined || m[7] !== undefined) {
      out.push(
        <strong key={k} className="font-semibold">
          {inline(m[6] ?? m[7], k, links)}
        </strong>,
      );
    } else if (m[8] !== undefined) {
      out.push(<del key={k}>{inline(m[8], k, links)}</del>);
    } else {
      out.push(<em key={k}>{inline(m[9] ?? m[10], k, links)}</em>);
    }
    last = m.index + m[0].length;
  }
  if (last < text.length) out.push(text.slice(last));
  return out;
}

/** Paragraph lines keep their soft breaks: supervisors write line-oriented text. */
function lines(ls: string[], key: string): ReactNode[] {
  return ls.map((l, i) => (
    <Fragment key={`${key}.${i}`}>
      {i > 0 && <br />}
      {inline(l, `${key}.${i}`)}
    </Fragment>
  ));
}

// Headings render as emphasized text, not <h1>-<h6>: a chat message must not
// insert headings into the page's outline.
const HEADING_CLASS = ["text-base", "text-[0.9375rem]", "text-sm", "text-sm", "text-sm", "text-sm"];

function renderBlocks(blocks: Block[], key: string): ReactNode[] {
  return blocks.map((b, i) => {
    const k = `${key}.${i}`;
    switch (b.kind) {
      case "code":
        return (
          <figure key={k} className="m-0 overflow-hidden rounded-md border border-line bg-inset">
            {b.lang && (
              <figcaption className="border-b border-line px-2.5 py-1 font-mono text-[0.6875rem] text-muted">
                {b.lang}
              </figcaption>
            )}
            <pre className="m-0 px-2.5 py-2 font-mono text-[0.8125rem] leading-relaxed break-words whitespace-pre-wrap">
              <code>{b.text}</code>
            </pre>
          </figure>
        );
      case "heading":
        return (
          <p key={k} className={cx("m-0 font-semibold text-fg", HEADING_CLASS[b.level - 1])}>
            {inline(b.text, k)}
          </p>
        );
      case "rule":
        return <hr key={k} className="my-1 border-0 border-t border-line" />;
      case "quote":
        return (
          <blockquote key={k} className="m-0 flex flex-col gap-2 border-l-2 border-line-strong pl-3 text-muted">
            {renderBlocks(parseBlocks(b.text), k)}
          </blockquote>
        );
      case "list": {
        const items = b.items.map((it, j) => (
          <li key={`${k}.${j}`} className="pl-0.5">
            <div className="flex flex-col gap-1">{renderBlocks(parseBlocks(it), `${k}.${j}`)}</div>
          </li>
        ));
        return b.ordered ? (
          <ol key={k} start={b.start} className="m-0 flex list-decimal flex-col gap-1 pl-5 marker:text-muted">
            {items}
          </ol>
        ) : (
          <ul key={k} className="m-0 flex list-disc flex-col gap-1 pl-5 marker:text-muted">
            {items}
          </ul>
        );
      }
      case "para":
        return (
          <p key={k} className="m-0">
            {lines(b.lines, k)}
          </p>
        );
    }
  });
}

/** Renders untrusted Markdown text as React elements (never as HTML). */
export function MarkdownMessage({ text, className }: { text: string; className?: string }) {
  return (
    <div className={cx("flex min-w-0 flex-col gap-2 [overflow-wrap:anywhere]", className)}>
      {renderBlocks(parseBlocks(text), "md")}
    </div>
  );
}
