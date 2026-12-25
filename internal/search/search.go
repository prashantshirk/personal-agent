package search

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	HighlightStart = "\x02"
	HighlightEnd   = "\x03"

	rowBase     = int64(1) << 61
	noteBit     = int64(1) << 60
	pageBits    = 20
	maxPage     = int64(1)<<pageBits - 1
	maxMatches  = 3000
	fuzzyLimit  = 120
	fuzzyWord   = 0.7
	fuzzyNeeded = 0.5
)

var lineBreakHyphen = regexp.MustCompile(`-\s*\r?\n\s*`)
var whitespace = regexp.MustCompile(`\s+`)
var searchToken = regexp.MustCompile(`"(?:[^"]|"")*"|\S+`)

var stopwords = wordSet(`a an the is are was were be been am do does did have has had i me my mine we our you your it its this that these those
of in on at to for from with by about and or as what whats which who where wheres when how can could would please find show search look get give tell need want there any some all send see`)

type Filter struct {
	Type, Tag     string
	After, Before time.Time
}

type Result struct {
	Kind           string
	RefID          int64
	Page           int
	Title, Snippet string
	CreatedAt      string
	Highlight      string
	Name           string
	Pages          int
}

type match struct {
	rowID int64
	kind  string
	refID int64
	page  int
	pages int
}

func wordSet(words string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.Fields(words) {
		set[word] = true
	}
	return set
}

func Normalize(s string) string {
	s = norm.NFC.String(s)
	s = lineBreakHyphen.ReplaceAllString(s, "")
	return strings.ToLower(strings.TrimSpace(whitespace.ReplaceAllString(s, " ")))
}

func Parse(raw string) (string, Filter, error) {
	var f Filter
	var terms []string
	for _, part := range searchToken.FindAllString(raw, -1) {
		lower := strings.ToLower(part)
		var err error
		switch {
		case strings.HasPrefix(lower, `"`):
			terms = append(terms, part)
		case strings.HasPrefix(lower, "type:"):
			f.Type = strings.TrimPrefix(lower, "type:")
		case strings.HasPrefix(lower, "tag:"):
			f.Tag = part[len("tag:"):]
		case strings.HasPrefix(lower, "after:"):
			f.After, err = time.Parse("2006-01-02", strings.TrimPrefix(lower, "after:"))
		case strings.HasPrefix(lower, "before:"):
			f.Before, err = time.Parse("2006-01-02", strings.TrimPrefix(lower, "before:"))
		default:
			terms = append(terms, part)
		}
		if err != nil {
			return "", f, fmt.Errorf("invalid date %q", part)
		}
	}
	if _, ok := typeConditions[f.Type]; !ok {
		return "", f, fmt.Errorf("unsupported type filter %q", f.Type)
	}
	return Normalize(strings.Join(terms, " ")), f, nil
}

func nameIn(extensions string) string {
	var parts []string
	for _, ext := range strings.Fields(extensions) {
		parts = append(parts, "lower(f.name) LIKE '%."+ext+"'")
	}
	return strings.Join(parts, " OR ")
}

var typeConditions = map[string]string{
	"":      "",
	"note":  "",
	"file":  "1",
	"pdf":   "f.mime='application/pdf' OR " + nameIn("pdf"),
	"photo": "f.mime LIKE 'image/%'",
	"video": "f.mime LIKE 'video/%'",
	"doc":   nameIn("doc docx odt rtf txt md pptx ppt"),
	"sheet": nameIn("xlsx xls csv tsv ods"),
	"code":  nameIn("go py js ts java c cpp h rs sh json html css yml yaml sql xml toml"),
}

