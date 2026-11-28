package conversation

import (
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	maxSearchASTNodes  = 32
	maxSearchNestDepth = 4
	maxSnippetRunes    = 120
)

type searchTokenKind int

const (
	tokenWord searchTokenKind = iota
	tokenPhrase
	tokenAnd
	tokenOr
	tokenLParen
	tokenRParen
)

type searchToken struct {
	kind    searchTokenKind
	value   string
	negated bool
	raw     string
}

type searchNodeKind int

const (
	nodeTerm searchNodeKind = iota
	nodeFilter
	nodeAnd
	nodeOr
	nodeNot
)

type searchScope int

const (
	scopeAll searchScope = iota
	scopeTitle
	scopeMessage
)

type searchFilterKey string

const (
	filterIntitle   searchFilterKey = "intitle"
	filterIntext    searchFilterKey = "intext"
	filterIn        searchFilterKey = "in"
	filterFrom      searchFilterKey = "from"
	filterProject   searchFilterKey = "project"
	filterModel     searchFilterKey = "model"
	filterProvider  searchFilterKey = "provider"
	filterLabel     searchFilterKey = "label"
	filterIs        searchFilterKey = "is"
	filterAfter     searchFilterKey = "after"
	filterBefore    searchFilterKey = "before"
	filterNewerThan searchFilterKey = "newer_than"
	filterOlderThan searchFilterKey = "older_than"
)

type searchNode struct {
	kind      searchNodeKind
	text      string
	filterKey searchFilterKey
	filterVal string
	children  []*searchNode
}

type parsedSearchQuery struct {
	root           *searchNode
	defaultScope   searchScope
	highlightTerms []string
	messageRoles   []string
	hasTextTerms   bool
}

func parseConversationSearchQuery(raw string) *parsedSearchQuery {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	tokens := tokenizeSearchQuery(trimmed)
	if len(tokens) == 0 {
		return nil
	}

	p := &searchParser{
		tokens: tokens,
	}
	root := p.parseOr(0)
	if root == nil {
		return nil
	}

	parsed := &parsedSearchQuery{
		root:         root,
		defaultScope: scopeAll,
	}
	parsed.collectMetadata(root, false)
	return parsed
}

func tokenizeSearchQuery(input string) []searchToken {
	runes := []rune(input)
	n := len(runes)
	tokens := make([]searchToken, 0, 8)

	i := 0
	for i < n {
		for i < n && unicode.IsSpace(runes[i]) {
			i++
		}
		if i >= n {
			break
		}

		ch := runes[i]
		switch ch {
		case '(':
			tokens = append(tokens, searchToken{kind: tokenLParen, value: "(", raw: "("})
			i++
			continue
		case ')':
			tokens = append(tokens, searchToken{kind: tokenRParen, value: ")", raw: ")"})
			i++
			continue
		case '|':
			tokens = append(tokens, searchToken{kind: tokenOr, value: "|", raw: "|"})
			i++
			continue
		}

		negated := false
		if ch == '-' && i+1 < n && !unicode.IsSpace(runes[i+1]) && runes[i+1] != ')' && runes[i+1] != '|' {
			negated = true
			i++
			ch = runes[i]
		}

		if ch == '(' {
			// Handle -(expr) by keeping negated on LParen.
			tokens = append(tokens, searchToken{kind: tokenLParen, value: "(", negated: negated, raw: "-("})
			i++
			continue
		}

		if ch == '"' {
			phrase, next := readQuotedString(runes, i)
			i = next
			if phrase != "" {
				tokens = append(tokens, searchToken{
					kind:    tokenPhrase,
					value:   phrase,
					negated: negated,
					raw:     phrase,
				})
			}
			continue
		}

		// Read a word or key:"quoted value" token.
		start := i
		var buf strings.Builder
		for i < n {
			r := runes[i]
			if unicode.IsSpace(r) || r == '(' || r == ')' || r == '|' {
				break
			}
			if r == ':' && buf.Len() > 0 && i+1 < n && runes[i+1] == '"' {
				buf.WriteRune(r)
				quoted, next := readQuotedString(runes, i+1)
				buf.WriteString(quoted)
				i = next
				break
			}
			buf.WriteRune(r)
			i++
		}
		word := buf.String()
		rawWord := string(runes[start:i])
		if word == "" {
			continue
		}

		if !negated && word == "OR" {
			tokens = append(tokens, searchToken{kind: tokenOr, value: "OR", raw: rawWord})
			continue
		}
		if !negated && word == "AND" {
			tokens = append(tokens, searchToken{kind: tokenAnd, value: "AND", raw: rawWord})
			continue
		}

		tokens = append(tokens, searchToken{
			kind:    tokenWord,
			value:   word,
			negated: negated,
			raw:     rawWord,
		})
	}

	return tokens
}

