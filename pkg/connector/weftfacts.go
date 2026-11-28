package connector

// Weft's school facts and its calendar "Testy", ported from Weft's Python bridge (server/edupage/bridge.py):
// which subjects and notices are the user's, and the upcoming tests as calendar events. Pure functions over
// the kept timeline items, so they are tested without EduPage.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

// str reads an id or a name the way EduPage's data gives it: a string or a number.
func str(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		return v.String()
	case bool:
		if v {
			return "True"
		}
		return "False"
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }

// wordAt reports whether needle occurs in hay starting after a non-word character (or at the start) and,
// with whole, ending before one.
func wordAt(hay, needle string, whole bool) bool {
	if needle == "" {
		return false
	}
	for i := 0; ; {
		j := strings.Index(hay[i:], needle)
		if j < 0 {
			return false
		}
		at := i + j
		before := []rune(hay[:at])
		after := []rune(hay[at+len(needle):])
		if (len(before) == 0 || !isWord(before[len(before)-1])) && (!whole || len(after) == 0 || !isWord(after[0])) {
			return true
		}
		i = at + len(needle)
	}
}

// named: the title names this surname, written as a name or in capitals, with or without diacritics.
func named(title, surname string) bool {
	name := edupage.Fold(surname)
	t := edupage.Fold(title)
	return name != "" && (wordAt(t, name, true) || wordAt(t, strings.ToUpper(name), true))
}

type schoolPeople struct {
	Me         string
	Surname    string
	Classmates []string
	Subjects   map[string][2]string // id → name, short
	Groups     []string
}

// forOthers: a test that names pupils (a retake) without naming the user.
func forOthers(title string, p *schoolPeople) bool {
	if named(title, p.Surname) {
		return false
	}
	for _, n := range p.Classmates {
		if named(title, n) {
			return true
		}
	}
	return false
}

func dbiTable(data map[string]any, name string) map[string]map[string]any {
	dbi, _ := data["dbi"].(map[string]any)
	raw, _ := dbi[name].(map[string]any)
	out := map[string]map[string]any{}
	for k, v := range raw {
		if row, ok := v.(map[string]any); ok {
			out[k] = row
		}
	}
	return out
}

var reTrailingDigits = regexp.MustCompile(`(\d+)$`)

// peopleOf is who the user is in the school's data, their classmates' surnames and the subjects.
func peopleOf(data map[string]any, userID string) *schoolPeople {
	students := dbiTable(data, "students")
	me := ""
	if m := reTrailingDigits.FindStringSubmatch(userID); m != nil {
		me = m[1]
	}
	mine := students[me]
	set := map[string]bool{}
	for id, s := range students {
		if id != me && (str(mine["classid"]) == "" || str(s["classid"]) == str(mine["classid"])) {
			if n := strings.TrimSpace(str(s["lastname"])); n != "" {
				set[n] = true
			}
		}
	}
	p := &schoolPeople{Me: me, Surname: str(mine["lastname"]), Subjects: map[string][2]string{}}
	for n := range set {
		p.Classmates = append(p.Classmates, n)
	}
	sort.Strings(p.Classmates)
	for id, s := range dbiTable(data, "subjects") {
		p.Subjects[id] = [2]string{str(s["name"]), str(s["short"])}
	}
	return p
}

var examKinds = map[string]string{"exam": "Písomka", "sexam": "Krátka písomka", "oexam": "Ústne skúšanie", "pexam": "Projekt"}

var testWords = []string{"test", "písomk", "písomn", "previerk", "skúšan", "skúšk"}

func testWord(title string) bool {
	lower := strings.ToLower(title)
	for _, w := range testWords {
		if wordAt(lower, w, false) {
			return true
		}
	}
	return false
}

type testEntry struct {
	Title, Subject, SubjectID, Period, Notes string
	Date                                     time.Time
}

var (
	reChanged = regexp.MustCompile(`^Zmenené:\s*`)
	reSpaces  = regexp.MustCompile(`\s+`)
)

