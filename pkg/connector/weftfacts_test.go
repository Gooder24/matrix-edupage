package connector

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

func item(t *testing.T, fields map[string]any) edupage.Item {
	t.Helper()
	raw, _ := json.Marshal(fields)
	var it edupage.Item
	if err := json.Unmarshal(raw, &it); err != nil {
		t.Fatal(err)
	}
	return it
}

// The port of Weft's Python test of its calendar Testy (overenie/edupage/fakes.py), with made-up names.
func TestPlanTests(t *testing.T) {
	people := &schoolPeople{Me: "500", Surname: "Ťažký", Classmates: []string{"Ďurová", "Malá", "Horná", "Kováč"},
		Subjects: map[string][2]string{"77": {"Dejepis", "DEJ"}, "75": {"Anglický jazyk", "ANJ"}}}
	z := func(d int, hm string) string { return fmt.Sprintf("2026-11-%02dT%s:00.000Z", d, hm) }
	type ev = map[string]any
	lesson := func(title string, d int, s, e, desc string) ev {
		return ev{"title": title, "start": z(d, s), "end": z(d, e), "description": desc}
	}
	docJSON, _ := json.Marshal(map[string]any{"calendars": []any{
		map[string]any{"id": "kx-testy", "name": "Testy", "events": []any{}},
		map[string]any{"id": "lifeos-edupage", "events": []any{
			lesson("Dejepis", 13, "10:45", "11:30", "Hodiny: 5."),
			lesson("Anglický jazyk ", 18, "10:45", "11:30", "Hodiny: 5."),
			lesson("Anglický jazyk", 18, "07:00", "07:45", "Hodiny: 1."),
			ev{"title": "Anglický jazyk", "start": "2026-11-17T23:00:00.000Z", "end": "2026-11-18T23:00:00.000Z", "allDay": true},
			lesson("Suplovanie: Dejepis", 25, "07:50", "08:35", "Hodina: 2."),
		}},
	}})
	var doc calendarDoc
	if err := json.Unmarshal(docJSON, &doc); err != nil {
		t.Fatal(err)
	}
	hw := func(id int, ine, title, day string, extra ...any) edupage.Item {
		data, _ := json.Marshal(map[string]any{"nazov": title, "date": day, "predmetid": "77"})
		f := map[string]any{"timelineid": id, "typ": "homework", "ineid": ine, "user_meno": "2. B · Dejepis",
			"vlastnik_meno": "Eva Vodná", "data": string(data)}
		for i := 0; i+1 < len(extra); i += 2 {
			f[extra[i].(string)] = extra[i+1]
		}
		return item(t, f)
	}
	exam := func(id int, ine, name, day, typ string, data ...any) edupage.Item {
		d := map[string]any{"name": name, "date": day, "typ": typ, "subjectid": 75}
		for i := 0; i+1 < len(data); i += 2 {
			d[data[i].(string)] = data[i+1]
		}
		return item(t, map[string]any{"timelineid": id, "typ": "event", "ineid": ine, "user_meno": "2. B · Anglický jazyk",
			"vlastnik_meno": "Andrea Horská", "data": d})
	}
	items := []edupage.Item{
		hw(1, "h1", "Test - Stredovek", "2026-11-13"),
		hw(2, "h2", "Zmenené: Písomka - Novovek (otázky 1 až 5) (Ďurová)", "2026-11-18"),
		hw(3, "h3", "Písomka - Antika - Horná, Ťažký", "2026-11-20"),
		hw(4, "h4", "Písomka - Renesancia (A, B)", "2026-11-25"),
		hw(5, "h5", "opakovanie kapitoly", "2026-11-13"),
		hw(6, "h6", "s. 32 odpíš\n18. 10. bude písomná práca", "2026-11-19"),
		hw(7, "h7", "Test - starý", "2026-11-01"),
		exam(8, "e1", "TEST - travelling and holidays ", "2026-11-18", "exam"),
		exam(9, "e2", "Modal verbs", "2026-11-19", "exam", "period", "1"),
		exam(10, "e3", "Inventions", "2026-11-20", "pexam", "studentids", []any{500, 417}),
		exam(11, "e4", "Prezentácie", "2026-11-20", "pexam", "studentids", []any{"417"}),
		exam(12, "e5", "Športový deň", "2026-11-20", "schoolevent"),
		exam(14, "e7", "Písomka (Ďurová)", "2026-11-20", "exam"),
		hw(15, "h8", "Písomka (ĎUROVÁ)", "2026-11-20"),
		hw(16, "h9", "Písomka (Horná, ŤAŽKÝ)", "2026-11-20"),
		hw(17, "h10", "Test - kovac a spol.", "2026-11-20"),
		hw(18, "h11", "Test - Kovac", "2026-11-20"),
	}
	removed := exam(13, "e6", "Sviatok", "2026-11-21", "exam")
	removed.Removed = "1"
	items = append(items, removed)
	day := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, edupage.Location) }
	ops, rec, err := planTests(items, people, &doc, map[string]testRecord{}, day(11), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]any{}
	for _, o := range ops {
		if o["op"] != "put" || o["cal"] != "kx-testy" {
			t.Fatalf("op %v", o)
		}
		e := o["event"].(map[string]any)
		got[e["uid"].(string)[len("edupage-test-"):]] = e
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if want := []string{"e1", "e2", "e3", "h1", "h10", "h3", "h4", "h9"}; !slices.Equal(keys, want) {
		t.Fatalf("tests %v, want %v", keys, want)
	}
	check := func(what string, have, want any) {
		t.Helper()
		if have != want {
			t.Errorf("%s: %v, want %v", what, have, want)
		}
	}
	check("a substituted lesson still counts", got["h4"]["start"], z(25, "07:50"))
	check("h1 title", got["h1"]["title"], "Test - Stredovek (DEJ, Vodná)")
	check("h1 start", got["h1"]["start"], z(13, "10:45"))
	check("h1 end", got["h1"]["end"], z(13, "11:30"))
	check("h1 all day", got["h1"]["allDay"], false)
	check("e1 title", got["e1"]["title"], "TEST - travelling and holidays (ANJ, Horská)")
	check("first lesson of the subject that day", got["e1"]["start"], z(18, "07:00"))
	check("e2 title", got["e2"]["title"], "Písomka – Modal verbs (ANJ, Horská)")
	check("e3 all day", got["e3"]["allDay"], true)
	check("e3 start", got["e3"]["start"], "2026-11-19T23:00:00.000Z")
	check("e3 end", got["e3"]["end"], "2026-11-20T23:00:00.000Z")
	check("h3 title", got["h3"]["title"], "Písomka - Antika - Horná, Ťažký (DEJ, Vodná)")
	// Nothing changed: nothing is sent. A test moved to a past day or removed is deleted; a renamed one updated.
	again, rec2, _ := planTests(items, people, &doc, rec, day(11), nil)
	if len(again) != 0 || len(rec2) != len(rec) {
		t.Fatalf("unchanged tests sent %v", again)
	}
	items = append(items, hw(20, "h1", "Zmenené: Test - Stredovek a zásoby", "2026-11-13"))
	gone := items[7]
	gone.ID, gone.Removed = "21", "1"
	items = append(items, gone)
	ops2, rec3, _ := planTests(items, people, &doc, rec, day(11), nil)
	var pairs []string
	for _, o := range ops2 {
		uid, _ := o["uid"].(string)
		if e, ok := o["event"].(map[string]any); ok {
			uid = e["uid"].(string)
		}
		pairs = append(pairs, o["op"].(string)+" "+uid)
	}
	if want := []string{"put edupage-test-h1", "del edupage-test-e1"}; !slices.Equal(pairs, want) {
		t.Fatalf("ops %v, want %v", pairs, want)
	}
	check("renamed", ops2[0]["event"].(map[string]any)["title"], "Test - Stredovek a zásoby (DEJ, Vodná)")
	past, rec4, _ := planTests(items, people, &doc, rec3, day(26), nil)
	if len(past) != 0 || len(rec4) != 0 {
		t.Fatalf("past tests stay in the calendar: %v %v", past, rec4)
	}
	if _, _, err := planTests(items, people, &calendarDoc{}, nil, day(11), nil); err == nil {
		t.Fatal("no calendar Testy is an error")
	}
	// Only the user's subjects, when the facts say which.
	mine, _, _ := planTests(items, people, &doc, map[string]testRecord{}, day(11), map[string]bool{"75": true})
	for _, o := range mine {
		if e := o["event"].(map[string]any); e["uid"].(string)[len("edupage-test-"):][0] == 'h' {
			t.Errorf("a test of another subject: %v", e["uid"])
		}
	}
}