func readQuotedString(runes []rune, start int) (string, int) {
	// start points to opening '"'
	n := len(runes)
	var buf strings.Builder
	i := start + 1
	for i < n {
		if runes[i] == '\\' && i+1 < n && runes[i+1] == '"' {
			buf.WriteRune('"')
			i += 2
			continue
		}
		if runes[i] == '"' {
			i++
			break
		}
		buf.WriteRune(runes[i])
		i++
	}
	return strings.TrimSpace(buf.String()), i
}

type searchParser struct {
	tokens    []searchToken
	pos       int
	nodeCount int
}

func (p *searchParser) peek() (searchToken, bool) {
	if p.pos >= len(p.tokens) {
		return searchToken{}, false
	}
	return p.tokens[p.pos], true
}

func (p *searchParser) next() (searchToken, bool) {
	if p.pos >= len(p.tokens) {
		return searchToken{}, false
	}
	tok := p.tokens[p.pos]
	p.pos++
	return tok, true
}

func (p *searchParser) canAddNode() bool {
	return p.nodeCount < maxSearchASTNodes
}

func (p *searchParser) parseOr(depth int) *searchNode {
	left := p.parseAnd(depth)
	if left == nil {
		return nil
	}

	children := []*searchNode{left}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokenOr {
			break
		}
		p.next()
		right := p.parseAnd(depth)
		if right == nil {
			continue
		}
		children = append(children, right)
	}

	if len(children) == 1 {
		return children[0]
	}
	return &searchNode{kind: nodeOr, children: children}
}

func (p *searchParser) parseAnd(depth int) *searchNode {
	var children []*searchNode
	for {
		tok, ok := p.peek()
		if !ok || tok.kind == tokenOr || tok.kind == tokenRParen {
			break
		}
		if tok.kind == tokenAnd {
			p.next()
			continue
		}
		item := p.parsePrimary(depth)
		if item != nil {
			children = append(children, item)
		}
	}

	if len(children) == 0 {
		return nil
	}
	if len(children) == 1 {
		return children[0]
	}
	return &searchNode{kind: nodeAnd, children: children}
}

func (p *searchParser) parsePrimary(depth int) *searchNode {
	tok, ok := p.next()
	if !ok {
		return nil
	}

	if tok.kind == tokenLParen {
		if depth >= maxSearchNestDepth {
			// Skip excessive nesting gracefully.
			for {
				t, has := p.peek()
				if !has {
					break
				}
				p.next()
				if t.kind == tokenRParen {
					break
				}
			}
			return nil
		}
		inner := p.parseOr(depth + 1)
		if nextTok, has := p.peek(); has && nextTok.kind == tokenRParen {
			p.next()
		}
		if inner == nil {
			return nil
		}
		if tok.negated {
			return &searchNode{kind: nodeNot, children: []*searchNode{inner}}
		}
		return inner
	}

	if tok.kind == tokenRParen || tok.kind == tokenAnd || tok.kind == tokenOr {
		return nil
	}

	if !p.canAddNode() {
		return nil
	}
	p.nodeCount++

	var leaf *searchNode
	if tok.kind == tokenPhrase {
		leaf = &searchNode{kind: nodeTerm, text: tok.value}
	} else {
		leaf = parseWordOrFilter(tok.value)
	}

	if tok.negated {
		return &searchNode{kind: nodeNot, children: []*searchNode{leaf}}
	}
	return leaf
}