// testOf is the calendar entry for a test item, or nil when it is not a test or not the user's.
func testOf(it *edupage.Item, p *schoolPeople) *testEntry {
	data := it.Data()
	var title, subjectID string
	switch {
	case it.Type == "homework":
		title = strings.TrimSpace(str(data["nazov"]))
		title, _, _ = strings.Cut(title, "\n")
		title = strings.TrimSpace(reChanged.ReplaceAllString(title, ""))
		if !testWord(title) || forOthers(title, p) {
			return nil
		}
		subjectID = str(data["predmetid"])
	case it.Type == "event" && examKinds[str(data["typ"])] != "":
		title = strings.TrimSpace(reSpaces.ReplaceAllString(str(data["name"]), " "))
		if !testWord(title) {
			title = examKinds[str(data["typ"])] + " – " + title
		}
		if othersReason(it, p, nil) != "" {
			return nil
		}
		subjectID = str(data["subjectid"])
	default:
		return nil
	}
	day, err := time.ParseInLocation(time.DateOnly, str(data["date"]), edupage.Location)
	if err != nil {
		return nil
	}
	pair, ok := p.Subjects[subjectID]
	if !ok {
		if _, after, found := strings.Cut(string(it.UserName), " · "); found {
			pair = [2]string{after, ""}
		}
	}
	name, short := pair[0], pair[1]
	teacher := strings.TrimSpace(string(it.OwnerName))
	var who []string
	if short != "" {
		who = append(who, short)
	}
	if f := strings.Fields(teacher); len(f) > 0 {
		who = append(who, f[len(f)-1])
	}
	if len(who) > 0 {
		title += " (" + strings.Join(who, ", ") + ")"
	}
	notes := []string{"Z EduPage"}
	for _, x := range []string{name, teacher} {
		if x != "" {
			notes = append(notes, x)
		}
	}
	return &testEntry{Title: title, Date: day, Subject: name, SubjectID: subjectID, Period: str(data["period"]), Notes: strings.Join(notes, " · ")}
}

var reNumberKey = regexp.MustCompile(`^-?\d+$`)

// itemSubject is the EduPage subject id an item is about, as EduPage records it; "" when it names none.
func itemSubject(it *edupage.Item) string {
	data := it.Data()
	if it.Type == "znamka" {
		var ids []string
		for k := range data {
			if reNumberKey.MatchString(k) {
				ids = append(ids, k)
			}
		}
		if len(ids) == 1 {
			return ids[0]
		}
		return ""
	}
	if s := str(data["subjectid"]); s != "" && s != "0" {
		return s
	}
	if s := str(data["predmetid"]); s != "0" {
		return s
	}
	return ""
}

var reGroupWord = regexp.MustCompile(`[a-z]+|\d+`)

// groupKey is a group's name the way the timetable ("seminargroup:3") and events ("Seminár 3") match: "seminar 3".
func groupKey(name string) string {
	s := strings.ReplaceAll(strings.ToLower(edupage.Fold(name)), "group", " ")
	return strings.Join(reGroupWord.FindAllString(s, -1), " ")
}

func groupFamily(key string) string {
	var out []string
	for _, w := range strings.Fields(key) {
		if strings.Trim(w, "0123456789") != "" {
			out = append(out, w)
		}
	}
	return strings.Join(out, " ")
}

// othersReason is why an item is meant for other pupils by EduPage's own data, or "" when it is (also) the
// user's: pupils listed by id without them (negative ids are groups, which may hold them), a group of a kind
// they are in but not theirs, or a retake that names classmates and not them. groups nil means p.Groups.
func othersReason(it *edupage.Item, p *schoolPeople, groups []string) string {
	if groups == nil {
		groups = p.Groups
	}
	data := it.Data()
	if list, ok := data["studentids"].([]any); ok && len(list) > 0 && p.Me != "" {
		chosen, group := map[string]bool{}, false
		for _, s := range list {
			chosen[str(s)] = true
			group = group || strings.HasPrefix(str(s), "-")
		}
		if !chosen[p.Me] && !group {
			return "iným žiakom"
		}
	}
	if list, ok := data["groupnames"].([]any); ok {
		named := map[string]bool{}
		for _, g := range list {
			if strings.TrimSpace(str(g)) != "" {
				named[groupKey(str(g))] = true
			}
		}
		mine, families := map[string]bool{}, map[string]bool{}
		for _, g := range groups {
			mine[groupKey(g)] = true
			families[groupFamily(groupKey(g))] = true
		}
		overlap, sameKind := false, false
		for n := range named {
			overlap = overlap || mine[n]
			sameKind = sameKind || families[groupFamily(n)]
		}
		if len(named) > 0 && !overlap && sameKind {
			return "inej skupine"
		}
	}
	title := str(data["nazov"])
	if title == "" {
		title = str(data["name"])
	}
	if (it.Type == "homework" || it.Type == "event") && len(p.Classmates) > 0 && forOthers(title, p) {
		return "iným žiakom"
	}
	return ""
}