func TestFacts(t *testing.T) {
	people := &schoolPeople{Me: "500", Surname: "Ťažký", Classmates: []string{"Malá"},
		Subjects: map[string][2]string{"1": {"Matematika", "MAT"}, "2": {"Dejepis", "DEJ"}, "3": {"Fyzika", "FYZ"}, "4": {"Chémia", "CHE"}}}
	book := &edupage.GradeBook{Subjects: []edupage.Subject{{ID: "1", Name: "Matematika"}}, Grades: []edupage.Grade{{Subject: "1"}}}
	lessons := []edupage.Lesson{{Subject: "3", Groups: []string{"Seminár 1"}}}
	items := []edupage.Item{
		item(t, map[string]any{"timelineid": "10", "typ": "event", "user": "Trieda1", "data": map[string]any{"name": "Exkurzia", "subjectid": "2", "studentids": []any{"501"}}}),
		item(t, map[string]any{"timelineid": "11", "typ": "homework", "user": "CustPlan9", "data": map[string]any{"nazov": "Úloha", "predmetid": "4"}}),
		item(t, map[string]any{"timelineid": "12", "typ": "event", "data": map[string]any{"name": "Seminár", "subjectid": "3", "groupnames": []any{"Seminár 2"}}}),
		item(t, map[string]any{"timelineid": "13", "typ": "sprava", "text": "ahoj"}),
	}
	f := factsOf(book, people, lessons, map[string]bool{}, map[string]bool{}, items)
	why := map[string][]string{}
	for _, s := range f.Subjects {
		why[s.ID] = s.Why
		if s.Mine != (len(s.Why) > 0) {
			t.Errorf("%s mine %v why %v", s.ID, s.Mine, s.Why)
		}
	}
	if !slices.Equal(why["1"], []string{"známky"}) || !slices.Equal(why["3"], []string{"rozvrh"}) ||
		!slices.Equal(why["4"], []string{"skupina predmetu"}) || len(why["2"]) != 0 {
		t.Fatalf("why %v", why)
	}
	if f.Items["10"].Others != "iným žiakom" || f.Items["12"].Others != "inej skupine" || f.Items["11"].Others != "" {
		t.Fatalf("items %v", f.Items)
	}
	if _, ok := f.Items["13"]; ok || !f.Timetable || !slices.Equal(f.Groups, []string{"Seminár 1"}) {
		t.Fatalf("facts %+v", f)
	}
	mine := mineSubjects(f, map[string]any{"subjects": map[string]any{"2": true, "1": false}})
	if !mine["2"] || mine["1"] || !mine["3"] {
		t.Fatalf("mine %v", mine)
	}
	if mineSubjects(nil, nil) != nil {
		t.Fatal("no facts, no word")
	}
}