func parseWordOrFilter(word string) *searchNode {
	colonIdx := strings.IndexByte(word, ':')
	if colonIdx <= 0 || colonIdx >= len(word)-1 {
		return &searchNode{kind: nodeTerm, text: word}
	}

	rawKey := strings.ToLower(word[:colonIdx])
	rawVal := strings.TrimSpace(word[colonIdx+1:])
	if rawVal == "" {
		return &searchNode{kind: nodeTerm, text: word}
	}

	key, normalizedVal, ok := resolveSearchFilter(rawKey, rawVal)
	if !ok {
		// Unrecognized key:value (e.g. URL, error:msg, C:\path) degrades to plain text term.
		return &searchNode{kind: nodeTerm, text: word}
	}

	return &searchNode{
		kind:      nodeFilter,
		filterKey: key,
		filterVal: normalizedVal,
	}
}

func resolveSearchFilter(rawKey string, rawVal string) (searchFilterKey, string, bool) {
	lowerVal := strings.ToLower(rawVal)
	switch rawKey {
	case "intitle":
		return filterIntitle, rawVal, true
	case "intext":
		return filterIntext, rawVal, true
	case "in":
		switch lowerVal {
		case "title", "titles":
			return filterIn, "title", true
		case "message", "messages", "text", "body", "content":
			return filterIn, "message", true
		case "starred":
			return filterIs, "starred", true
		case "archived", "archive":
			return filterIs, "archived", true
		case "active":
			return filterIs, "active", true
		case "shared":
			return filterIs, "shared", true
		default:
			return "", "", false
		}
	case "from":
		switch lowerVal {
		case "user", "me", "self", "human":
			return filterFrom, "user", true
		case "assistant", "ai", "bot", "model":
			return filterFrom, "assistant", true
		default:
			return "", "", false
		}
	case "project", "proj":
		return filterProject, rawVal, true
	case "model":
		return filterModel, rawVal, true
	case "provider":
		return filterProvider, rawVal, true
	case "label", "tag":
		return filterLabel, rawVal, true
	case "is":
		switch lowerVal {
		case "starred", "star":
			return filterIs, "starred", true
		case "archived", "archive":
			return filterIs, "archived", true
		case "active":
			return filterIs, "active", true
		case "shared", "share":
			return filterIs, "shared", true
		default:
			return "", "", false
		}
	case "after", "since":
		if _, ok := parseSearchDateBound(rawVal, time.Now(), false); ok {
			return filterAfter, rawVal, true
		}
		return "", "", false
	case "before", "until":
		if _, ok := parseSearchDateBound(rawVal, time.Now(), true); ok {
			return filterBefore, rawVal, true
		}
		return "", "", false
	case "newer_than":
		if _, ok := parseRelativeDuration(rawVal, time.Now()); ok {
			return filterNewerThan, rawVal, true
		}
		return "", "", false
	case "older_than":
		if _, ok := parseRelativeDuration(rawVal, time.Now()); ok {
			return filterOlderThan, rawVal, true
		}
		return "", "", false
	default:
		return "", "", false
	}
}

func (q *parsedSearchQuery) collectMetadata(node *searchNode, negated bool) {
	if node == nil {
		return
	}
	switch node.kind {
	case nodeNot:
		for _, child := range node.children {
			q.collectMetadata(child, !negated)
		}
	case nodeAnd, nodeOr:
		for _, child := range node.children {
			q.collectMetadata(child, negated)
		}
	case nodeTerm:
		if !negated && node.text != "" {
			q.hasTextTerms = true
			q.appendHighlightTerm(node.text)
		}
	case nodeFilter:
		if negated {
			return
		}
		switch node.filterKey {
		case filterIn:
			if node.filterVal == "title" {
				q.defaultScope = scopeTitle
			} else if node.filterVal == "message" {
				q.defaultScope = scopeMessage
			}
		case filterIntitle, filterIntext:
			q.hasTextTerms = true
			q.appendHighlightTerm(node.filterVal)
		case filterFrom:
			q.appendMessageRole(node.filterVal)
		}
	}
}