var reChangePrefix = regexp.MustCompile(`(?i)^\s*(suplovanie|zmena|odpadlo|zrušené|zrusene)\s*:\s*`)

// subjectKey is a subject's name the way the timetable and the grade book match: no accents, case or prefix.
func subjectKey(name string) string {
	return strings.Join(strings.Fields(strings.ToLower(reChangePrefix.ReplaceAllString(edupage.Fold(name), ""))), " ")
}

// calendarDoc is the part of Weft's calendar document these read.
type calendarDoc struct {
	Calendars []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Events []struct {
			Title       string `json:"title"`
			Start       string `json:"start"`
			End         string `json:"end"`
			Description string `json:"description"`
			AllDay      bool   `json:"allDay"`
		} `json:"events"`
	} `json:"calendars"`
}

const (
	testsCalendar     = "Testy"
	timetableCalendar = "lifeos-edupage"
)

// calendarSubjects: subject names (subjectKey) in the EduPage timetable calendar Weft shows.
func calendarSubjects(doc *calendarDoc) map[string]bool {
	out := map[string]bool{}
	for _, c := range doc.Calendars {
		if c.ID != timetableCalendar {
			continue
		}
		for _, e := range c.Events {
			if k := subjectKey(e.Title); !e.AllDay && k != "" {
				out[k] = true
			}
		}
	}
	return out
}

func noticeType(kind string) bool { return kind == "pipnutie" || kind == "strava_vydaj" }

type factSubject struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Short  string   `json:"short"`
	Mine   bool     `json:"mine"`
	Why    []string `json:"why"`
	Grades int      `json:"grades"`
}

type factItem struct {
	Subject string `json:"subject,omitempty"`
	Others  string `json:"others,omitempty"`
}

// schoolFacts is sk.karchi.edupage.facts: which subjects are the user's and why, and for each notice its
// subject and whether it is for others. lessons nil: the own timetable could not be read.
type schoolFacts struct {
	Subjects  []factSubject       `json:"subjects"`
	Groups    []string            `json:"groups"`
	Items     map[string]factItem `json:"items"`
	Timetable bool                `json:"timetable"`
}