func (f Filter) sourceConditions(alias string, isNote bool) (string, []any) {
	conditions := []string{"1"}
	var args []any
	if isNote && f.Type != "" && f.Type != "note" || !isNote && f.Type == "note" {
		conditions = append(conditions, "0")
	}
	if condition := typeConditions[f.Type]; !isNote && condition != "" {
		conditions = append(conditions, "("+condition+")")
	}
	if f.Tag != "" {
		conditions = append(conditions, "instr(lower(COALESCE("+alias+".tags,'')),?)>0")
		args = append(args, strings.ToLower(f.Tag))
	}
	if !f.After.IsZero() {
		conditions = append(conditions, alias+".created_at>=?")
		args = append(args, f.After.Format("2006-01-02"))
	}
	if !f.Before.IsZero() {
		conditions = append(conditions, alias+".created_at<?")
		args = append(args, f.Before.AddDate(0, 0, 1).Format("2006-01-02"))
	}
	return strings.Join(conditions, " AND "), args
}

func Terms(query string) []string {
	var all, kept []string
	for _, token := range searchToken.FindAllString(query, -1) {
		if strings.HasPrefix(token, `"`) {
			if hasWord(token) {
				all, kept = append(all, token), append(kept, token)
			}
			continue
		}
		token = strings.TrimFunc(token, func(r rune) bool { return !isWordRune(r) })
		if token == "" {
			continue
		}
		all = append(all, token)
		if !stopwords[token] {
			kept = append(kept, token)
		}
	}
	if len(kept) == 0 {
		return all
	}
	return kept
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) }
func hasWord(s string) bool  { return strings.IndexFunc(s, isWordRune) >= 0 }

func Query(ctx context.Context, db *sql.DB, raw string, limit, offset int) ([]Result, string, error) {
	query, filter, err := Parse(raw)
	if err != nil {
		return nil, "", err
	}
	if limit < 1 || limit > 100 {
		limit = 10
	}
	offset = max(offset, 0)
	terms := Terms(query)
	if len(terms) == 0 {
		if filter == (Filter{}) || query != "" {
			return nil, "and", nil
		}
		results, err := recent(ctx, db, filter, limit, offset)
		return results, "filter", err
	}
	for _, operator := range []string{"and", "or"} {
		expression := joinTerms(terms, " "+strings.ToUpper(operator)+" ")
		matches, err := findMatches(ctx, db, "search_fts", expression, filter, maxMatches)
		if err != nil {
			return nil, operator, err
		}
		if len(matches) > 0 {
			results, err := loadResults(ctx, db, expression, window(group(matches), limit, offset))
			return results, operator, err
		}
		if len(terms) == 1 {
			break
		}
	}
	results, err := fuzzy(ctx, db, terms, filter)
	return window(results, limit, offset), "fuzzy", err
}

func window[T any](items []T, limit, offset int) []T {
	if offset >= len(items) {
		return nil
	}
	return items[offset:min(offset+limit, len(items))]
}

func joinTerms(terms []string, operator string) string {
	quoted := make([]string, 0, len(terms))
	for _, term := range terms {
		quoted = append(quoted, quoteToken(term))
	}
	return strings.Join(quoted, operator)
}