func (q *parsedSearchQuery) appendHighlightTerm(term string) {
	lower := strings.ToLower(term)
	for _, existing := range q.highlightTerms {
		if strings.ToLower(existing) == lower {
			return
		}
	}
	q.highlightTerms = append(q.highlightTerms, term)
}

func (q *parsedSearchQuery) appendMessageRole(role string) {
	for _, existing := range q.messageRoles {
		if existing == role {
			return
		}
	}
	q.messageRoles = append(q.messageRoles, role)
}

// buildSQL 将解析后的搜索 AST 编译为兼容 PostgreSQL 和 SQLite 的参数化 SQL。
func (q *parsedSearchQuery) buildSQL(now time.Time) (string, []any) {
	if q == nil || q.root == nil {
		return "", nil
	}
	var args []any
	clause := q.compileNode(q.root, now, &args)
	return clause, args
}

func (q *parsedSearchQuery) compileNode(node *searchNode, now time.Time, args *[]any) string {
	if node == nil {
		return "1 = 1"
	}
	switch node.kind {
	case nodeAnd:
		parts := make([]string, 0, len(node.children))
		for _, child := range node.children {
			part := q.compileNode(child, now, args)
			if part != "" && part != "1 = 1" {
				parts = append(parts, "("+part+")")
			}
		}
		if len(parts) == 0 {
			return "1 = 1"
		}
		return strings.Join(parts, " AND ")
	case nodeOr:
		parts := make([]string, 0, len(node.children))
		for _, child := range node.children {
			part := q.compileNode(child, now, args)
			if part != "" {
				parts = append(parts, "("+part+")")
			}
		}
		if len(parts) == 0 {
			return "1 = 1"
		}
		return strings.Join(parts, " OR ")
	case nodeNot:
		if len(node.children) == 0 {
			return "1 = 1"
		}
		inner := q.compileNode(node.children[0], now, args)
		if inner == "" || inner == "1 = 1" {
			return "1 = 1"
		}
		return "NOT (" + inner + ")"
	case nodeTerm:
		return q.compileTerm(node.text, q.defaultScope, args)
	case nodeFilter:
		return q.compileFilter(node.filterKey, node.filterVal, now, args)
	default:
		return "1 = 1"
	}
}

func (q *parsedSearchQuery) compileTerm(term string, scope searchScope, args *[]any) string {
	like := conversationSearchLikePattern(term)
	switch scope {
	case scopeTitle:
		*args = append(*args, like)
		return "LOWER(chat_conversations.title) LIKE ? ESCAPE '!'"
	case scopeMessage:
		return q.compileMessageContentLike(like, args)
	default:
		*args = append(*args,
			like, like, like, like, like,
			like, like, like,
		)
		msgClause := q.compileMessageContentLike(like, args)
		return `(LOWER(chat_conversations.title) LIKE ? ESCAPE '!'
			OR LOWER(chat_conversations.public_id) LIKE ? ESCAPE '!'
			OR LOWER(chat_conversations.labels_json) LIKE ? ESCAPE '!'
			OR LOWER(chat_conversations.model) LIKE ? ESCAPE '!'
			OR LOWER(chat_conversations.provider) LIKE ? ESCAPE '!'
			OR EXISTS (
				SELECT 1
				FROM chat_conversation_projects AS projects
				WHERE projects.id = chat_conversations.project_id
					AND projects.user_id = chat_conversations.user_id
					AND projects.deleted_at IS NULL
					AND (
						LOWER(projects.name) LIKE ? ESCAPE '!'
						OR LOWER(projects.public_id) LIKE ? ESCAPE '!'
						OR LOWER(projects.description) LIKE ? ESCAPE '!'
					)
			)
			OR ` + msgClause + `)`
	}
}

