package tracker

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"secondbrain/internal/telegram"
)

var amountPattern = regexp.MustCompile(`(?i)^(₹|rs\.?|inr)?\s*(\d[\d,]*)(?:\.(\d{1,2}))?(?:\s*(k|thousand|lakhs?|lacs?|crores?|cr)\b)?\s*(₹|/-|rs\.?|rupees|inr)?(?:\s+(.*))?$`)
var spendWord = regexp.MustCompile(`(?i)^(?:i\s+)?(spent|paid)\s+`)
var currencyStart = regexp.MustCompile(`(?i)^(?:₹|(?:rs\.?|inr)\s*\d)`)
var connector = regexp.MustCompile(`(?i)^(?:on|for|at|to)\s+`)
var timeUnit = regexp.MustCompile(`(?i)^(?:seconds?|secs?|minutes?|mins?|hours?|hrs?|days?|weeks?|months?|years?|nights?|times?)\b`)
var notSimpleSpend = regexp.MustCompile(`(?i)\b(?:remind|reminder|yesterday|tomorrow|tonight|last|ago|by|pending|owes?|owed|refund(?:ed)?|dollars?|usd|euros?|eur|pounds?|gbp|then|and\s+(?:also\s+)?(?:add|note|set|buy|call|\D*\d+))\b|\d{4}-\d{2}-\d{2}`)
var wordPattern = regexp.MustCompile(`[a-z]+`)

const maxPaise = int64(1_000_000_000_000)

var categoryWords = map[string]string{
	"food":          "lunch dinner breakfast food snack snacks tea chai coffee restaurant pizza swiggy zomato meal biryani cafe",
	"transport":     "auto cab taxi uber ola rapido bus train metro petrol fuel diesel parking toll",
	"groceries":     "grocery groceries milk vegetables veggies fruit fruits eggs bread kirana blinkit zepto bigbasket",
	"bills":         "bill bills electricity water gas recharge internet wifi broadband phone mobile subscription insurance emi",
	"shopping":      "shoes clothes shirt amazon flipkart myntra shopping jeans dress gadget",
	"health":        "medicine medicines doctor hospital pharmacy gym medical health dentist",
	"entertainment": "movie movies netflix game games concert spotify party entertainment",
	"travel":        "flight hotel trip travel visa airbnb",
	"rent":          "rent deposit maintenance",
}

func Categorize(note string) string {
	for _, word := range wordPattern.FindAllString(strings.ToLower(note), -1) {
		for category, words := range categoryWords {
			if word == category || strings.Contains(" "+words+" ", " "+word+" ") {
				return category
			}
		}
	}
	return "other"
}

func splitAmount(text string) (paise int64, note string, marked, ok bool) {
	m := amountPattern.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, "", false, false
	}
	whole, err := strconv.ParseInt(strings.ReplaceAll(m[2], ",", ""), 10, 64)
	if err != nil || whole > maxPaise/100 {
		return 0, "", false, false
	}
	fraction, _ := strconv.ParseInt((m[3] + "00")[:2], 10, 64)
	paise = whole*100 + fraction
	if m[4] != "" {
		paise *= multiplier(m[4])
	}
	if paise <= 0 || paise > maxPaise {
		return 0, "", false, false
	}
	return paise, strings.TrimSpace(m[6]), m[1] != "" || m[4] != "" || m[5] != "", true
}

func multiplier(word string) int64 {
	word = strings.ToLower(word)
	switch {
	case strings.HasPrefix(word, "l"):
		return 100_000
	case strings.HasPrefix(word, "c"):
		return 10_000_000
	}
	return 1000
}

func ParseAmount(text string) (amountPaise int64, category, note string, ok bool) {
	paise, rest, _, ok := splitAmount(text)
	if !ok {
		return 0, "", "", false
	}
	note = strings.TrimSpace(connector.ReplaceAllString(rest, ""))
	return paise, Categorize(note), note, true
}

func ParseSpent(text string) (amountPaise int64, category, note string, ok bool) {
	text = strings.TrimSpace(text)
	if notSimpleSpend.MatchString(text) {
		return 0, "", "", false
	}
	word := spendWord.FindStringSubmatch(text)
	if word == nil {
		if !currencyStart.MatchString(text) {
			return 0, "", "", false
		}
		return ParseAmount(text)
	}
	text = text[len(word[0]):]
	_, rest, marked, ok := splitAmount(text)
	if !ok || timeUnit.MatchString(rest) {
		return 0, "", "", false
	}
	if !strings.HasPrefix(strings.ToLower(word[1]), "sp") && !marked && rest != "" && !connector.MatchString(rest) {
		return 0, "", "", false
	}
	return ParseAmount(text)
}

func FormatRupees(paise int64) string {
	digits := strconv.FormatInt(paise/100, 10)
	if len(digits) > 3 {
		head, tail := digits[:len(digits)-3], digits[len(digits)-3:]
		for len(head) > 2 {
			tail = head[len(head)-2:] + "," + tail
			head = head[:len(head)-2]
		}
		digits = head + "," + tail
	}
	if paise%100 != 0 {
		return fmt.Sprintf("₹%s.%02d", digits, paise%100)
	}
	return "₹" + digits
}

