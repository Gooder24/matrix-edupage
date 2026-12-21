package edupage

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var reOnePerson = regexp.MustCompile(`^(Ucitel|Student|StudentOnly|Rodic|RodicOnly)-?\d+$`)

// Reply audiences of a thread's first message (ReplyAudience).
const (
	AudienceAll    = "all"    // a reply may go to everyone the message went to, or to its author alone
	AudienceAuthor = "author" // its author allowed replies only to themselves
)

// ReplyAudience is whom a reply in the thread of this first message may go to: "" when EduPage has one
// answer (the user wrote it, or it went to them alone), AudienceAuthor or AudienceAll (edupage.org's reply
// box offers the same choice).
func ReplyAudience(it *Item, userID string) string {
	if it.IsMine(userID) {
		return ""
	}
	if it.DataString("repliesToAllDisabled") == "1" {
		return AudienceAuthor
	}
	if truthy(it.Data()["toMultiple"]) || !reOnePerson.MatchString(string(it.User)) {
		return AudienceAll
	}
	return ""
}

// ReplyRecipient is createReply's recipient for a thread with this audience and author: "" is everyone
// the thread went to (the only choice when audience is ""), the author's id that author alone. Without
// the user's explicit toAll a reply never goes to a whole class.
func ReplyRecipient(audience, author string, toAll bool) (string, error) {
	if audience == AudienceAuthor || (audience == AudienceAll && !toAll) {
		if author == "" {
			return "", fmt.Errorf("the thread's author is unknown")
		}
		return author, nil
	}
	return "", nil
}

// Grade is one grade of the grade book.
type Grade struct {
	ID      string  `json:"id"`
	Subject string  `json:"subject"`
	Value   string  `json:"value"`
	Date    int64   `json:"date"` // Unix milliseconds
	Title   string  `json:"title"`
	Weight  float64 `json:"weight"`
	Teacher string  `json:"teacher"`
	Others  any     `json:"others"`
	Max     float64 `json:"max,omitempty"`
	Percent float64 `json:"percent,omitempty"`
	Mark    *string `json:"mark,omitempty"`
	// Scale is the event's own conversion of percent to marks, lowest first: a mark up to its UpTo percent.
	Scale []ScaleStep `json:"scale,omitempty"`
}

// ScaleStep is one step of a points event's scale: up to UpTo percent (inclusive) gives Mark.
type ScaleStep struct {
	UpTo float64 `json:"upTo"`
	Mark string  `json:"mark"`
}

// Subject is one subject of the grade book.
type Subject struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Short   string `json:"short"`
	Teacher string `json:"teacher"`
}

// GradeBook is this half-year's grades as edupage.org's /znamky/ page shows them.
type GradeBook struct {
	Subjects []Subject `json:"subjects"`
	Grades   []Grade   `json:"grades"`
}

var reGradeViewer = regexp.MustCompile(`(?s)\.znamkyStudentViewer\((\{.*?\})\);\s*\}\);`)

func num(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil
	}
	return 0, false
}

func round(f float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(f*p) / p
}

// pyFalsy is Python's falsiness, which the grade book's "others" followed in Weft's first bridge.
func pyFalsy(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case bool:
		return !v
	case float64:
		return v == 0
	case string:
		return v == ""
	}
	return false
}

// pointsScale reads an event's "vyhodnotenie": its "do" (up to %) thresholds, lowest first.
func pointsScale(scale map[string]any) []ScaleStep {
	steps, _ := scale["hodnoty"].([]any)
	var list []ScaleStep
	for _, s := range steps {
		m, _ := s.(map[string]any)
		up, _ := num(m["do"])
		list = append(list, ScaleStep{up, text(m["znamka"])})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].UpTo < list[j].UpTo })
	return list
}

// pointsMark is the mark a points grade converts to by the scale. 1e-9: 11 of 20 points is 55.00000000000001 %
// in floating point, and EduPage's "do 55 %" takes it in (Weft's scaleMark compares the same way).
func pointsMark(percent float64, scale []ScaleStep) string {
	for _, s := range scale {
		if percent <= s.UpTo+1e-9 {
			return s.Mark
		}
	}
	return ""
}