func quoteToken(token string) string {
	if strings.HasPrefix(token, `"`) {
		return quote(strings.ReplaceAll(strings.Trim(token, `"`), `""`, `"`))
	}
	if len([]rune(token)) >= 3 {
		return quote(token) + "*"
	}
	return quote(token)
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func findMatches(ctx context.Context, db *sql.DB, table, expression string, f Filter, limit int) ([]match, error) {
	noteWhere, noteArgs := f.sourceConditions("n", true)
	fileWhere, fileArgs := f.sourceConditions("f", false)
	args := append([]any{expression}, noteArgs...)
	args = append(append(args, fileArgs...), limit)
	rows, err := db.QueryContext(ctx, `SELECT rowid,kind,CAST(ref_id AS INTEGER),COALESCE(CAST(page AS INTEGER),0) FROM `+table+` WHERE `+table+` MATCH ? AND (
(kind='note' AND EXISTS(SELECT 1 FROM notes n WHERE n.id=CAST(ref_id AS INTEGER) AND `+noteWhere+`)) OR
(kind='file' AND EXISTS(SELECT 1 FROM files f WHERE f.id=CAST(ref_id AS INTEGER) AND `+fileWhere+`)))
ORDER BY bm25(`+table+`,8.0,5.0,1.0) LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []match
	for rows.Next() {
		var m match
		if err := rows.Scan(&m.rowID, &m.kind, &m.refID, &m.page); err != nil {
			return nil, err
		}
		matches = append(matches, m)
	}
	return matches, rows.Err()
}

func group(matches []match) []match {
	type key struct {
		kind string
		id   int64
	}
	index := map[key]int{}
	var grouped []match
	for _, m := range matches {
		k := key{m.kind, m.refID}
		at, seen := index[k]
		if !seen {
			at = len(grouped)
			index[k] = at
			grouped = append(grouped, m)
		}
		if m.page > 0 {
			grouped[at].pages++
			if grouped[at].page == 0 {
				grouped[at].page, grouped[at].rowID = m.page, m.rowID
			}
		}
	}
	return grouped
}

func loadResults(ctx context.Context, db *sql.DB, expression string, matches []match) ([]Result, error) {
	var results []Result
	for _, m := range matches {
		if m.kind == "file" {
			if err := bestPage(ctx, db, expression, &m); err != nil {
				return nil, err
			}
		}
		r := Result{Kind: m.kind, RefID: m.refID, Page: m.page, Pages: m.pages}
		err := db.QueryRowContext(ctx, `SELECT title,snippet(search_fts,2,char(2),char(3),' … ',22) FROM search_fts WHERE search_fts MATCH ? AND rowid=?`, expression, m.rowID).Scan(&r.Title, &r.Highlight)
		if err != nil {
			return nil, err
		}
		if err := describe(ctx, db, &r); err != nil {
			return nil, err
		}
		results = append(results, r)
	}
	return results, nil
}

func bestPage(ctx context.Context, db *sql.DB, expression string, m *match) error {
	from, to := rowID(m.kind, m.refID, 1), rowID(m.kind, m.refID, int(maxPage))
	for _, candidate := range []string{expression, strings.ReplaceAll(expression, " AND ", " OR ")} {
		inBody := "{body} : (" + candidate + ")"
		var pages int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM search_fts WHERE search_fts MATCH ? AND rowid BETWEEN ? AND ?`, inBody, from, to).Scan(&pages); err != nil {
			return err
		}
		if pages == 0 {
			continue
		}
		m.pages = pages
		return db.QueryRowContext(ctx, `SELECT rowid,CAST(page AS INTEGER) FROM search_fts WHERE search_fts MATCH ? AND rowid BETWEEN ? AND ? ORDER BY bm25(search_fts) LIMIT 1`, inBody, from, to).Scan(&m.rowID, &m.page)
	}
	return nil
}

func describe(ctx context.Context, db *sql.DB, r *Result) error {
	r.Snippet = strings.NewReplacer(HighlightStart, "", HighlightEnd, "").Replace(r.Highlight)
	if r.Kind == "file" {
		return db.QueryRowContext(ctx, `SELECT name,created_at FROM files WHERE id=?`, r.RefID).Scan(&r.Name, &r.CreatedAt)
	}
	var body string
	err := db.QueryRowContext(ctx, `SELECT body,created_at FROM notes WHERE id=?`, r.RefID).Scan(&body, &r.CreatedAt)
	r.Name = firstLine(body)
	return err
}

func firstLine(body string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	return strings.TrimSpace(line)
}

func recent(ctx context.Context, db *sql.DB, f Filter, limit, offset int) ([]Result, error) {
	noteWhere, noteArgs := f.sourceConditions("n", true)
	fileWhere, fileArgs := f.sourceConditions("f", false)
	args := append(append(noteArgs, fileArgs...), limit, offset)
	rows, err := db.QueryContext(ctx, `SELECT 'note',n.id,n.body,'',n.created_at AS created FROM notes n WHERE `+noteWhere+`
UNION ALL SELECT 'file',f.id,f.name,COALESCE(f.caption,''),f.created_at FROM files f WHERE `+fileWhere+` ORDER BY created DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var results []Result
	for rows.Next() {
		var r Result
		if err := rows.Scan(&r.Kind, &r.RefID, &r.Title, &r.Snippet, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Highlight, r.Name = r.Snippet, firstLine(r.Title)
		results = append(results, r)
	}
	return results, rows.Err()
}