func factsOf(book *edupage.GradeBook, p *schoolPeople, lessons []edupage.Lesson, calendar, learned map[string]bool, items []edupage.Item) *schoolFacts {
	names, shorts := map[string]string{}, map[string]string{}
	for id, s := range p.Subjects {
		names[id], shorts[id] = s[0], s[1]
	}
	graded := map[string]int{}
	booked := map[string]bool{}
	if book != nil {
		for _, s := range book.Subjects {
			if _, ok := names[s.ID]; !ok {
				names[s.ID] = s.Name
			}
			if _, ok := shorts[s.ID]; !ok {
				shorts[s.ID] = s.Short
			}
			booked[s.ID] = true
		}
		for _, g := range book.Grades {
			graded[g.Subject]++
		}
	}
	inTimetable := map[string]bool{}
	for s := range learned {
		inTimetable[s] = true
	}
	groupSet := map[string]bool{}
	for _, l := range lessons {
		inTimetable[l.Subject] = true
		for _, g := range l.Groups {
			groupSet[g] = true
		}
	}
	timetableNames := map[string]bool{}
	for s := range calendar {
		timetableNames[s] = true
	}
	for id := range inTimetable {
		timetableNames[subjectKey(names[id])] = true
	}
	groups := []string{}
	for g := range groupSet {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	about := map[string]factItem{}
	namedMe, groupPlan := map[string]bool{}, map[string]bool{}
	for i := range items {
		it := &items[i]
		subject := itemSubject(it)
		if pupils, ok := it.Data()["studentids"].([]any); ok && subject != "" && p.Me != "" {
			for _, x := range pupils {
				if str(x) == p.Me {
					namedMe[subject] = true
				}
			}
		}
		if subject != "" && strings.HasPrefix(string(it.User), "CustPlan") {
			groupPlan[subject] = true
		}
		if !reNumeric.MatchString(string(it.ID)) || !(schoolNotice(it) || noticeType(string(it.Type))) {
			continue
		}
		fact := factItem{Subject: subject, Others: othersReason(it, p, groups)}
		if fact.Subject != "" || fact.Others != "" {
			about[string(it.ID)] = fact
		}
	}
	shown := map[string]bool{}
	for s := range graded {
		shown[s] = true
	}
	for s := range booked {
		shown[s] = true
	}
	for _, f := range about {
		if f.Subject != "" {
			shown[f.Subject] = true
		}
	}
	nameOf := func(id string) string {
		if n, ok := names[id]; ok {
			return n
		}
		return id
	}
	ids := make([]string, 0, len(shown))
	for s := range shown {
		ids = append(ids, s)
	}
	sort.SliceStable(ids, func(i, j int) bool {
		a, b := strings.ToLower(edupage.Fold(nameOf(ids[i]))), strings.ToLower(edupage.Fold(nameOf(ids[j])))
		if a != b {
			return a < b
		}
		return ids[i] < ids[j]
	})
	out := &schoolFacts{Subjects: []factSubject{}, Groups: groups, Items: about, Timetable: lessons != nil}
	for _, id := range ids {
		why := []string{}
		if inTimetable[id] || (names[id] != "" && timetableNames[subjectKey(names[id])]) {
			why = append(why, "rozvrh")
		}
		if graded[id] > 0 {
			why = append(why, "známky")
		}
		if namedMe[id] {
			why = append(why, "zoznam žiakov")
		}
		if groupPlan[id] {
			why = append(why, "skupina predmetu")
		}
		out.Subjects = append(out.Subjects, factSubject{ID: id, Name: nameOf(id), Short: shorts[id], Mine: len(why) > 0, Why: why, Grades: graded[id]})
	}
	return out
}

// mineSubjects: subject ids that are the user's, the facts with their own word (sk.karchi.edupage.rules
// "subjects") over them; nil before the first facts.
func mineSubjects(facts *schoolFacts, rules map[string]any) map[string]bool {
	if facts == nil {
		return nil
	}
	said, _ := rules["subjects"].(map[string]any)
	out := map[string]bool{}
	for _, s := range facts.Subjects {
		v, ok := said[s.ID]
		if !ok {
			v = s.Mine
		}
		if b, isBool := v.(bool); isBool && b {
			out[s.ID] = true
		}
	}
	return out
}

var (
	reLessonChange = regexp.MustCompile(`^(Suplovanie|Zmena):\s*`)
	reLessonHours  = regexp.MustCompile(`Hodin[ay]: (\d+)\.(?:–(\d+)\.)?`)
)

func parseISO(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }

// lessonSlot is the start and end of the subject's lesson that day in the timetable calendar: the one at the
// test's period when there is one, else the first.
func lessonSlot(doc *calendarDoc, day time.Time, subject, period string) (start, end string, ok bool) {
	want := strings.ToLower(strings.TrimSpace(edupage.Fold(subject)))
	if want == "" {
		return "", "", false
	}
	type lesson struct {
		far        bool
		at         time.Time
		start, end string
	}
	var found []lesson
	for _, c := range doc.Calendars {
		if c.ID != timetableCalendar {
			continue
		}
		for _, e := range c.Events {
			if e.AllDay {
				continue // the timetable calendar also carries EduPage's own events as whole days
			}
			at, err := parseISO(e.Start)
			if err != nil {
				continue
			}
			// A substituted or moved lesson still is that subject's lesson; a cancelled one ("Odpadlo:") is not.
			title := reLessonChange.ReplaceAllString(e.Title, "")
			local := at.In(edupage.Location)
			if local.Format(time.DateOnly) != day.Format(time.DateOnly) || strings.ToLower(strings.TrimSpace(edupage.Fold(title))) != want {
				continue
			}
			covers := false
			if m := reLessonHours.FindStringSubmatch(e.Description); m != nil {
				if n, err := strconv.Atoi(period); err == nil {
					from, _ := strconv.Atoi(m[1])
					to := from
					if m[2] != "" {
						to, _ = strconv.Atoi(m[2])
					}
					covers = from <= n && n <= to
				}
			}
			found = append(found, lesson{far: !covers, at: at, start: e.Start, end: e.End})
		}
	}
	if len(found) == 0 {
		return "", "", false
	}
	best := slices.MinFunc(found, func(a, b lesson) int {
		if a.far != b.far {
			if !a.far {
				return -1
			}
			return 1
		}
		return a.at.Compare(b.at)
	})
	return best.start, best.end, true
}

func utcISO(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// testRecord is what the bridge remembers of a test it put into the calendar.
type testRecord struct {
	UID  string `json:"uid"`
	Sig  string `json:"sig"`
	Date string `json:"date"`
}

// planTests: the calendar ops that bring Weft's calendar "Testy" in line with EduPage, and the new record of
// them. mine: subject ids that are the user's (a test in another subject stays out); nil before the facts.
func planTests(items []edupage.Item, p *schoolPeople, doc *calendarDoc, state map[string]testRecord, today time.Time, mine map[string]bool) ([]map[string]any, map[string]testRecord, error) {
	calID := ""
	for _, c := range doc.Calendars {
		if strings.EqualFold(strings.TrimSpace(c.Name), testsCalendar) {
			calID = c.ID
			break
		}
	}
	if calID == "" {
		return nil, nil, fmt.Errorf("no calendar named %s", testsCalendar)
	}
	latest := map[string]*edupage.Item{}
	var order []string
	for i := range items {
		it := &items[i]
		key := string(it.ParentID)
		if key == "" {
			continue
		}
		if old, ok := latest[key]; !ok {
			order = append(order, key)
			latest[key] = it
		} else if it.ID.Int() > old.ID.Int() {
			latest[key] = it
		}
	}
	todayStr := today.Format(time.DateOnly)
	var ops []map[string]any
	record := map[string]testRecord{}
	for _, key := range order {
		it := latest[key]
		if it.IsRemoved() {
			continue
		}
		test := testOf(it, p)
		if test == nil || test.Date.Format(time.DateOnly) < todayStr {
			continue
		}
		if mine != nil && test.SubjectID != "" && !mine[test.SubjectID] {
			continue
		}
		start, end, slot := lessonSlot(doc, test.Date, test.Subject, test.Period)
		if !slot {
			start, end = utcISO(test.Date), utcISO(test.Date.AddDate(0, 0, 1))
		}
		ev := map[string]any{"uid": "edupage-test-" + key, "title": test.Title, "start": start, "end": end,
			"allDay": !slot, "notes": test.Notes, "description": test.Notes}
		raw, _ := json.Marshal(ev)
		sum := sha256.Sum256(raw)
		sig := hex.EncodeToString(sum[:])[:16]
		record[key] = testRecord{UID: ev["uid"].(string), Sig: sig, Date: test.Date.Format(time.DateOnly)}
		if state[key].Sig != sig {
			ops = append(ops, map[string]any{"op": "put", "cal": calID, "event": ev})
		}
	}
	old := make([]string, 0, len(state))
	for key := range state {
		old = append(old, key)
	}
	sort.Strings(old)
	for _, key := range old {
		if _, ok := record[key]; !ok && state[key].Date >= todayStr {
			ops = append(ops, map[string]any{"op": "del", "cal": calID, "uid": state[key].UID})
		}
	}
	return ops, record, nil
}

// timetableNotices: the substitution and school event notices of the timeline, one "<id>:<posted>" each.
func timetableNotices(items []edupage.Item) map[string]bool {
	out := map[string]bool{}
	for i := range items {
		if t := items[i].Type; t == "substitution" || t == "event" {
			out[string(items[i].ID)+":"+string(items[i].Added)] = true
		}
	}
	return out
}