func (q *parsedSearchQuery) compileMessageContentLike(like string, args *[]any) string {
	roleClause := "messages.role IN ('user', 'assistant')"
	if len(q.messageRoles) == 1 {
		if q.messageRoles[0] == "user" {
			roleClause = "messages.role = 'user'"
		} else if q.messageRoles[0] == "assistant" {
			roleClause = "messages.role = 'assistant'"
		}
	}
	*args = append(*args, like)
	return `EXISTS (
		SELECT 1
		FROM chat_messages AS messages
		WHERE messages.conversation_id = chat_conversations.id
			AND messages.user_id = chat_conversations.user_id
			AND messages.deleted_at IS NULL
			AND ` + roleClause + `
			AND LOWER(messages.content) LIKE ? ESCAPE '!'
	)`
}

func (q *parsedSearchQuery) compileFilter(key searchFilterKey, val string, now time.Time, args *[]any) string {
	switch key {
	case filterIn:
		// Scope modifier only; applies to term nodes.
		return "1 = 1"
	case filterIntitle:
		return q.compileTerm(val, scopeTitle, args)
	case filterIntext:
		return q.compileTerm(val, scopeMessage, args)
	case filterFrom:
		*args = append(*args, val)
		return `EXISTS (
			SELECT 1
			FROM chat_messages AS messages
			WHERE messages.conversation_id = chat_conversations.id
				AND messages.user_id = chat_conversations.user_id
				AND messages.deleted_at IS NULL
				AND messages.role = ?
		)`
	case filterProject:
		like := conversationSearchLikePattern(val)
		*args = append(*args, like, like, like)
		return `EXISTS (
			SELECT 1
			FROM chat_conversation_projects AS projects
			WHERE projects.id = chat_conversations.project_id
				AND projects.user_id = chat_conversations.user_id
				AND projects.deleted_at IS NULL
				AND (
					LOWER(projects.name) LIKE ? ESCAPE '!'
					OR LOWER(projects.public_id) LIKE ? ESCAPE '!'
					OR LOWER(projects.description) LIKE ? ESCAPE '!'
				)
		)`
	case filterModel:
		like := conversationSearchLikePattern(val)
		*args = append(*args, like)
		return "LOWER(chat_conversations.model) LIKE ? ESCAPE '!'"
	case filterProvider:
		like := conversationSearchLikePattern(val)
		*args = append(*args, like)
		return "LOWER(chat_conversations.provider) LIKE ? ESCAPE '!'"
	case filterLabel:
		like := conversationSearchLikePattern(val)
		*args = append(*args, like)
		return "LOWER(chat_conversations.labels_json) LIKE ? ESCAPE '!'"
	case filterIs:
		switch val {
		case "starred":
			return "chat_conversations.is_starred = TRUE"
		case "archived":
			return "chat_conversations.status = 'archived'"
		case "active":
			return "chat_conversations.status != 'archived'"
		case "shared":
			return `EXISTS (
				SELECT 1
				FROM chat_conversation_shares AS shares
				WHERE shares.conversation_id = chat_conversations.id
					AND shares.deleted_at IS NULL
					AND shares.status = 'active'
			)`
		}
	case filterAfter:
		if bound, ok := parseSearchDateBound(val, now, false); ok {
			*args = append(*args, bound)
			return "chat_conversations.updated_at >= ?"
		}
	case filterBefore:
		if bound, ok := parseSearchDateBound(val, now, true); ok {
			*args = append(*args, bound)
			return "chat_conversations.updated_at < ?"
		}
	case filterNewerThan:
		if bound, ok := parseRelativeDuration(val, now); ok {
			*args = append(*args, bound)
			return "chat_conversations.updated_at >= ?"
		}
	case filterOlderThan:
		if bound, ok := parseRelativeDuration(val, now); ok {
			*args = append(*args, bound)
			return "chat_conversations.updated_at < ?"
		}
	}
	return "1 = 1"
}