// GradeBook reads the grade book page. A grade whose event details are missing is skipped (edupage-api's
// get_grades stops there instead). Weight: EduPage stores 20 for 1×.
func (c *Client) GradeBook(ctx context.Context) (*GradeBook, error) {
	_, page, err := c.get(ctx, c.Base()+"/znamky/")
	if err != nil {
		return nil, err
	}
	m := reGradeViewer.FindSubmatch(page)
	if m == nil {
		return nil, ErrSessionExpired
	}
	var data map[string]any
	if err = json.Unmarshal(m[1], &data); err != nil {
		return nil, fmt.Errorf("the grade book is not JSON: %w", err)
	}
	obj := func(v any) map[string]any { o, _ := v.(map[string]any); return o }
	all := obj(data["vsetkyUdalosti"])
	events := obj(all["edupage"])
	subjects := obj(data["predmety"])
	teachers := obj(data["ucitelia"])
	book := &GradeBook{Subjects: []Subject{}, Grades: []Grade{}}
	list, _ := data["vsetkyZnamky"].([]any)
	for _, raw := range list {
		g := obj(raw)
		details := obj(events[text(g["udalostid"])])
		value, _, _ := strings.Cut(text(g["data"]), " (")
		value = strings.TrimSpace(value)
		if details == nil || value == "" {
			continue
		}
		when, err := time.ParseInLocation(time.DateTime, text(g["datum"]), Location)
		if err != nil {
			continue
		}
		subject := text(details["PredmetID"])
		if subject == "" {
			subject = text(g["predmetid"])
		}
		tid := text(g["ucitelid"])
		if tid == "" {
			tid = text(details["UcitelID"])
		}
		teacher := obj(teachers[tid])
		id := text(g["znamkaid"])
		if id == "" {
			id = text(g["udalostid"])
		}
		weight := 20.0
		if w, ok := num(details["p_vaha"]); ok && w != 0 {
			weight = w
		}
		others := details["priemer"]
		if pyFalsy(others) {
			others = ""
		}
		entry := Grade{
			ID: id, Subject: subject, Value: value, Date: when.UnixMilli(), Title: text(details["p_meno"]),
			Weight: round(weight/20, 2), Teacher: strings.TrimSpace(text(teacher["firstname"]) + " " + text(teacher["lastname"])),
			Others: others,
		}
		if top, ok := num(details["p_vaha_body"]); ok && top != 0 {
			if v, err := strconv.ParseFloat(value, 64); err == nil && v >= 0 {
				percent := v / top * 100
				scale := pointsScale(obj(obj(details["moredata"])["vyhodnotenie"]))
				mark := pointsMark(percent, scale)
				entry.Max, entry.Percent, entry.Mark, entry.Scale = top, round(percent, 1), &mark, scale
			}
		}
		book.Grades = append(book.Grades, entry)
	}
	sort.SliceStable(book.Grades, func(i, j int) bool { return book.Grades[i].Date > book.Grades[j].Date })
	teacherOf := map[string]string{}
	for i := len(book.Grades) - 1; i >= 0; i-- {
		if _, ok := teacherOf[book.Grades[i].Subject]; !ok {
			teacherOf[book.Grades[i].Subject] = book.Grades[i].Teacher
		}
	}
	ids := make([]string, 0, len(subjects))
	for id := range subjects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := obj(subjects[id])
		if s == nil {
			continue
		}
		book.Subjects = append(book.Subjects, Subject{ID: id, Name: strings.TrimSpace(text(s["p_meno"])), Short: text(s["p_skratka"]), Teacher: teacherOf[id]})
	}
	return book, nil
}

