import type { ConversationDTO } from "@/shared/api/conversation-types";
import { parseConversationLabelsJSON } from "@/entities/conversation/lib/conversation-labels";

type SearchTokenKind = "word" | "phrase" | "and" | "or" | "lparen" | "rparen";

type SearchToken = {
  kind: SearchTokenKind;
  value: string;
  negated: boolean;
};

type SearchNode =
  | { kind: "term"; text: string }
  | { kind: "filter"; key: string; value: string }
  | { kind: "and"; children: SearchNode[] }
  | { kind: "or"; children: SearchNode[] }
  | { kind: "not"; child: SearchNode };

const KNOWN_QUALIFIERS = new Set([
  "intitle",
  "intext",
  "in",
  "from",
  "project",
  "proj",
  "model",
  "provider",
  "label",
  "tag",
  "is",
  "after",
  "since",
  "before",
  "until",
  "newer_than",
  "older_than",
]);

export function normalizeConversationSearchText(value: string) {
  return value.trim().toLocaleLowerCase();
}

/**
 * Preserves case for boolean operators (OR / AND) while trimming outer whitespace.
 */
export function normalizeConversationSearchQuery(value: string) {
  return value.trim();
}

export function conversationSearchHaystacks(item: ConversationDTO): string[] {
  return [
    item.publicID,
    item.title,
    item.projectName,
    ...parseConversationLabelsJSON(item.labelsJSON),
    item.model,
    item.provider,
  ].filter((value): value is string => Boolean(value?.trim()));
}

export function conversationSearchText(item: ConversationDTO): string {
  return conversationSearchHaystacks(item).join(" ");
}

function readQuotedString(input: string, start: number): [string, number] {
  let out = "";
  let i = start + 1;
  while (i < input.length) {
    const ch = input[i];
    if (ch === "\\" && i + 1 < input.length && input[i + 1] === '"') {
      out += '"';
      i += 2;
      continue;
    }
    if (ch === '"') {
      i += 1;
      break;
    }
    out += ch;
    i += 1;
  }
  return [out.trim(), i];
}

function tokenizeQuery(raw: string): SearchToken[] {
  const tokens: SearchToken[] = [];
  let i = 0;
  const n = raw.length;

  while (i < n) {
    while (i < n && /\s/.test(raw[i] ?? "")) {
      i += 1;
    }
    if (i >= n) {
      break;
    }

    const ch = raw[i];
    if (ch === "(") {
      tokens.push({ kind: "lparen", value: "(", negated: false });
      i += 1;
      continue;
    }
    if (ch === ")") {
      tokens.push({ kind: "rparen", value: ")", negated: false });
      i += 1;
      continue;
    }
    if (ch === "|") {
      tokens.push({ kind: "or", value: "|", negated: false });
      i += 1;
      continue;
    }

    let negated = false;
    if (ch === "-" && i + 1 < n && !/[\s)|]/.test(raw[i + 1] ?? "")) {
      negated = true;
      i += 1;
    }

    if (raw[i] === "(") {
      tokens.push({ kind: "lparen", value: "(", negated });
      i += 1;
      continue;
    }

    if (raw[i] === '"') {
      const [phrase, next] = readQuotedString(raw, i);
      i = next;
      if (phrase) {
        tokens.push({ kind: "phrase", value: phrase, negated });
      }
      continue;
    }

    let word = "";
    while (i < n) {
      const c = raw[i] ?? "";
      if (/[\s()|]/.test(c)) {
        break;
      }
      if (c === ":" && word.length > 0 && i + 1 < n && raw[i + 1] === '"') {
        word += ":";
        const [quoted, next] = readQuotedString(raw, i + 1);
        word += quoted;
        i = next;
        break;
      }
      word += c;
      i += 1;
    }

    if (!word) {
      continue;
    }
    if (!negated && word === "OR") {
      tokens.push({ kind: "or", value: "OR", negated: false });
      continue;
    }
    if (!negated && word === "AND") {
      tokens.push({ kind: "and", value: "AND", negated: false });
      continue;
    }
    tokens.push({ kind: "word", value: word, negated });
  }

  return tokens;
}

function parseWordOrFilter(word: string): SearchNode {
  const colonIdx = word.indexOf(":");
  if (colonIdx <= 0 || colonIdx >= word.length - 1) {
    return { kind: "term", text: word };
  }
  const key = word.slice(0, colonIdx).toLowerCase();
  const value = word.slice(colonIdx + 1).trim();
  if (!value || !KNOWN_QUALIFIERS.has(key)) {
    return { kind: "term", text: word };
  }
  return { kind: "filter", key, value };
}

function parseAST(raw: string): SearchNode | null {
  const tokens = tokenizeQuery(raw.trim());
  if (tokens.length === 0) {
    return null;
  }

  let pos = 0;

  function parseOr(depth: number): SearchNode | null {
    const first = parseAnd(depth);
    if (!first) {
      return null;
    }
    const children: SearchNode[] = [first];
    while (pos < tokens.length && tokens[pos]?.kind === "or") {
      pos += 1;
      const right = parseAnd(depth);
      if (right) {
        children.push(right);
      }
    }
    return children.length === 1 ? children[0]! : { kind: "or", children };
  }

  function parseAnd(depth: number): SearchNode | null {
    const children: SearchNode[] = [];
    while (pos < tokens.length) {
      const tok = tokens[pos];
      if (!tok || tok.kind === "or" || tok.kind === "rparen") {
        break;
      }
      if (tok.kind === "and") {
        pos += 1;
        continue;
      }
      const item = parsePrimary(depth);
      if (item) {
        children.push(item);
      }
    }
    if (children.length === 0) {
      return null;
    }
    return children.length === 1 ? children[0]! : { kind: "and", children };
  }

  function parsePrimary(depth: number): SearchNode | null {
    const tok = tokens[pos];
    if (!tok) {
      return null;
    }
    pos += 1;

    if (tok.kind === "lparen") {
      if (depth >= 4) {
        return null;
      }
      const inner = parseOr(depth + 1);
      if (tokens[pos]?.kind === "rparen") {
        pos += 1;
      }
      if (!inner) {
        return null;
      }
      return tok.negated ? { kind: "not", child: inner } : inner;
    }

    if (tok.kind === "rparen" || tok.kind === "and" || tok.kind === "or") {
      return null;
    }

    const leaf: SearchNode =
      tok.kind === "phrase" ? { kind: "term", text: tok.value } : parseWordOrFilter(tok.value);
    return tok.negated ? { kind: "not", child: leaf } : leaf;
  }

  return parseOr(0);
}