// buildRelevanceSQL 计算轻量相关性排序权重：标题命中 (+30) > 项目/标签命中 (+20) > 正文命中 (+10)。
func (q *parsedSearchQuery) buildRelevanceSQL() (string, []any) {
	if q == nil || len(q.highlightTerms) == 0 {
		return "", nil
	}

	// Cap scoring terms to keep SQL concise and fast.
	terms := q.highlightTerms
	if len(terms) > 5 {
		terms = terms[:5]
	}

	var scoreParts []string
	var args []any

	for _, term := range terms {
		like := conversationSearchLikePattern(term)
		scoreParts = append(scoreParts, "(CASE WHEN LOWER(chat_conversations.title) LIKE ? ESCAPE '!' THEN 30 ELSE 0 END)")
		args = append(args, like)

		scoreParts = append(scoreParts, "(CASE WHEN LOWER(chat_conversations.labels_json) LIKE ? ESCAPE '!' THEN 20 ELSE 0 END)")
		args = append(args, like)
	}

	return "(" + strings.Join(scoreParts, " + ") + ")", args
}

func parseSearchDateBound(raw string, now time.Time, isBefore bool) (time.Time, bool) {
	if rel, ok := parseRelativeDuration(raw, now); ok {
		return rel, true
	}

	normalized := strings.ReplaceAll(strings.TrimSpace(raw), "/", "-")
	loc := now.Location()

	if t, err := time.ParseInLocation("2006-01-02", normalized, loc); err == nil {
		if isBefore {
			return t.AddDate(0, 0, 1), true
		}
		return t, true
	}
	if t, err := time.ParseInLocation("2006-01", normalized, loc); err == nil {
		if isBefore {
			return t.AddDate(0, 1, 0), true
		}
		return t, true
	}
	if len(normalized) == 4 {
		if year, err := strconv.Atoi(normalized); err == nil && year >= 1970 && year <= 2100 {
			t := time.Date(year, 1, 1, 0, 0, 0, 0, loc)
			if isBefore {
				return t.AddDate(1, 0, 0), true
			}
			return t, true
		}
	}
	return time.Time{}, false
}

func parseRelativeDuration(raw string, now time.Time) (time.Time, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if len(trimmed) < 2 {
		return time.Time{}, false
	}
	unit := trimmed[len(trimmed)-1]
	amount, err := strconv.Atoi(trimmed[:len(trimmed)-1])
	if err != nil || amount <= 0 || amount > 3650 {
		return time.Time{}, false
	}
	switch unit {
	case 'd':
		return now.AddDate(0, 0, -amount), true
	case 'w':
		return now.AddDate(0, 0, -amount*7), true
	case 'm':
		return now.AddDate(0, -amount, 0), true
	case 'y':
		return now.AddDate(-amount, 0, 0), true
	default:
		return time.Time{}, false
	}
}

// extractSearchSnippet 从消息正文中截取包含命中关键词的上下文片段。
func extractSearchSnippet(content string, terms []string) string {
	collapsed := collapseSearchWhitespace(content)
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	lowerRunes := []rune(strings.ToLower(collapsed))

	matchPos := -1
	for _, term := range terms {
		needle := []rune(strings.ToLower(strings.TrimSpace(term)))
		if len(needle) == 0 {
			continue
		}
		if idx := indexRunes(lowerRunes, needle); idx >= 0 {
			if matchPos == -1 || idx < matchPos {
				matchPos = idx
			}
		}
	}

	if matchPos < 0 {
		if len(runes) <= maxSnippetRunes {
			return collapsed
		}
		return string(runes[:maxSnippetRunes]) + "…"
	}

	const leadingContext = 36
	start := matchPos - leadingContext
	if start < 0 {
		start = 0
	}
	end := start + maxSnippetRunes
	if end > len(runes) {
		end = len(runes)
		start = end - maxSnippetRunes
		if start < 0 {
			start = 0
		}
	}

	var out strings.Builder
	if start > 0 {
		out.WriteString("…")
	}
	out.WriteString(string(runes[start:end]))
	if end < len(runes) {
		out.WriteString("…")
	}
	return out.String()
}

func collapseSearchWhitespace(input string) string {
	fields := strings.Fields(input)
	return strings.Join(fields, " ")
}

func indexRunes(haystack []rune, needle []rune) int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return -1
	}
	limit := len(haystack) - len(needle)
	for i := 0; i <= limit; i++ {
		matched := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}
