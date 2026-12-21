package edupage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A send whose answer names no item is found in the message tab, once; one EduPage says no to is refused,
// and one whose answer was lost is unsure, never a failure to send again.
func TestSentID(t *testing.T) {
	var answer string
	tab := `{"timelineItems":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("akcia") == "getData" {
			_, _ = io.WriteString(w, tab)
			return
		}
		if answer == "drop" {
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			_ = conn.Close() // the request reached EduPage; its answer never comes
			return
		}
		if answer == "502" {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	c := New(srv.URL+"/{school}", 5*time.Second)
	c.School, c.Data = "s", map[string]any{"userid": "Student5"}
	ctx := context.Background()
	since := time.Now().Add(-time.Minute).In(Location).Format(time.DateTime)
	now := time.Now().In(Location).Format(time.DateTime)
	known := map[int64]bool{40: true}
	chk := Check{Known: func(id int64) bool { return known[id] }, Since: since}

	answer = `{"changes":[{"timelineid":"40"},{"timelineid":"41","vlastnik":"Ucitel1"},{"timelineid":"42","text":"hi"}]}`
	if id, err := c.SendMessage(ctx, "Ucitel1", "hi", nil, nil, chk); err != nil || id != 42 {
		t.Errorf("named in changes: %d %v", id, err)
	}
	answer = `{"status":"ok"}`
	tab = `{"timelineItems":[{"timelineid":"50","vlastnik":"Student5","text":"hello  there","cas_pridania":"` + now + `"},` +
		`{"timelineid":"51","vlastnik":"Student5","text":"hello there","reakcia_na":"9","cas_pridania":"` + now + `"},` +
		`{"timelineid":"40","vlastnik":"Student5","text":"hello there","cas_pridania":"` + now + `"}]}`
	if id, err := c.SendMessage(ctx, "Ucitel1", "hello there", nil, nil, chk); err != nil || id != 50 {
		t.Errorf("found in the tab: %d %v", id, err)
	}
	if id, err := c.SendReply(ctx, 9, "Ucitel1", "hello there", nil, chk); err != nil || id != 51 {
		t.Errorf("a reply found in the tab: %d %v", id, err)
	}
	tab = `{"timelineItems":[]}`
	if id, err := c.SendMessage(ctx, "Ucitel1", "hello there", nil, nil, chk); err != nil || id != 0 {
		t.Errorf("ok without an id: %d %v", id, err)
	}
	answer = `{"reakcie":[{"timelineid":"60","vlastnik":"OnlyStudent5","text":"re","cas_pridania":"` + now + `"}]}`
	if id, err := c.SendReply(ctx, 9, "", "re", nil, chk); err != nil || id != 60 {
		t.Errorf("a reply among the thread's replies: %d %v", id, err)
	}
	answer = `{"status":"fail"}`
	if _, err := c.SendMessage(ctx, "Ucitel1", "x", nil, nil, chk); err != ErrRefused {
		t.Errorf("refused: %v", err)
	}
	answer = `{}`
	if _, err := c.SendMessage(ctx, "Ucitel1", "x", nil, nil, chk); err != ErrUnsure {
		t.Errorf("no status and nothing new: %v", err)
	}
	for _, lost := range []string{"drop", "502"} {
		answer = lost
		if _, err := c.SendMessage(ctx, "Ucitel1", "x", nil, nil, chk); err == nil || !strings.Contains(err.Error(), ErrUnsure.Error()) {
			t.Errorf("%s: %v", lost, err)
		}
	}
	dead := New("http://127.0.0.1:1/{school}", time.Second)
	dead.School = "s"
	if _, err := dead.SendMessage(ctx, "Ucitel1", "x", nil, nil, chk); err == nil || strings.Contains(err.Error(), ErrUnsure.Error()) {
		t.Errorf("never reached EduPage is a plain failure: %v", err)
	}
}

func TestReplyAudience(t *testing.T) {
	item := func(owner, user, data string) *Item {
		return &Item{Owner: Str(owner), User: Str(user), RawData: []byte(data)}
	}
	for _, c := range []struct {
		it   *Item
		want string
	}{
		{item("Ucitel1", "Student5", `{}`), ""},
		{item("Ucitel1", "StudTrieda7", `{}`), AudienceAll},
		{item("Ucitel1", "Student5", `{"toMultiple":1}`), AudienceAll},
		{item("Ucitel1", "StudTrieda7", `{"repliesToAllDisabled":"1"}`), AudienceAuthor},
		{item("Student5", "StudTrieda7", `{}`), ""},
	} {
		if got := ReplyAudience(c.it, "Student5"); got != c.want {
			t.Errorf("%s→%s: %q, want %q", c.it.Owner, c.it.User, got, c.want)
		}
	}
	if to, err := ReplyRecipient(AudienceAll, "Ucitel1", false); err != nil || to != "Ucitel1" {
		t.Errorf("all, not chosen: %q %v", to, err)
	}
	if to, err := ReplyRecipient(AudienceAll, "Ucitel1", true); err != nil || to != "" {
		t.Errorf("all, chosen: %q %v", to, err)
	}
	if to, err := ReplyRecipient(AudienceAuthor, "Ucitel1", true); err != nil || to != "Ucitel1" {
		t.Errorf("author only: %q %v", to, err)
	}
	if _, err := ReplyRecipient(AudienceAuthor, "", false); err == nil {
		t.Error("an unknown author is refused")
	}
}

func TestGradeBook(t *testing.T) {
	page := `<script>$(function(){ x.znamkyStudentViewer({"vsetkyUdalosti":{"edupage":{
		"1":{"PredmetID":"7","p_meno":"Test 1","p_vaha":40,"priemer":"2,1"},
		"2":{"PredmetID":"7","p_meno":"Points","p_vaha_body":20,"moredata":{"vyhodnotenie":{"hodnoty":[{"do":50,"znamka":"4"},{"do":100,"znamka":"1"}]}}}}},
		"predmety":{"7":{"p_meno":" Math ","p_skratka":"M"}},"ucitelia":{"3":{"firstname":"Bea","lastname":"T"}},
		"vsetkyZnamky":[{"udalostid":"1","znamkaid":"10","data":"2 (dobrý)","datum":"2026-10-01 08:00:00","ucitelid":"3"},
			{"udalostid":"2","data":"15","datum":"2026-10-05 08:00:00"},
			{"udalostid":"9","data":"1","datum":"2026-10-06 08:00:00"}]});
	});</script>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, page) }))
	defer srv.Close()
	c := New(srv.URL+"/{school}", time.Second)
	c.School = "s"
	book, err := c.GradeBook(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(book.Grades) != 2 || book.Grades[0].ID != "2" || book.Grades[1].Weight != 2 || book.Grades[1].Value != "2" ||
		book.Grades[1].Teacher != "Bea T" || book.Grades[1].Others != "2,1" {
		t.Errorf("grades: %+v", book.Grades)
	}
	if g := book.Grades[0]; g.Percent != 75 || g.Max != 20 || g.Mark == nil || *g.Mark != "1" || g.Weight != 1 || g.Others != "" ||
		len(g.Scale) != 2 || g.Scale[0] != (ScaleStep{50, "4"}) || g.Scale[1] != (ScaleStep{100, "1"}) {
		t.Errorf("points grade: %+v", g)
	}
	if m := pointsMark(11.0/20*100, []ScaleStep{{40, "5"}, {55, "4"}, {100, "1"}}); m != "4" {
		t.Errorf("exactly 55 %% is in the step up to 55 %%: %q", m)
	}
	if book.Grades[1].Scale != nil {
		t.Errorf("a mark has no scale: %+v", book.Grades[1].Scale)
	}
	if len(book.Subjects) != 1 || book.Subjects[0] != (Subject{ID: "7", Name: "Math", Short: "M", Teacher: "Bea T"}) {
		t.Errorf("subjects: %+v", book.Subjects)
	}
}