/**
 * Extracts positive text terms and quoted phrases for UI highlighting.
 */
export function extractConversationSearchHighlightTerms(query: string): string[] {
  const root = parseAST(query);
  if (!root) {
    return [];
  }

  const seen = new Set<string>();
  const terms: string[] = [];

  const add = (text: string) => {
    const trimmed = text.trim();
    if (!trimmed) {
      return;
    }
    const lower = trimmed.toLocaleLowerCase();
    if (seen.has(lower)) {
      return;
    }
    seen.add(lower);
    terms.push(trimmed);
  };

  const walk = (node: SearchNode, negated: boolean) => {
    if (node.kind === "not") {
      walk(node.child, !negated);
      return;
    }
    if (node.kind === "and" || node.kind === "or") {
      for (const child of node.children) {
        walk(child, negated);
      }
      return;
    }
    if (negated) {
      return;
    }
    if (node.kind === "term") {
      add(node.text);
      return;
    }
    if (node.kind === "filter" && (node.key === "intitle" || node.key === "intext")) {
      add(node.value);
    }
  };

  walk(root, false);
  return terms;
}

function parseDateFilterMs(raw: string, isBefore: boolean): number | null {
  const rel = raw.toLowerCase().match(/^(\d+)([dwmy])$/);
  if (rel) {
    const amount = Number(rel[1]);
    const unit = rel[2];
    const now = new Date();
    if (unit === "d") now.setDate(now.getDate() - amount);
    if (unit === "w") now.setDate(now.getDate() - amount * 7);
    if (unit === "m") now.setMonth(now.getMonth() - amount);
    if (unit === "y") now.setFullYear(now.getFullYear() - amount);
    return now.getTime();
  }
  const normalized = raw.replaceAll("/", "-");
  const dateMatch = normalized.match(/^(\d{4})(?:-(\d{1,2})(?:-(\d{1,2}))?)?$/);
  if (!dateMatch) {
    return null;
  }
  const year = Number(dateMatch[1]);
  const month = dateMatch[2] ? Number(dateMatch[2]) - 1 : 0;
  const day = dateMatch[3] ? Number(dateMatch[3]) : 1;
  const date = new Date(year, month, day);
  if (Number.isNaN(date.getTime())) {
    return null;
  }
  if (isBefore) {
    if (dateMatch[3]) date.setDate(date.getDate() + 1);
    else if (dateMatch[2]) date.setMonth(date.getMonth() + 1);
    else date.setFullYear(date.getFullYear() + 1);
  }
  return date.getTime();
}

export function conversationMatchesSearch(item: ConversationDTO, query: string): boolean {
  const trimmed = query.trim();
  if (!trimmed) {
    return true;
  }
  const root = parseAST(trimmed);
  if (!root) {
    return true;
  }

  const haystacks = conversationSearchHaystacks(item).map((v) => v.toLocaleLowerCase());
  const titleLower = (item.title ?? "").toLocaleLowerCase();
  const projectLower = (item.projectName ?? "").toLocaleLowerCase();
  const modelLower = (item.model ?? "").toLocaleLowerCase();
  const providerLower = (item.provider ?? "").toLocaleLowerCase();
  const labelsLower = parseConversationLabelsJSON(item.labelsJSON).map((v) => v.toLocaleLowerCase());
  const updatedMs = new Date(item.updatedAt).getTime();

  const evalNode = (node: SearchNode): boolean => {
    switch (node.kind) {
      case "and":
        return node.children.every(evalNode);
      case "or":
        return node.children.some(evalNode);
      case "not":
        return !evalNode(node.child);
      case "term": {
        const needle = node.text.toLocaleLowerCase();
        return haystacks.some((h) => h.includes(needle));
      }
      case "filter": {
        const val = node.value.toLocaleLowerCase();
        switch (node.key) {
          case "intitle":
            return titleLower.includes(val);
          case "project":
          case "proj":
            return projectLower.includes(val);
          case "model":
            return modelLower.includes(val);
          case "provider":
            return providerLower.includes(val);
          case "label":
          case "tag":
            return labelsLower.some((l) => l.includes(val));
          case "is":
            if (val === "starred" || val === "star") return Boolean(item.isStarred);
            if (val === "archived" || val === "archive") return item.status === "archived";
            if (val === "active") return item.status !== "archived";
            if (val === "shared" || val === "share") return item.shareStatus === "active";
            return true;
          case "after":
          case "since":
          case "newer_than": {
            const bound = parseDateFilterMs(node.value, false);
            return bound === null || Number.isNaN(updatedMs) || updatedMs >= bound;
          }
          case "before":
          case "until":
          case "older_than": {
            const bound = parseDateFilterMs(node.value, true);
            return bound === null || Number.isNaN(updatedMs) || updatedMs < bound;
          }
          default:
            return true;
        }
      }
    }
  };

  return evalNode(root);
}
