package search

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"strings"
)

func fuzzy(ctx context.Context, db *sql.DB, terms []string, f Filter) ([]Result, error) {
	var words []string
	for _, term := range terms {
		words = append(words, splitWords(term)...)
	}
	expression := trigrams(words)
	if expression == "" {
		return nil, nil
	}
	matches, err := findMatches(ctx, db, "search_tri", expression, f, fuzzyLimit)
	if err != nil {
		return nil, err
	}
	type scored struct {
		result Result
		score  float64
	}
	best := map[string]int{}
	var found []scored
	for _, m := range matches {
		var title, tags, body string
		if err := db.QueryRowContext(ctx, `SELECT title,tags,body FROM search_tri WHERE rowid=?`, m.rowID).Scan(&title, &tags, &body); err != nil {
			return nil, err
		}
		score, highlight := fuzzyScore(words, title+" "+tags, body)
		if score < fuzzyNeeded {
			continue
		}
		r := Result{Kind: m.kind, RefID: m.refID, Page: m.page, Title: title, Highlight: highlight}
		if m.page > 0 {
			r.Pages = 1
		}
		key := m.kind + ":" + strconv.FormatInt(m.refID, 10)
		if at, seen := best[key]; seen {
			r.Pages += found[at].result.Pages
			if score > found[at].score || found[at].result.Page == 0 {
				found[at] = scored{r, max(score, found[at].score)}
			} else {
				found[at].result.Pages = r.Pages
			}
			continue
		}
		best[key] = len(found)
		found = append(found, scored{r, score})
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].score > found[j].score })
	var results []Result
	for _, item := range found {
		if err := describe(ctx, db, &item.result); err != nil {
			return nil, err
		}
		results = append(results, item.result)
	}
	return results, nil
}

func splitWords(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return !isWordRune(r) })
}

func trigrams(words []string) string {
	seen := map[string]bool{}
	var grams []string
	for _, word := range words {
		runes := []rune(word)
		for i := 0; i+3 <= len(runes); i++ {
			gram := string(runes[i : i+3])
			if !seen[gram] {
				seen[gram] = true
				grams = append(grams, quote(gram))
			}
		}
	}
	return strings.Join(grams, " OR ")
}

func fuzzyScore(terms []string, heading, body string) (float64, string) {
	headingWords, bodyWords := splitWords(heading), splitWords(body)
	total, bestBody, bestAt := 0.0, 0.0, -1
	for _, term := range terms {
		best := 0.0
		for _, word := range headingWords {
			best = max(best, similarity(term, word))
		}
		best = min(best*1.1, 1.1)
		for i, word := range bodyWords {
			value := similarity(term, word)
			if value > bestBody {
				bestBody, bestAt = value, i
			}
			best = max(best, value)
		}
		if best >= fuzzyWord {
			total += best
		}
	}
	highlight := ""
	if len(bodyWords) > 0 {
		from := max(bestAt-10, 0)
		window := append([]string{}, bodyWords[from:min(from+22, len(bodyWords))]...)
		if bestBody >= fuzzyWord {
			window[bestAt-from] = HighlightStart + window[bestAt-from] + HighlightEnd
		}
		highlight = strings.Join(window, " ")
	}
	return total / float64(len(terms)), highlight
}

func similarity(a, b string) float64 {
	if a == b {
		return 1
	}
	left, right := []rune(a), []rune(b)
	longest, shortest := max(len(left), len(right)), min(len(left), len(right))
	if len(left) >= 4 && strings.Contains(b, a) {
		return 0.9
	}
	if shortest < 3 || float64(shortest)/float64(longest) < fuzzyWord {
		return 0
	}
	previous := make([]int, len(right)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := range left {
		diagonal := previous[0]
		previous[0] = i + 1
		for j := range right {
			cost := diagonal
			if left[i] != right[j] {
				cost++
			}
			diagonal = previous[j+1]
			previous[j+1] = min(cost, previous[j]+1, diagonal+1)
		}
	}
	return 1 - float64(previous[len(right)])/float64(longest)
}