func (s *Service) AddExpense(ctx context.Context, amountPaise int64, category, note string, origin int64) (int64, error) {
	if amountPaise <= 0 || amountPaise > maxPaise {
		return 0, fmt.Errorf("amount is out of range")
	}
	category = strings.ToLower(strings.TrimSpace(category))
	if _, known := categoryWords[category]; !known && category != "other" {
		category = Categorize(category + " " + note)
	}
	now := s.now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO expenses(created_at,spent_on,amount_paise,category,note,origin_inbox_id) VALUES(?,?,?,?,?,NULLIF(?,0))`,
		now.UTC().Format(time.RFC3339), now.In(s.loc).Format(dayFormat), amountPaise, category, strings.TrimSpace(note), origin)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Service) DeleteExpense(ctx context.Context, id int64) error {
	return s.changeOne(ctx, `DELETE FROM expenses WHERE id=?`, id)
}

func (s *Service) changeOne(ctx context.Context, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Service) periodRange(period string) (from, to, title string, err error) {
	today := s.today()
	start, end := today, today.AddDate(0, 0, 1)
	switch period = strings.ToLower(strings.TrimSpace(period)); period {
	case "today":
		title = "Today"
	case "week":
		start = today.AddDate(0, 0, -(int(today.Weekday())+6)%7)
		end, title = start.AddDate(0, 0, 7), "This week"
	case "", "month":
		start = today.AddDate(0, 0, 1-today.Day())
		end, title = start.AddDate(0, 1, 0), start.Format("January 2006")
	case "year":
		start = time.Date(today.Year(), 1, 1, 0, 0, 0, 0, s.loc)
		end, title = start.AddDate(1, 0, 0), start.Format("2006")
	default:
		if start, err = time.ParseInLocation("2006-01", period, s.loc); err != nil {
			return "", "", "", fmt.Errorf("use today, week, month, year or YYYY-MM")
		}
		end, title = start.AddDate(0, 1, 0), start.Format("January 2006")
	}
	return start.Format(dayFormat), end.Format(dayFormat), title, nil
}

func (s *Service) ExpenseSummary(ctx context.Context, period string) (string, error) {
	from, to, title, err := s.periodRange(period)
	if err != nil {
		return "", err
	}
	type total struct {
		category string
		paise    int64
	}
	var totals []total
	var sum int64
	count := 0
	rows, err := s.db.QueryContext(ctx, `SELECT category,sum(amount_paise),count(*) FROM expenses WHERE spent_on>=? AND spent_on<? GROUP BY category ORDER BY 2 DESC LIMIT 12`, from, to)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var item total
		var n int
		if err := rows.Scan(&item.category, &item.paise, &n); err != nil {
			return "", err
		}
		totals = append(totals, item)
		sum += item.paise
		count += n
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	rows.Close()
	var b strings.Builder
	fmt.Fprintf(&b, "💸 <b>Expenses · %s</b>\n", title)
	if count == 0 {
		b.WriteString("\nNothing logged yet. Try <i>spent 250 on lunch</i>.")
		return b.String(), nil
	}
	fmt.Fprintf(&b, "Total <b>%s</b> · %d logged\n\n", FormatRupees(sum), count)
	for _, item := range totals {
		filled := max(int(item.paise*8/sum), 1)
		fmt.Fprintf(&b, "<code>%s%s</code> %s <b>%s</b>\n", strings.Repeat("▓", filled), strings.Repeat("░", 8-filled), telegram.EscapeHTML(clip(item.category, 20)), FormatRupees(item.paise))
	}
	latest, err := s.db.QueryContext(ctx, `SELECT spent_on,amount_paise,category,note FROM expenses WHERE spent_on>=? AND spent_on<? ORDER BY spent_on DESC,id DESC LIMIT 5`, from, to)
	if err != nil {
		return "", err
	}
	defer latest.Close()
	b.WriteString("\n<b>Latest</b>\n")
	for latest.Next() {
		var day, category, note string
		var paise int64
		if err := latest.Scan(&day, &paise, &category, &note); err != nil {
			return "", err
		}
		if note == "" {
			note = category
		}
		date, _ := time.Parse(dayFormat, day)
		fmt.Fprintf(&b, "• %s — %s <i>%s</i>\n", FormatRupees(paise), telegram.EscapeHTML(clip(note, 60)), date.Format("2 Jan"))
	}
	return b.String(), latest.Err()
}

func ExpenseKeyboard(period string) telegram.InlineKeyboardMarkup {
	if period == "" {
		period = "month"
	}
	return telegram.InlineKeyboardMarkup{InlineKeyboard: [][]telegram.InlineKeyboardButton{
		{{Text: "Today", CallbackData: "exp:sum:today"}, {Text: "Week", CallbackData: "exp:sum:week"}, {Text: "Month", CallbackData: "exp:sum:month"}},
		{{Text: "📤 Export CSV", CallbackData: "exp:csv:" + clip(period, 20)}},
		menuRow(),
	}}
}

func csvSafe(text string) string {
	if strings.ContainsAny(text[:min(1, len(text))], "=+-@\t\r\n") || strings.ContainsAny(strings.TrimSpace(text)[:min(1, len(strings.TrimSpace(text)))], "=+-@") {
		return "'" + text
	}
	return text
}

func (s *Service) ExportCSV(ctx context.Context, path, period string) error {
	from, to, _, err := s.periodRange(period)
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT spent_on,amount_paise,category,note FROM expenses WHERE spent_on>=? AND spent_on<? ORDER BY spent_on,id`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	_ = writer.Write([]string{"date", "amount", "category", "note"})
	for rows.Next() {
		var day, category, note string
		var paise int64
		if err := rows.Scan(&day, &paise, &category, &note); err != nil {
			return err
		}
		_ = writer.Write([]string{day, fmt.Sprintf("%d.%02d", paise/100, paise%100), csvSafe(category), csvSafe(note)})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return err
	}
	return file.Close()
}
