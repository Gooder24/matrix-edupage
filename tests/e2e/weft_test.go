package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gooder24/matrix-edupage/internal/fakeedupage"
)

// weftStubs stand in for Weft's calendar service and the timetable backend.
type weftStubs struct {
	mu       sync.Mutex
	ops      []map[string]any
	auth     []string
	nudges   int
	nudgeKey []string
}

func (w *weftStubs) calendar() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.auth = append(w.auth, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/_calendar/doc":
			_, _ = io.WriteString(rw, `{"doc":{"calendars":[{"id":"kx-testy","name":"Testy","events":[]}]}}`)
		case "/_calendar/ops":
			var body struct {
				Ops []map[string]any `json:"ops"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.ops = append(w.ops, body.Ops...)
			_, _ = io.WriteString(rw, `{"ok":true}`)
		default:
			http.NotFound(rw, r)
		}
	}))
}

func (w *weftStubs) timetable() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if r.Method == http.MethodPost && r.URL.Path == "/api/sync" {
			w.nudges++
			w.nudgeKey = append(w.nudgeKey, r.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(rw, `{"ok":true}`)
	}))
}

func (c *mx) accountData(typ string) map[string]any {
	var out map[string]any
	if c.call("GET", "/_matrix/client/v3/user/"+url.PathEscape(c.userID)+"/account_data/"+typ, nil, &out) != nil {
		return nil
	}
	return out
}

func statusOf(c *mx, room, evt string) string {
	for _, e := range c.roomEvents(room) {
		if e["type"] == "com.beeper.message_send_status" && str(e, "content", "m.relates_to", "event_id") == evt {
			return str(e, "content", "status")
		}
	}
	return ""
}

func mark(evt map[string]any) (float64, bool) {
	content, _ := evt["content"].(map[string]any)
	v, ok := content["sk.karchi.edupage"].(float64)
	return v, ok
}

// TestWeft runs the bridge in Weft's mode: one room for all of EduPage with Weft's content keys, Weft's
// sends, its two provisioning endpoints, its account data, the calendar Testy and the timetable nudge.
func TestWeft(t *testing.T) {
	stubs := &weftStubs{}
	cal, tt := stubs.calendar(), stubs.timetable()
	defer cal.Close()
	defer tt.Close()
	e := setup(t, "1s", fmt.Sprintf("        enabled: true\n        calendar_url: %s\n        timetable_url: %s\n        timetable_token: tt-secret\n", cal.URL, tt.URL))
	c, fake := e.c, e.fake
	step, err := e.start("password", fakeedupage.Username, fakeedupage.Password, fakeedupage.School)
	if err != nil || step.Type != "complete" {
		t.Fatalf("login: %v %+v", err, step)
	}
	room := ""
	if !until(wait, func() bool { room = c.roomWhere(isBody("Do you have the homework?")); return room != "" }) {
		t.Fatal("Bea's message never came")
	}
	var worksheet map[string]any
	if !until(wait, func() bool { worksheet = c.find(room, isNotice("Worksheet")); return worksheet != nil }) {
		t.Fatal("the homework never came")
	}
	root := c.find(room, isBody("Do you have the homework?"))

	t.Run("one room with Weft's keys", func(t *testing.T) {
		for _, text := range []string{"Trip on Friday", "Mathematics: 1", "Chain link 5", "Sent from the phone"} {
			if r := c.roomWhere(isBody(text)); r != room {
				t.Errorf("%q is in %s, not the EduPage room", text, r)
			}
		}
		if id, ok := mark(root); !ok || int(id) != fake.Root {
			t.Errorf("the thread's first message has mark %v, want %d", id, fake.Root)
		}
		var reply map[string]any
		until(wait, func() bool { reply = c.find(room, isBody("Sending it tonight")); return reply != nil })
		if reply == nil || reply["sender"] != c.userID {
			t.Fatalf("the user's own reply is not theirs: %v", reply)
		}
		if _, ok := mark(reply); !ok || str(reply, "content", "m.relates_to", "m.in_reply_to", "event_id") != root["event_id"] {
			t.Errorf("own reply: %v", reply["content"])
		}
		files, _ := worksheet["content"].(map[string]any)["sk.karchi.edupage.files"].([]any)
		if len(files) != 1 || str(files[0], "name") != "card.png" || !strings.HasPrefix(str(files[0], "url"), "mxc://") {
			t.Errorf("the homework's files: %v", files)
		}
		if n := count(c.roomEvents(room), func(evt map[string]any) bool {
			return evt["type"] == "m.room.message" && str(evt, "content", "msgtype") == "m.image"
		}); n != 0 {
			t.Errorf("the homework's file came as its own event too (%d)", n)
		}
		if k := str(worksheet, "content", "sk.karchi.edupage.kind"); k != "homework" {
			t.Errorf("homework kind %q", k)
		}
		trip := c.find(room, isBody("Trip on Friday"))
		if str(trip, "content", "sk.karchi.edupage.to") != "7.A" {
			t.Errorf("class message: %v", trip["content"])
		}
	})

	t.Run("contacts", func(t *testing.T) {
		var out struct {
			Role       string           `json:"role"`
			Contacts   []map[string]any `json:"contacts"`
			Recipients []map[string]any `json:"recipients"`
		}
		until(wait, func() bool {
			return e.provision("GET", "/v3/weft/contacts", nil, &out) == nil && len(out.Recipients) > 0
		})
		if out.Role != "student" || len(out.Contacts) == 0 {
			t.Errorf("role %q, %d teachers", out.Role, len(out.Contacts))
		}
		var group, bea map[string]any
		for _, r := range out.Recipients {
			if r["id"] == "StudPlan31" {
				group = r
			}
			if r["ghost"] == ghost(fakeedupage.Bea) {
				bea = r
			}
		}
		if group == nil || group["parents"] != "Plan31" || group["kind"] != "group" || group["count"] != float64(2) {
			t.Errorf("subject group: %v", group)
		}
		if bea == nil || bea["kind"] != "teacher" {
			t.Errorf("Bea: %v", bea)
		}
	})

	t.Run("attachment", func(t *testing.T) {
		src := fake.URL + "/" + fakeedupage.School + "/files/trip.pdf"
		var file map[string]any
		if err := e.provision("POST", "/v3/weft/attachment", map[string]any{"url": src}, &file); err != nil {
			t.Fatal(err)
		}
		if file["name"] != "trip.pdf" || !strings.HasPrefix(str(file, "url"), "mxc://") || file["mimetype"] != "application/pdf" {
			t.Errorf("copy %v", file)
		}
		var again map[string]any
		_ = e.provision("POST", "/v3/weft/attachment", map[string]any{"url": src}, &again)
		if again["url"] != file["url"] {
			t.Errorf("copied twice: %v %v", again, file)
		}
		err := e.provision("POST", "/v3/weft/attachment", map[string]any{"url": fake.URL + "/" + fakeedupage.School + "/files/card.png"}, nil)
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("a file no message has: %v", err)
		}
	})

	t.Run("account data", func(t *testing.T) {
		var grades, people, facts, replies map[string]any
		until(wait, func() bool {
			grades, people = c.accountData("sk.karchi.edupage.grades"), c.accountData("sk.karchi.edupage.people")
			facts, replies = c.accountData("sk.karchi.edupage.facts"), c.accountData("sk.karchi.edupage.replies")
			return grades != nil && people != nil && facts != nil && replies != nil
		})
		list, _ := grades["grades"].([]any)
		if len(list) != 1 || str(list[0], "value") != "1" || str(list[0], "subject") != "5" {
			t.Errorf("grades %v", grades)
		}
		colors, _ := people["colors"].(map[string]any)
		if colors[ghost(fakeedupage.Bea)] != "#AA3355" || colors[ghost(fakeedupage.Cyril)] != "#3355AA" || people["me"] != "Alex Pupil" {
			t.Errorf("people %v", people)
		}
		subjects, _ := facts["subjects"].([]any)
		why := map[string]string{}
		for _, s := range subjects {
			raw, _ := json.Marshal(s.(map[string]any)["why"])
			why[str(s, "id")] = string(raw)
		}
		if why["5"] != `["rozvrh","známky"]` {
			t.Errorf("facts %v", facts)
		}
		trip := c.find(room, isBody("Trip on Friday"))
		if replies[str(trip, "event_id")] != "all" || replies[str(root, "event_id")] != nil {
			t.Errorf("replies %v", replies)
		}
	})

	t.Run("calendar Testy", func(t *testing.T) {
		fake.Add(map[string]any{"typ": "homework", "ineid": "hw-fractions", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "text": "",
			"data": map[string]any{"nazov": "Test - Fractions", "predmetid": "5", "date": time.Now().AddDate(0, 0, 3).Format(time.DateOnly)}})
		var put map[string]any
		until(wait, func() bool {
			stubs.mu.Lock()
			defer stubs.mu.Unlock()
			for _, o := range stubs.ops {
				if ev, _ := o["event"].(map[string]any); o["op"] == "put" && strings.HasPrefix(str(ev, "title"), "Test - Fractions") {
					put = ev
				}
			}
			return put != nil
		})
		if put == nil || put["title"] != "Test - Fractions (MAT, Teacher)" || put["uid"] != "edupage-test-hw-fractions" || put["allDay"] != true {
			t.Fatalf("the test in Testy: %v", put)
		}
		stubs.mu.Lock()
		for _, a := range stubs.auth {
			if a == "" || a == "Bearer " {
				t.Error("a calendar call without the user's token")
			}
		}
		stubs.mu.Unlock()
	})

	t.Run("timetable nudge", func(t *testing.T) {
		stubs.mu.Lock()
		before := stubs.nudges
		stubs.mu.Unlock()
		if before != 0 {
			t.Errorf("the first poll asked for a refresh (%d)", before)
		}
		fake.Add(map[string]any{"typ": "substitution", "vlastnik": "", "text": "Mathematics moved"})
		if !until(wait, func() bool { stubs.mu.Lock(); defer stubs.mu.Unlock(); return stubs.nudges > 0 }) {
			t.Fatal("a substitution did not ask the timetable to read EduPage again")
		}
		time.Sleep(3 * time.Second) // more polls: the handled notice is not asked for again
		stubs.mu.Lock()
		if stubs.nudges != 1 || stubs.nudgeKey[0] != "Bearer tt-secret" {
			t.Errorf("nudges %d %v", stubs.nudges, stubs.nudgeKey)
		}
		stubs.mu.Unlock()
	})

	t.Run("sends from Weft", func(t *testing.T) {
		writes := len(fake.Writes("createItem"))
		group := c.send(room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "Test tomorrow",
			"sk.karchi.edupage.to": "Mathematics", "sk.karchi.edupage.recipients": []any{"StudPlan31", "Student502"}})
		if !until(wait, func() bool { return statusOf(c, room, group) == "SUCCESS" }) {
			t.Fatalf("no ✓ for the group message: %q", statusOf(c, room, group))
		}
		items := fake.Writes("createItem")
		if len(items) != writes+1 || !sameSet(items[writes].Form.Get("selectedUser"), "StudPlan31;Student502") {
			t.Fatalf("createItem %v", items[writes:])
		}
		toBea := c.send(room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "Hello Bea",
			"sk.karchi.edupage.recipient": ghost(fakeedupage.Bea)})
		until(wait, func() bool { return statusOf(c, room, toBea) == "SUCCESS" })
		items = fake.Writes("createItem")
		if len(items) != writes+2 || items[writes+1].Form.Get("selectedUser") != fakeedupage.Bea {
			t.Fatalf("to Bea: %v", items[writes+1:])
		}
		answer := c.send(room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "> <@x> Do you have the homework?\n\nYes, here",
			"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": root["event_id"]}}})
		until(wait, func() bool { return statusOf(c, room, answer) == "SUCCESS" })
		replies := fake.Writes("createReply")
		if len(replies) == 0 || replies[len(replies)-1].Form.Get("text") != "Yes, here" ||
			replies[len(replies)-1].Form.Get("groupid") != fmt.Sprint(fake.Root) {
			t.Fatalf("reply %v", replies)
		}
		// The bridged copies never come back as messages of their own, nor do Weft's own events go out.
		time.Sleep(3 * time.Second)
		for _, text := range []string{"Test tomorrow", "Hello Bea", "Yes, here"} {
			if n := count(c.roomEvents(room), isBody(text)); n != 1 {
				t.Errorf("%q is in the room %d times", text, n)
			}
		}
		c.send(room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "bridged", "sk.karchi.edupage": 5})
		refused := c.send(room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "Nobody",
			"sk.karchi.edupage.recipients": []any{"StudPlan999"}})
		if !until(wait, func() bool { return strings.HasPrefix(statusOf(c, room, refused), "FAIL") }) {
			t.Fatalf("an unknown group: %q", statusOf(c, room, refused))
		}
		said := c.find(room, func(evt map[string]any) bool {
			return str(evt, "content", "m.relates_to", "m.in_reply_to", "event_id") == refused && evt["sender"] == "@edupagebot:"+server
		})
		if said == nil || str(said, "content", "msgtype") != "m.notice" {
			t.Fatalf("no word why it did not go: %v", said)
		}
		if v, ok := mark(said); !ok || v != 0 {
			t.Errorf("the bot's notice carries no mark 0: %v", said["content"])
		}
		if n := len(fake.Writes("createItem")); n != writes+2 {
			t.Errorf("%d more messages went to EduPage", n-writes-2)
		}
	})

	t.Run("a lost answer", func(t *testing.T) {
		writes := len(fake.Writes("createItem"))
		fake.LoseAnswers(1)
		lost := c.send(room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "Lost on the way",
			"sk.karchi.edupage.recipient": ghost(fakeedupage.Cyril)})
		if !until(wait, func() bool { return statusOf(c, room, lost) == "SUCCESS" }) {
			t.Fatalf("a send EduPage has got no ✓ from a poll: %q", statusOf(c, room, lost))
		}
		time.Sleep(3 * time.Second)
		if n := count(c.roomEvents(room), isBody("Lost on the way")); n != 1 || len(fake.Writes("createItem")) != writes+1 {
			t.Errorf("in the room %d times, sent %d times", n, len(fake.Writes("createItem"))-writes)
		}

		// EduPage shows nothing for ten minutes: the user is told it did not go; when it shows up after all,
		// that word is taken back.
		fake.Swallow(1)
		late := c.send(room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "Late one",
			"sk.karchi.edupage.recipient": ghost(fakeedupage.Cyril)})
		until(wait, func() bool { return len(fake.Writes("createItem")) == writes+2 })
		time.Sleep(2 * time.Second)
		if s := statusOf(c, room, late); s != "" {
			t.Errorf("an unsure send got status %q", s)
		}
		e.sql("UPDATE edupage_pending SET at=at-660")
		var said map[string]any
		if !until(wait, func() bool {
			said = c.find(room, func(evt map[string]any) bool {
				return str(evt, "content", "m.relates_to", "m.in_reply_to", "event_id") == late && evt["sender"] == "@edupagebot:"+server
			})
			return said != nil
		}) {
			t.Fatal("no word that it did not go")
		}
		if !strings.Contains(str(said, "content", "body"), "neodišla do EduPage") {
			t.Errorf("notice %q", str(said, "content", "body"))
		}
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Me, "vlastnik_meno": "Alex Pupil", "user": fakeedupage.Cyril, "text": "Late one"})
		if !until(wait, func() bool { return statusOf(c, room, late) == "SUCCESS" }) {
			t.Fatal("no ✓ once EduPage showed it")
		}
		if !until(wait, func() bool {
			return c.find(room, func(evt map[string]any) bool {
				return evt["type"] == "m.room.redaction" && (evt["redacts"] == said["event_id"] || str(evt, "content", "redacts") == said["event_id"])
			}) != nil
		}) {
			t.Error("the early notice was not taken back")
		}
		if n := count(c.roomEvents(room), isBody("Late one")); n != 1 {
			t.Errorf("Late one is in the room %d times", n)
		}
	})

	t.Run("reading confirmed like edupage.org", func(t *testing.T) {
		important := func(owner, text string, data map[string]any) (int, map[string]any) {
			if data["receipt"] == nil {
				data["receipt"] = "1"
			}
			id := fake.Add(map[string]any{"typ": "sprava", "vlastnik": owner, "vlastnik_meno": "Someone", "user": fakeedupage.Me, "text": text, "data": data})
			var evt map[string]any
			if !until(wait, func() bool { evt = c.find(room, isBody(text)); return evt != nil }) {
				t.Fatalf("%q never came", text)
			}
			return id, evt
		}
		// Weft keeps the threads really opened (sk.karchi.edupage.opened); one only marked read is in .seen alone.
		opened := map[string]any{}
		putAccount := func(typ string, content map[string]any) {
			if err := c.call("PUT", "/_matrix/client/v3/user/"+url.PathEscape(c.userID)+"/account_data/"+typ, content, nil); err != nil {
				t.Fatal(err)
			}
		}
		handled := func(evts ...map[string]any) func() bool {
			return func() bool {
				kept := e.kv("read.opened")
				for _, evt := range evts {
					if kept[evt["event_id"].(string)] != true {
						return false
					}
				}
				return true
			}
		}
		confirms := func() map[string]int {
			out := map[string]int{}
			for _, w := range fake.Writes("createConfirmation") {
				out[w.Form.Get("groupid")+" "+w.Form.Get("confirmType")]++
			}
			return out
		}
		polls := func(n int) {
			at := len(fake.Dates())
			until(wait, func() bool { return len(fake.Dates()) >= at+2*n }) // a poll reads two tabs
		}

		readID, read := important(fakeedupage.Bea, "Read this please", map[string]any{})
		_, marked := important(fakeedupage.Cyril, "Only marked read", map[string]any{})
		_, already := important(fakeedupage.Bea, "Confirmed on edupage.org", map[string]any{"myConfirmations": map[string]any{"receipt": "2026-12-01 10:00:00"}})
		_, own := important(fakeedupage.Me, "My own important one", map[string]any{})
		_, plain := important(fakeedupage.Cyril, "Just a message", map[string]any{"receipt": "0"})
		putAccount("sk.karchi.edupage.seen", map[string]any{"_all": 0, marked["event_id"].(string): 2, read["event_id"].(string): 2})
		for _, evt := range []map[string]any{read, already, own, plain} {
			opened[evt["event_id"].(string)] = 2
		}
		putAccount("sk.karchi.edupage.opened", opened)
		if !until(wait, handled(read, already, own, plain)) {
			t.Fatal("the opened threads were never handled")
		}
		want := map[string]int{fmt.Sprint(readID) + " receipt": 1}
		if got := confirms(); !reflect.DeepEqual(got, want) {
			t.Errorf("confirmations %v, want %v", got, want)
		}
		// Weft hears which messages he confirmed on EduPage: said by the message, or later by his own confirmation item.
		readThere := func(want ...map[string]any) func() bool {
			return func() bool {
				var got struct {
					Messages []string `json:"messages"`
				}
				_ = c.call("GET", "/_matrix/client/v3/user/"+url.PathEscape(c.userID)+"/account_data/sk.karchi.edupage.read", nil, &got)
				ids := map[string]bool{}
				for _, m := range got.Messages {
					ids[m] = true
				}
				for _, evt := range want {
					if !ids[evt["event_id"].(string)] {
						return false
					}
				}
				return !ids[marked["event_id"].(string)] && !ids[own["event_id"].(string)] && !ids[plain["event_id"].(string)]
			}
		}
		if !until(wait, readThere(already)) {
			t.Error("a message confirmed on EduPage was not said to be read, or one that was not was")
		}
		onPhoneID, onPhone := important(fakeedupage.Cyril, "Confirmed in the app later", map[string]any{})
		fake.Add(map[string]any{"typ": "confirmation", "vlastnik": fakeedupage.Me, "vlastnik_meno": "Alex Pupil", "reakcia_na": fmt.Sprint(onPhoneID), "text": "", "data": map[string]any{}})
		if !until(wait, readThere(already, onPhone)) {
			t.Error("a message confirmed in EduPage's app later was not said to be read")
		}
		if w := fake.Writes("createConfirmation"); len(w) > 0 && w[0].Form.Get("val") != "" {
			t.Errorf("val %q", w[0].Form.Get("val"))
		}

		// Later polls, a new reply's seen time or another opened thread confirm nothing twice; a thread opened later is
		// confirmed then.
		_, later := important(fakeedupage.Cyril, "Opened later", map[string]any{})
		laterID := int(later["content"].(map[string]any)["sk.karchi.edupage"].(float64))
		putAccount("sk.karchi.edupage.seen", map[string]any{"_all": 0, marked["event_id"].(string): 2, read["event_id"].(string): 3})
		opened[later["event_id"].(string)] = 3
		putAccount("sk.karchi.edupage.opened", opened)
		if !until(wait, handled(later)) {
			t.Fatal("the thread opened later was never handled")
		}
		polls(1)
		want[fmt.Sprint(laterID)+" receipt"] = 1
		if got := confirms(); !reflect.DeepEqual(got, want) {
			t.Errorf("after more openings: %v, want %v", got, want)
		}

		// The user's own confirmations (edupage.org's after the bridge's call, or one made there) are no news.
		if n := count(c.roomEvents(room), func(evt map[string]any) bool {
			return strings.HasPrefix(str(evt, "content", "body"), "Potvrdené prečítanie") && str(evt, "content", "m.relates_to", "m.in_reply_to", "event_id") == read["event_id"]
		}); n != 0 {
			t.Errorf("the user's own confirmation came %d times", n)
		}

		// Someone else's confirmation stays; one bridged before that turns out to be the user's own is taken back.
		theirs := fake.Add(map[string]any{"typ": "confirmation", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "reakcia_na": fmt.Sprint(fake.Root),
			"data": map[string]any{"receipt": "Bea read it"}})
		var notice map[string]any
		if !until(wait, func() bool {
			notice = c.find(room, isNotice("Potvrdené prečítanie: Bea read it"))
			return notice != nil
		}) {
			t.Fatal("someone else's confirmation never came")
		}
		polls(1)
		if c.find(room, func(evt map[string]any) bool {
			return evt["type"] == "m.room.redaction" && (evt["redacts"] == notice["event_id"] || str(evt, "content", "redacts") == notice["event_id"])
		}) != nil {
			t.Fatal("someone else's confirmation was taken back")
		}
		fake.Update(theirs, map[string]any{"vlastnik": fakeedupage.Me, "vlastnik_meno": "Alex Pupil"})
		if !until(wait, func() bool {
			return c.find(room, func(evt map[string]any) bool {
				return evt["type"] == "m.room.redaction" && (evt["redacts"] == notice["event_id"] || str(evt, "content", "redacts") == notice["event_id"])
			}) != nil
		}) {
			t.Error("the user's own confirmation bridged before was not taken back")
		}

		// Weft's Python bridge posted the user's own confirmations as the user: those go too.
		ownOld := fake.Add(map[string]any{"typ": "confirmation", "vlastnik": fakeedupage.Me, "vlastnik_meno": "Alex Pupil", "reakcia_na": fmt.Sprint(fake.Root),
			"data": map[string]any{"receipt": "2026-10-26 09:00:46"}})
		posted := c.send(room, "m.room.message", map[string]any{"msgtype": "m.notice", "body": "Potvrdené prečítanie: 2026-10-26 09:00:46"})
		polls(1) // its item is kept first, unbridged, as it would have been before the import
		e.sql(fmt.Sprintf(`INSERT INTO message (bridge_id, id, part_id, mxid, room_id, room_receiver, sender_id, sender_mxid, timestamp, edit_count, metadata)
			SELECT bridge_id, '%d', '', '%s', room_id, room_receiver, sender_id, sender_mxid, timestamp, 0, '{}' FROM message WHERE id='%d' AND part_id=''`, ownOld, posted, fake.Grade))
		if !until(wait, func() bool {
			return c.find(room, func(evt map[string]any) bool {
				return evt["type"] == "m.room.redaction" && (evt["redacts"] == posted || str(evt, "content", "redacts") == posted)
			}) != nil
		}) {
			t.Error("an own confirmation the Python bridge posted as the user was not taken back")
		}
	})

	t.Run("edited notice keeps its keys", func(t *testing.T) {
		fake.Update(fake.Grade, map[string]any{"text": "Mathematics: 2"})
		var edit map[string]any
		if !until(wait, func() bool {
			edit = c.find(room, func(evt map[string]any) bool {
				return strings.Contains(str(evt, "content", "m.new_content", "body"), "Mathematics: 2")
			})
			return edit != nil
		}) {
			t.Fatal("the change never came")
		}
		if edit["sender"] != ghost("school") || c.find(room, isNotice("Mathematics: 1"))["sender"] != ghost("school") {
			t.Errorf("a notice or its edit is not the EduPage ghost's: %v", edit["sender"])
		}
		nc, _ := edit["content"].(map[string]any)["m.new_content"].(map[string]any)
		if v, _ := nc["sk.karchi.edupage"].(float64); int(v) != fake.Grade || nc["sk.karchi.edupage.kind"] != "znamka" {
			t.Errorf("m.new_content %v", nc)
		}
	})
}

func sameSet(a, b string) bool {
	x, y := strings.Split(a, ";"), strings.Split(b, ";")
	sort.Strings(x)
	sort.Strings(y)
	return strings.Join(x, ";") == strings.Join(y, ";")
}