// TT calls edupage.org's timetable viewer API (read-only) and returns its answer's "r".
func (c *Client) TT(ctx context.Context, fn string, args ...any) (map[string]any, error) {
	module := map[string]string{"getTTViewerData": "ttviewer", "regularttGetData": "regulartt", "curentttGetData": "currenttt"}[fn]
	if module == "" {
		return nil, fmt.Errorf("unknown timetable call %s", fn)
	}
	body, _ := json.Marshal(map[string]any{"__args": append([]any{nil}, args...), "__gsh": c.GsecHash})
	_, data, err := c.do(ctx, "POST", c.Base()+"/timetable/server/"+module+".js?__func="+fn, "application/json", strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	var answer struct {
		R map[string]any `json:"r"`
	}
	if err = json.Unmarshal(data, &answer); err != nil {
		return nil, ErrSessionExpired
	}
	if answer.R == nil {
		answer.R = map[string]any{}
	}
	return answer.R, nil
}

func (c *Client) year() any {
	dp, _ := c.Data["dp"].(map[string]any)
	return dp["year"]
}

// SchoolYearStart is 1 September of the school year that day is in.
func SchoolYearStart(day time.Time) time.Time {
	year := day.Year()
	if day.Month() < time.September {
		year--
	}
	return time.Date(year, time.September, 1, 0, 0, 0, 0, Location)
}

// TeacherColors is each teacher's colour, by EduPage id number (Ucitel12 → "12"), as edupage.org's timetable
// paints their lessons: the teacher's own stored colour, else the colour of the subject of their lesson
// nearest to now.
func (c *Client) TeacherColors(ctx context.Context, teachers []string) (map[string]string, error) {
	year := c.year()
	viewer, err := c.TT(ctx, "getTTViewerData", year)
	if err != nil {
		return nil, err
	}
	regular, _ := viewer["regular"].(map[string]any)
	data, err := c.TT(ctx, "regularttGetData", text(regular["default_num"]))
	if err != nil {
		return nil, err
	}
	acc, _ := data["dbiAccessorRes"].(map[string]any)
	tables, _ := acc["tables"].([]any)
	rows := map[string][]any{}
	for _, t := range tables {
		m, _ := t.(map[string]any)
		r, _ := m["data_rows"].([]any)
		rows[text(m["id"])] = r
	}
	colors := func(table string) map[string]string {
		out := map[string]string{}
		for _, r := range rows[table] {
			m, _ := r.(map[string]any)
			if col := text(m["color"]); col != "" {
				out[text(m["id"])] = col
			}
		}
		return out
	}
	stored, subjectColor := colors("teachers"), colors("subjects")
	now := time.Now().In(Location)
	out := map[string]string{}
	for _, t := range teachers {
		color := stored[t]
		if color == "" {
			color = stored["-"+t]
		}
		if color == "" {
			lessons, err := c.TT(ctx, "curentttGetData", map[string]any{
				"year": year, "datefrom": now.AddDate(0, 0, -14).Format(time.DateOnly), "dateto": now.AddDate(0, 0, 14).Format(time.DateOnly),
				"table": "teachers", "id": t, "showColors": true, "log_module": "CurrentTTView",
			})
			if err != nil {
				return nil, err
			}
			items, _ := lessons["ttitems"].([]any)
			best := math.Inf(1)
			for _, raw := range items {
				l, _ := raw.(map[string]any)
				found := subjectColor[text(l["subjectid"])]
				when, err := time.ParseInLocation("2006-01-02 15:04", text(l["date"])+" "+text(l["starttime"]), Location)
				if found == "" || err != nil || text(l["type"]) != "card" {
					continue
				}
				if d := math.Abs(when.Sub(now).Seconds()); d < best {
					best, color = d, found
				}
			}
		}
		if color != "" {
			out[t] = color
		}
	}
	return out, nil
}

// Lesson is one lesson of the signed-in pupil's own timetable: its subject id and groups.
type Lesson struct {
	Subject string   `json:"subject"`
	Groups  []string `json:"groups"`
}

// MyLessons is the signed-in pupil's own timetable this school year and four weeks ahead, as edupage.org's
// timetable shows it to them (their groups only).
func (c *Client) MyLessons(ctx context.Context, today time.Time) ([]Lesson, error) {
	m := regexp.MustCompile(`(\d+)$`).FindStringSubmatch(c.UserID())
	if m == nil {
		return nil, nil
	}
	r, err := c.TT(ctx, "curentttGetData", map[string]any{
		"year": c.year(), "datefrom": SchoolYearStart(today).Format(time.DateOnly), "dateto": today.AddDate(0, 0, 28).Format(time.DateOnly),
		"table": "students", "id": m[1], "showColors": true, "showIgroupsInClasses": true, "showOrig": true, "log_module": "CurrentTTView",
	})
	if err != nil {
		return nil, err
	}
	items, _ := r["ttitems"].([]any)
	out := []Lesson{}
	for _, raw := range items {
		l, _ := raw.(map[string]any)
		if text(l["type"]) != "card" || text(l["subjectid"]) == "" {
			continue
		}
		lesson := Lesson{Subject: text(l["subjectid"]), Groups: []string{}}
		groups, _ := l["groupnames"].([]any)
		for _, g := range groups {
			if s := strings.TrimSpace(text(g)); s != "" {
				lesson.Groups = append(lesson.Groups, s)
			}
		}
		out = append(out, lesson)
	}
	return out, nil
}
