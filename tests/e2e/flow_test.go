package e2e

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Gooder24/matrix-edupage/internal/fakeedupage"
	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

const wait = 30 * time.Second

type whoami struct {
	Logins []struct {
		ID    string `json:"id"`
		State struct {
			StateEvent string `json:"state_event"`
		} `json:"state"`
	} `json:"logins"`
}

func (e *env) state() (id, state string) {
	var who whoami
	if e.provision("GET", "/v3/whoami", nil, &who) != nil || len(who.Logins) != 1 {
		return "", ""
	}
	return who.Logins[0].ID, who.Logins[0].State.StateEvent
}

func isNotice(text string) func(map[string]any) bool {
	return func(e map[string]any) bool { return isBody(text)(e) && str(e, "content", "msgtype") == "m.notice" }
}

func count(evts []map[string]any, match func(map[string]any) bool) int {
	n := 0
	for _, e := range evts {
		if match(e) {
			n++
		}
	}
	return n
}

func TestBridge(t *testing.T) {
	e := setup(t, "1s")
	c, fake := e.c, e.fake

	t.Run("login refusals", func(t *testing.T) {
		if _, err := e.start("password", fakeedupage.Username, "wrong", ""); err == nil || !strings.Contains(err.Error(), "BAD_CREDENTIALS") {
			t.Errorf("a wrong password: %v", err)
		}
		fake.SetCaptcha(true)
		if _, err := e.start("password", fakeedupage.Username, fakeedupage.Password, fakeedupage.School); err == nil || !strings.Contains(err.Error(), "CAPTCHA") {
			t.Errorf("a captcha: %v", err)
		}
		fake.SetCaptcha(false)
		if _, err := e.start("password", fakeedupage.Username, fakeedupage.Password, "not a school!"); err == nil {
			t.Error("a broken school name was taken")
		}
	})

	t.Run("login confirmed in the app", func(t *testing.T) {
		fake.SetTwoFactor(true)
		defer fake.SetTwoFactor(false)
		// No school: login1 finds it, as on edupage.org.
		step, err := e.start("password", fakeedupage.Username, fakeedupage.Password, "")
		if err != nil || step.Type != "display_and_wait" {
			t.Fatalf("no confirmation step: %v %+v", err, step)
		}
		if !strings.Contains(step.Instructions, "Phone") {
			t.Errorf("the step does not name the device: %q", step.Instructions)
		}
		go func() { time.Sleep(time.Second); fake.Confirm() }()
		done, err := e.step(step, nil)
		if err != nil || done.Type != "complete" {
			t.Fatalf("login did not complete: %v %+v", err, done)
		}
		if id, _ := e.state(); id != fakeedupage.School+":"+fakeedupage.Me {
			t.Errorf("login id %q", id)
		}
	})

	dm := ""
	if !until(wait, func() bool { dm = c.roomWhere(isBody("Do you have the homework?")); return dm != "" }) {
		t.Fatal("the DM with Bea never came")
	}
	cyril := ""
	if !until(wait, func() bool { cyril = c.roomWhere(isBody("Trip on Friday")); return cyril != "" }) {
		t.Fatal("Cyril's class message never came")
	}
	school := ""
	if !until(wait, func() bool { school = c.roomWhere(isNotice("Mathematics: 1")); return school != "" }) {
		t.Fatal("the grade never came")
	}
	root := c.find(dm, isBody("Do you have the homework?"))

	t.Run("incoming messages", func(t *testing.T) {
		if root["sender"] != ghost(fakeedupage.Bea) {
			t.Errorf("sender %v", root["sender"])
		}
		var reply map[string]any
		until(wait, func() bool { reply = c.find(dm, isBody("Sending it tonight")); return reply != nil })
		if reply == nil || reply["sender"] != ghost(fakeedupage.Me) {
			t.Fatalf("own reply missing or from the wrong sender: %v", reply)
		}
		if str(reply, "content", "m.relates_to", "m.in_reply_to", "event_id") != root["event_id"] {
			t.Errorf("the reply does not answer its thread: %v", reply["content"])
		}
		if n := count(c.roomEvents(dm), isBody("Sending it tonight")); n != 1 {
			t.Errorf("the reply's helper copy was bridged too (%d)", n)
		}
		trip := c.find(cyril, isBody("Trip on Friday"))
		body := str(trip, "content", "body")
		if !strings.Contains(body, "Prílohy:") || !strings.Contains(body, fake.URL+"/"+fakeedupage.School+"/files/trip.pdf") {
			t.Errorf("attachment link missing: %q", body)
		}
		if str(trip, "content", "sk.karchi.edupage.to") != "7.A" || trip["sender"] != ghost(fakeedupage.Cyril) {
			t.Errorf("class message: %v from %v", trip["content"], trip["sender"])
		}
		if school == dm || school == cyril {
			t.Error("notices share a room with a person")
		}

		// The reply is dated before its thread's first message, which goes to Cyril's room first.
		var form, signed map[string]any
		room := ""
		until(wait, func() bool {
			if room = c.roomWhere(isBody("Is the form signed?")); room != "" {
				form, signed = c.find(room, isBody("Is the form signed?")), c.find(room, isBody("I signed it"))
			}
			return form != nil && signed != nil
		})
		if form == nil || signed == nil || room == dm {
			t.Fatalf("an early reply is not in its thread's room: %v %v", form, signed)
		}
		if str(signed, "content", "m.relates_to", "m.in_reply_to", "event_id") != form["event_id"] {
			t.Errorf("the early reply does not answer its thread: %v", signed["content"])
		}
		var chainRoom, lastRoom string
		until(wait, func() bool {
			chainRoom, lastRoom = c.roomWhere(isBody("Chain start")), c.roomWhere(isBody("Chain link 5"))
			return chainRoom != "" && lastRoom != ""
		})
		if chainRoom == "" || lastRoom != chainRoom {
			t.Errorf("a long chain of early replies left its thread's room: %q %q", chainRoom, lastRoom)
		}
		var phone map[string]any
		until(wait, func() bool { phone = c.find(dm, isBody("Sent from the phone")); return phone != nil })
		if phone == nil || phone["sender"] != ghost(fakeedupage.Me) {
			t.Errorf("a message from the user's Only alias is not the user's: %v", phone)
		}
	})

	t.Run("ghost names", func(t *testing.T) {
		var p struct {
			Name string `json:"displayname"`
		}
		if !until(wait, func() bool {
			return c.call("GET", "/_matrix/client/v3/profile/"+ghost(fakeedupage.Bea), nil, &p) == nil && p.Name == "Bea Teacher"
		}) {
			t.Errorf("Bea's ghost: %+v", p)
		}
		var room struct {
			Name string `json:"name"`
		}
		if err := c.call("GET", "/_matrix/client/v3/rooms/"+school+"/state/m.room.name/", nil, &room); err != nil || room.Name != "EduPage" {
			t.Errorf("notices room name %q (%v)", room.Name, err)
		}
	})

	t.Run("notices", func(t *testing.T) {
		grade := c.find(school, isNotice("Mathematics: 1"))
		if grade["sender"] != ghost(fakeedupage.Bea) || str(grade, "content", "sk.karchi.edupage.kind") != "znamka" ||
			!strings.Contains(str(grade, "content", "body"), "/"+fakeedupage.School+"/znamky/") {
			t.Errorf("grade: %v from %v", grade["content"], grade["sender"])
		}
		var hw map[string]any
		until(wait, func() bool { hw = c.find(school, isNotice("Worksheet")); return hw != nil })
		body := str(hw, "content", "body")
		if !strings.Contains(body, "Read page 12") || !strings.Contains(body, "Termín:") {
			t.Errorf("homework without its material or deadline: %q", body)
		}
		var card map[string]any
		until(wait, func() bool {
			card = c.find(school, func(e map[string]any) bool { return str(e, "content", "msgtype") == "m.image" })
			return card != nil
		})
		if card == nil || str(card, "content", "body") != "card.png" || !strings.HasPrefix(str(card, "content", "url"), "mxc://") {
			t.Errorf("homework file part: %v", card)
		}
		if n := len(fake.Writes("getETestData")); n != 1 {
			t.Errorf("material read %d times", n)
		}

		fake.Add(map[string]any{"typ": "signin", "vlastnik": fakeedupage.Cyril, "vlastnik_meno": "Cyril Teacher", "text": "Ski course",
			"data": map[string]any{"name": "Ski course", "typeName": "Course", "time_from": "2026-12-01 08:00:00", "time_to": "2026-12-05 16:00:00",
				"targetNames": []any{"Week 1"}, "confirmTime": "2026-11-20 10:00:00"}})
		fake.Add(map[string]any{"typ": "confirmation", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "reakcia_na": fake.Root,
			"data": map[string]any{"receipt": "Bea Teacher"}})
		fake.Add(map[string]any{"typ": "pipnutie", "vlastnik": fakeedupage.Me, "text": "Arrived at 7:45"})
		fake.Update(fake.Grade, map[string]any{"text": "Mathematics: 2"})

		var signin, confirm, edit map[string]any
		until(wait, func() bool {
			signin = c.find(school, isNotice("Prihlasovanie: Ski course"))
			confirm = c.find(dm, isNotice("Potvrdené prečítanie: Bea Teacher"))
			edit = c.find(school, func(e map[string]any) bool {
				return str(e, "content", "m.relates_to", "rel_type") == "m.replace" && str(e, "content", "m.relates_to", "event_id") == grade["event_id"]
			})
			return signin != nil && confirm != nil && edit != nil
		})
		if b := str(signin, "content", "body"); !strings.Contains(b, "Zvolené: Week 1") || !strings.Contains(b, "Otvorené 1. 12. 08:00") {
			t.Errorf("sign-up: %q", b)
		}
		if str(confirm, "content", "m.relates_to", "m.in_reply_to", "event_id") != root["event_id"] {
			t.Errorf("confirmation is not a reply to its message: %v", confirm)
		}
		if !strings.Contains(str(edit, "content", "m.new_content", "body"), "Mathematics: 2") {
			t.Errorf("changed grade not an edit: %v", edit)
		}
		if c.roomWhere(isBody("Arrived at 7:45")) != "" {
			t.Error("an arrival came though arrivals are off")
		}

		// A homework file whose download fails comes as a link, then as the file on a later poll.
		fake.FailFile("/files/essay.png", 1)
		fake.AddHomework("Essay", "Write one page", "essay.png", fakeedupage.PNG)
		var link, fixed map[string]any
		until(wait, func() bool {
			link = c.find(school, func(e map[string]any) bool { return strings.HasPrefix(str(e, "content", "body"), "essay.png: ") })
			return link != nil
		})
		if link == nil {
			t.Fatal("the failed homework file left no link")
		}
		until(wait, func() bool {
			fixed = c.find(school, func(e map[string]any) bool {
				return str(e, "content", "m.relates_to", "event_id") == link["event_id"] && str(e, "content", "m.new_content", "msgtype") == "m.image"
			})
			return fixed != nil
		})
		if fixed == nil {
			t.Error("the homework file never came after its download failed once")
		}
	})

	// The first read is the school year; then the reads come back to the newest week as soon as
	// everything is in Matrix, also while new messages keep coming. A refused chat holds nothing back.
	t.Run("reads back only as far as needed", func(t *testing.T) {
		for i := 0; i < 4; i++ {
			text := fmt.Sprintf("Keep coming %d", i)
			fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "user": fakeedupage.Me, "text": text})
			if !until(wait, func() bool { return c.find(dm, isBody(text)) != nil }) {
				t.Fatalf("%q never came", text)
			}
		}
		dates := fake.Dates()
		week := time.Now().In(edupage.Location).AddDate(0, 0, -7).Format(time.DateOnly) // recent_days
		if last := dates[len(dates)-1]; last < week {
			t.Errorf("polls still read back to %s (all reads: %v)", last, dates)
		}
		if room := c.roomWhere(isBody("From a filtered chat")); room != "" {
			t.Error("the portal create filter was bypassed")
		}
	})

	// A homeserver that makes no rooms holds back only the chats that need one.
	t.Run("no new rooms for a while", func(t *testing.T) {
		e.roomsDown.Store(true)
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Gita, "vlastnik_meno": "Gita Teacher", "user": fakeedupage.Me,
			"text": "A first message from Gita", "cas_pridania": time.Now().Add(-time.Minute).In(edupage.Location).Format(time.DateTime)})
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "user": fakeedupage.Me, "text": "Meanwhile in an old chat"})
		if !until(time.Minute, func() bool { return c.find(dm, isBody("Meanwhile in an old chat")) != nil }) {
			t.Error("a chat that has its room waited for one that has none")
		}
		if c.roomWhere(isBody("A first message from Gita")) != "" {
			t.Error("a room was made while the homeserver made none")
		}
		e.roomsDown.Store(false)
		if !until(time.Minute, func() bool { return c.roomWhere(isBody("A first message from Gita")) != "" }) {
			t.Error("the waiting message never came once rooms could be made again")
		}
	})

	// A homeserver away for longer than the cap loses nothing, and everything comes as soon as it is back.
	// Polls are counted by the bridge's checks of the homeserver, so a slow machine only makes it slower.
	polls := func() int { return int(e.versions.Load()) }
	comesOnce := func(t *testing.T, room, text string, back int) {
		if !until(2*time.Minute, func() bool { return c.roomWhere(isBody(text)) != "" }) {
			t.Errorf("%q never came", text)
			return
		}
		if n := polls() - back; n > 5 {
			t.Errorf("%q came %d polls after the homeserver was back", text, n)
		}
		if room == "" {
			return
		}
		n := 0
		for _, ev := range c.roomEvents(room) {
			if isBody(text)(ev) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%q came %d times", text, n)
		}
	}
	t.Run("a homeserver away for long", func(t *testing.T) {
		e.away.Store(true)
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "user": fakeedupage.Me, "text": "While the homeserver was away"})
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Lena, "vlastnik_meno": "Lena Teacher", "user": fakeedupage.Me, "text": "A first message from Lena"})
		start := polls()
		ok := until(3*time.Minute, func() bool { return polls()-start > 13 })
		// An outage longer than recent_days must not leave what came during it behind: the bridge keeps where
		// it began, so the first poll after it reads back that far.
		held := e.pending()
		e.away.Store(false)
		if !ok {
			t.Fatalf("the bridge checked the homeserver %d times in 3 minutes", polls()-start)
		}
		if held.IsZero() || held.After(time.Now().AddDate(0, 0, -7)) {
			t.Errorf("during the outage the next poll reads back to %v, want at least the 7 recent days", held)
		}
		back := polls()
		comesOnce(t, dm, "While the homeserver was away", back)
		comesOnce(t, "", "A first message from Lena", back)
	})

	// A homeserver that answers reads but not writes for longer than the cap: what gave up comes once it writes again.
	t.Run("a homeserver that does not write for long", func(t *testing.T) {
		e.writesAway.Store(true)
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "user": fakeedupage.Me, "text": "While the homeserver wrote nothing"})
		start := polls()
		ok := until(3*time.Minute, func() bool { return polls()-start > 17 })
		e.writesAway.Store(false)
		if !ok {
			t.Fatalf("the bridge checked the homeserver %d times in 3 minutes", polls()-start)
		}
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "user": fakeedupage.Me, "text": "Once it writes again"})
		back := polls()
		comesOnce(t, dm, "Once it writes again", back)
		comesOnce(t, dm, "While the homeserver wrote nothing", back)
	})

	// A save of the login that fails once is made again: the database does not keep an outage's old place.
	t.Run("a save that fails once", func(t *testing.T) {
		e.away.Store(true)
		start := polls()
		until(time.Minute, func() bool { return polls()-start > 2 })
		if e.pending().IsZero() {
			t.Fatal("the outage's place was not saved")
		}
		e.sql("CREATE TRIGGER no_save BEFORE UPDATE ON user_login BEGIN SELECT RAISE(ABORT, 'refused for the test'); END")
		e.away.Store(false)
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "user": fakeedupage.Me, "text": "While saving failed"})
		comesOnce(t, dm, "While saving failed", polls())
		held := polls()
		until(time.Minute, func() bool { return polls()-held > 2 }) // the polls that clear the place, all refused
		fake.TimelineOut(true)                                      // and EduPage does not answer when saving works again
		defer fake.TimelineOut(false)
		e.sql("DROP TRIGGER no_save")
		back := polls()
		if !until(time.Minute, func() bool { return polls()-back > 2 && e.pending().IsZero() }) {
			t.Errorf("after saving works again the database still reads back to %v", e.pending())
		}
	})

	// A homeserver that refuses only the poll's check write is there: messages still come.
	t.Run("a homeserver that refuses the check", func(t *testing.T) {
		e.checkRefused.Store(true)
		defer e.checkRefused.Store(false)
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "user": fakeedupage.Me, "text": "While the check is refused"})
		comesOnce(t, dm, "While the check is refused", polls())
	})

	// Two chats whose rooms keep failing do not keep a new chat from getting its room.
	t.Run("two chats that keep failing", func(t *testing.T) {
		hana, ivo := &atomic.Int32{}, &atomic.Int32{}
		e.failing.Store(strings.ToLower(fakeedupage.Hana), hana)
		e.failing.Store(strings.ToLower(fakeedupage.Ivo), ivo)
		for who, name := range map[string]string{fakeedupage.Hana: "Hana", fakeedupage.Ivo: "Ivo"} {
			fake.Add(map[string]any{"typ": "sprava", "vlastnik": who, "vlastnik_meno": name + " Teacher", "user": fakeedupage.Me,
				"text": "A first message from " + name})
		}
		// The homeserver answers about these two rooms, so it is up: a new chat does not wait for them.
		if !until(time.Minute, func() bool { return hana.Load() >= 2 && ivo.Load() >= 2 }) {
			t.Fatalf("the failing rooms were tried %d and %d times", hana.Load(), ivo.Load())
		}
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Kata, "vlastnik_meno": "Kata Teacher", "user": fakeedupage.Me,
			"text": "A first message from Kata"})
		if !until(time.Minute, func() bool { return c.roomWhere(isBody("A first message from Kata")) != "" }) {
			t.Fatal("a new chat got no room while two others kept failing")
		}
		if n := hana.Load(); n >= 10 {
			t.Errorf("a new chat waited until the failing rooms were tried %d times", n)
		}
		// Past the cap of 12 polls they are tried less often, and two of them failing used to stop all new rooms.
		if !until(2*time.Minute, func() bool { return hana.Load() > 12 && ivo.Load() > 12 }) {
			t.Fatalf("the failing rooms were tried %d and %d times", hana.Load(), ivo.Load())
		}
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Jana, "vlastnik_meno": "Jana Teacher", "user": fakeedupage.Me,
			"text": "A first message from Jana"})
		if !until(30*time.Second, func() bool { return c.roomWhere(isBody("A first message from Jana")) != "" }) {
			t.Error("a new chat got no room while two others kept failing")
		}
		e.failing.Delete(strings.ToLower(fakeedupage.Hana))
		e.failing.Delete(strings.ToLower(fakeedupage.Ivo))
		for _, name := range []string{"Hana", "Ivo"} {
			text := "A first message from " + name
			if !until(time.Minute, func() bool { return c.roomWhere(isBody(text)) != "" }) {
				t.Errorf("%q never came once its room could be made", text)
			}
		}
	})

	t.Run("room features", func(t *testing.T) {
		var f map[string]any
		if err := c.call("GET", "/_matrix/client/v3/rooms/"+dm+"/state/com.beeper.room_features/"+url.PathEscape(server+"/edupage"), nil, &f); err != nil {
			t.Fatal(err)
		}
		if v, _ := f["reply"].(float64); v <= 0 {
			t.Errorf("reply not announced: %v", f["reply"])
		}
		for _, k := range []string{"edit", "delete", "reaction"} {
			if v, _ := f[k].(float64); v > 0 {
				t.Errorf("%s announced, EduPage has none: %v", k, f[k])
			}
		}
		if f["file"] == nil || f["read_receipts"] == true || f["typing_notifications"] == true {
			t.Errorf("files, receipts or typing announced wrongly: %v", f)
		}
		// The notices room refuses everything, so it announces nothing.
		var n map[string]any
		if err := c.call("GET", "/_matrix/client/v3/rooms/"+school+"/state/com.beeper.room_features/"+url.PathEscape(server+"/edupage"), nil, &n); err != nil {
			t.Fatal(err)
		}
		if v, _ := n["reply"].(float64); v > 0 || n["file"] != nil {
			t.Errorf("the notices room announces replies or files: %v", n)
		}
	})

	t.Run("outgoing", func(t *testing.T) {
		c.send(dm, "m.room.message", map[string]any{"msgtype": "m.text", "body": "answer in the thread",
			"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": root["event_id"]}}})
		c.send(dm, "m.room.message", map[string]any{"msgtype": "m.text", "body": "a new message"})
		img := c.upload(fakeedupage.PNG, "dot.png", "image/png")
		c.send(dm, "m.room.message", map[string]any{"msgtype": "m.image", "body": "dot.png", "url": img, "info": map[string]any{"mimetype": "image/png"}})
		if !until(wait, func() bool { return len(fake.Writes("createReply")) == 1 && len(fake.Writes("createItem")) == 2 }) {
			t.Fatalf("sent %d replies, %d messages", len(fake.Writes("createReply")), len(fake.Writes("createItem")))
		}
		reply := fake.Writes("createReply")[0].Form
		if reply.Get("groupid") != strconv.Itoa(fake.Root) || reply.Get("text") != "answer in the thread" {
			t.Errorf("reply %v", reply)
		}
		items := fake.Writes("createItem")
		if items[0].Form.Get("selectedUser") != fakeedupage.Bea || items[0].Form.Get("text") != "a new message" {
			t.Errorf("new message %v", items[0].Form)
		}
		up := fake.Writes("uploadAtt")
		if len(up) != 1 || up[0].Form.Get("name") != "dot.png" || up[0].Form.Get("size") != strconv.Itoa(len(fakeedupage.PNG)) ||
			!strings.Contains(items[1].Form.Get("attachements"), "dot.png") {
			t.Errorf("file: %v %v", up, items[1].Form)
		}
		// Let several polls read the sent messages back; none may come in again.
		time.Sleep(4 * time.Second)
		for _, text := range []string{"answer in the thread", "a new message"} {
			if n := count(c.roomEvents(dm), isBody(text)); n != 1 {
				t.Errorf("%q is in the room %d times", text, n)
			}
		}

		c.send(school, "m.room.message", map[string]any{"msgtype": "m.text", "body": "to nobody"})
		if !until(wait, func() bool {
			return c.find(school, func(e map[string]any) bool {
				return e["type"] == "com.beeper.message_send_status" && strings.HasPrefix(str(e, "content", "status"), "FAIL") &&
					c.find(school, isNotice("not bridged")) != nil
			}) != nil
		}) {
			t.Error("a message to the notices room was not refused")
		}
		if n := len(fake.Writes("createItem")) + len(fake.Writes("createReply")); n != 3 {
			t.Errorf("the refused message went out (%d writes)", n)
		}
	})

	t.Run("teachers and a new DM", func(t *testing.T) {
		var found struct {
			Results []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"results"`
		}
		if err := e.provision("POST", "/v3/search_users", map[string]string{"query": "éva"}, &found); err != nil || len(found.Results) != 1 || found.Results[0].Name != "Eva Teacher" {
			t.Fatalf("search: %v %+v", err, found)
		}
		if err := e.provision("POST", "/v3/search_users", map[string]string{"query": "dora"}, &found); err != nil || len(found.Results) != 0 {
			t.Errorf("a teacher who left is found: %v %+v", err, found)
		}
		var created struct {
			Room string `json:"dm_room_mxid"`
		}
		if err := e.provision("POST", "/v3/create_dm/"+found0(t, e, "eva"), map[string]any{}, &created); err != nil || created.Room == "" {
			t.Fatalf("create DM: %v %+v", err, created)
		}
		if !until(wait, func() bool { return c.joined(created.Room) }) {
			t.Fatal("never joined the new DM")
		}
		c.send(created.Room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "hello Eva"})
		if !until(wait, func() bool {
			items := fake.Writes("createItem")
			return len(items) == 3 && items[2].Form.Get("selectedUser") == fakeedupage.Eva
		}) {
			t.Errorf("the new DM's message did not go to Eva: %v", fake.Writes("createItem"))
		}
	})

	t.Run("a new message to a class and a classmate", func(t *testing.T) {
		var list struct {
			Contacts []struct {
				ID          string   `json:"id"`
				Name        string   `json:"name"`
				Identifiers []string `json:"identifiers"`
			} `json:"contacts"`
		}
		must(t, e.provision("GET", "/v3/contacts", nil, &list))
		got := map[string]string{}
		for _, ct := range list.Contacts {
			got[ct.ID] = ct.Name + " " + strings.Join(ct.Identifiers, " ")
		}
		for id, want := range map[string]string{
			"studtrieda7":    "7.A edupage:StudTrieda7 edupage:Trieda7",
			"studplan31":     "7.A · Mathematics edupage:StudPlan31 edupage:Plan31",
			"studentonly502": "Bo Classmate (7.A) edupage:StudentOnly502 edupage:Student502",
			"ucitel11":       "Bea Teacher edupage:Ucitel11",
		} {
			if got[id] != want {
				t.Errorf("contact %s is %q, want %q", id, got[id], want)
			}
		}
		for _, id := range []string{"studtrieda8", "studentonly503", "rodic601", "ucitel*", "studentonly501"} {
			if _, ok := got[id]; ok {
				t.Errorf("a pupil is offered %s", id)
			}
		}
		before := len(fake.Writes("createItem"))
		if err := e.provision("POST", "/v3/create_group/message", map[string]any{"participants": []string{"studtrieda7", "StudTrieda8"}}, nil); err == nil ||
			!strings.Contains(err.Error(), "404") {
			t.Errorf("another class was taken: %v", err)
		}
		var group struct {
			MXID string `json:"mxid"`
		}
		must(t, e.provision("POST", "/v3/create_group/message", map[string]any{"participants": []string{"Trieda7", "studentonly502"}}, &group))
		if !until(wait, func() bool { return c.joined(group.MXID) }) {
			t.Fatal("never joined the new message's room")
		}
		var name struct {
			Name string `json:"name"`
		}
		if err := c.call("GET", "/_matrix/client/v3/rooms/"+group.MXID+"/state/m.room.name", nil, &name); err != nil || name.Name != "Bo Classmate, 7.A (with parents)" {
			t.Errorf("room name %q %v", name.Name, err)
		}
		// A pupil's message carries no teacher's choices, even when asked for.
		c.send(group.MXID, "m.room.message", map[string]any{"msgtype": "m.text", "body": "to the class and Bo",
			"io.github.gooder24.edupage.options": map[string]any{"important": true, "replies": "none"}})
		if !until(wait, func() bool { return len(fake.Writes("createItem")) == before+1 }) {
			t.Fatalf("the message did not go (%d writes)", len(fake.Writes("createItem"))-before)
		}
		form := fake.Writes("createItem")[before].Form
		if form.Get("selectedUser") != "StudentOnly502;Trieda7" || form.Get("text") != "to the class and Bo" || form.Get("receipt") != "0" ||
			form.Has("repliesDisabled") || form.Has("repliesToAllDisabled") {
			t.Errorf("new message %v", form)
		}
		// Polls read it back into the same room, once.
		time.Sleep(3 * time.Second)
		if n := count(c.roomEvents(group.MXID), isBody("to the class and Bo")); n != 1 {
			t.Errorf("the message is in its room %d times", n)
		}
		if r := c.roomWhere(isBody("to the class and Bo")); r != group.MXID {
			t.Errorf("the message came back in another room %s", r)
		}
		// The same recipients in another order are the same room.
		var again struct {
			MXID string `json:"mxid"`
		}
		must(t, e.provision("POST", "/v3/create_group/message", map[string]any{"participants": []string{"StudentOnly502", "trieda7"}}, &again))
		if again.MXID != group.MXID {
			t.Errorf("the same recipients got another room %s", again.MXID)
		}
		// The room the poll made for an earlier message of Alex's to the class answers in its threads only.
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Me, "vlastnik_meno": "Alex Pupil", "user": fakeedupage.Class,
			"user_meno": "7.A", "text": "my earlier note to the class"})
		class := ""
		if !until(wait, func() bool { class = c.roomWhere(isBody("my earlier note to the class")); return class != "" }) {
			t.Fatal("Alex's message to the class never came")
		}
		if class == group.MXID {
			t.Error("the class's room is the new message's room")
		}
		sent := c.send(class, "m.room.message", map[string]any{"msgtype": "m.text", "body": "to the whole class by mistake"})
		if !until(wait, func() bool {
			return c.find(class, func(e map[string]any) bool {
				return e["type"] == "com.beeper.message_send_status" && str(e, "content", "m.relates_to", "event_id") == sent &&
					strings.HasPrefix(str(e, "content", "status"), "FAIL")
			}) != nil
		}) {
			t.Error("a plain message in a class's room was not refused")
		}
		if n := len(fake.Writes("createItem")); n != before+1 {
			t.Errorf("the refused message went out (%d writes)", n-before)
		}

		// Bo's own messages and a chat started from the contact list are one chat; Bo with the parents is a
		// new message's room.
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": "Student502", "vlastnik_meno": "Bo Classmate", "user": fakeedupage.Me,
			"text": "Bo asks about the trip"})
		bo := ""
		if !until(wait, func() bool { bo = c.roomWhere(isBody("Bo asks about the trip")); return bo != "" }) {
			t.Fatal("Bo's message never came")
		}
		var dmBo, withParents struct {
			Room string `json:"dm_room_mxid"`
		}
		must(t, e.provision("POST", "/v3/create_dm/studentonly502", map[string]any{}, &dmBo))
		must(t, e.provision("POST", "/v3/create_dm/edupage:Student502", map[string]any{}, &withParents))
		// A pupil's ghost in a new message is the pupil alone, never with the parents.
		var byGhost struct {
			MXID string `json:"mxid"`
		}
		must(t, e.provision("POST", "/v3/create_group/message", map[string]any{"participants": []string{ghost("Student502")}}, &byGhost))
		if byGhost.MXID != bo {
			t.Errorf("Bo's ghost made the room %s, not Bo's chat %s", byGhost.MXID, bo)
		}
		if dmBo.Room != bo || withParents.Room == bo || withParents.Room == "" {
			t.Errorf("Bo's chat %s, from the contact list %s, with the parents %s", bo, dmBo.Room, withParents.Room)
		}
		if !until(wait, func() bool { return c.joined(withParents.Room) }) {
			t.Fatal("never joined the room for Bo with the parents")
		}
		n := len(fake.Writes("createItem"))
		c.send(bo, "m.room.message", map[string]any{"msgtype": "m.text", "body": "only to Bo"})
		c.send(withParents.Room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "to Bo and the parents"})
		if !until(wait, func() bool { return len(fake.Writes("createItem")) == n+2 }) {
			t.Fatalf("the messages to Bo did not go: %v", fake.Writes("createItem")[n:])
		}
		for _, w := range fake.Writes("createItem")[n:] {
			if want := map[string]string{"only to Bo": "StudentOnly502", "to Bo and the parents": "Student502"}[w.Form.Get("text")]; w.Form.Get("selectedUser") != want {
				t.Errorf("%q went to %s, want %s", w.Form.Get("text"), w.Form.Get("selectedUser"), want)
			}
		}
		before += 2

		// Signed in again as a teacher, the same room's message carries the teacher's choices.
		fake.SetUser(fakeedupage.Cyril)
		fake.Expire()
		defer func() { fake.SetUser(""); fake.Expire() }()
		c.send(group.MXID, "m.room.message", map[string]any{"msgtype": "m.text", "body": "important, answer only me",
			"io.github.gooder24.edupage.options": map[string]any{"important": true, "replies": "author"}})
		if !until(wait, func() bool { return len(fake.Writes("createItem")) == before+2 }) {
			t.Fatalf("the teacher's message did not go: %v", fake.Writes("createItem")[before:])
		}
		form = fake.Writes("createItem")[before+1].Form
		if form.Get("selectedUser") != "StudentOnly502;Trieda7" || form.Get("receipt") != "1" || form.Get("repliesDisabled") != "0" ||
			form.Get("repliesToAllDisabled") != "1" {
			t.Errorf("teacher's message %v", form)
		}

		// Signed in as a parent, who may write only to teachers, the room's next message stops before its file goes up.
		fake.SetUser("Rodic601")
		fake.Expire()
		up := len(fake.Writes("uploadAtt"))
		img := c.upload(fakeedupage.PNG, "dot.png", "image/png")
		sent = c.send(group.MXID, "m.room.message", map[string]any{"msgtype": "m.image", "body": "dot.png", "url": img, "info": map[string]any{"mimetype": "image/png"}})
		if !until(wait, func() bool {
			return c.find(group.MXID, func(e map[string]any) bool {
				return e["type"] == "com.beeper.message_send_status" && str(e, "content", "m.relates_to", "event_id") == sent &&
					strings.HasPrefix(str(e, "content", "status"), "FAIL")
			}) != nil
		}) {
			t.Error("a message to recipients the account no longer offers was not refused")
		}
		if len(fake.Writes("createItem")) != before+2 || len(fake.Writes("uploadAtt")) != up {
			t.Errorf("the refused message wrote to EduPage: %v %v", fake.Writes("createItem")[before+2:], fake.Writes("uploadAtt")[up:])
		}
	})

	t.Run("expired session and changed password", func(t *testing.T) {
		fake.Leave(fakeedupage.Eva)
		fake.Expire()
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "user": fakeedupage.Me, "text": "after the expiry"})
		if !until(wait, func() bool { return c.roomWhere(isBody("after the expiry")) != "" }) {
			t.Error("no new sign-in after the session expired")
		}
		var found struct {
			Results []struct{} `json:"results"`
		}
		if !until(wait, func() bool {
			return e.provision("POST", "/v3/search_users", map[string]string{"query": "eva"}, &found) == nil && len(found.Results) == 0
		}) {
			t.Errorf("a teacher who left during the login is still found: %d", len(found.Results))
		}
		// EduPage refuses the good password once: the bridge says it is away and comes back by itself.
		fake.SetPassword("changed")
		fake.Expire()
		if !until(wait, func() bool { _, s := e.state(); return s != "CONNECTED" }) {
			t.Error("a refused sign-in was not reported")
		}
		if _, s := e.state(); s != "TRANSIENT_DISCONNECT" {
			t.Errorf("state after one refusal: %s", s)
		}
		fake.SetPassword(fakeedupage.Password)
		if !until(wait, func() bool { _, s := e.state(); return s == "CONNECTED" }) {
			id, s := e.state()
			t.Errorf("the bridge did not come back after one refusal: %s %s", id, s)
		}
		fake.SetPassword("changed")
		fake.Expire()
		if !until(wait, func() bool { _, s := e.state(); return s == "BAD_CREDENTIALS" }) {
			id, s := e.state()
			t.Errorf("state after the password changed: %s %s", id, s)
		}
	})

	t.Run("login with a mailed code", func(t *testing.T) {
		fake.SetPassword(fakeedupage.Password)
		fake.SetTwoFactor(true)
		defer fake.SetTwoFactor(false)
		step, err := e.start("password_code", fakeedupage.Username, fakeedupage.Password, fakeedupage.School)
		if err != nil || step.Type != "user_input" || len(fake.Writes("sendEmail")) != 1 {
			t.Fatalf("no code step: %v %+v", err, step)
		}
		if _, err = e.step(step, map[string]string{"code": "111111"}); err == nil {
			t.Error("a wrong code was taken")
		}
		step, err = e.start("password_code", fakeedupage.Username, fakeedupage.Password, fakeedupage.School)
		if err != nil {
			t.Fatal(err)
		}
		done, err := e.step(step, map[string]string{"code": fakeedupage.Code})
		if err != nil || done.Type != "complete" {
			t.Fatalf("login did not complete: %v %+v", err, done)
		}
		if !until(wait, func() bool { _, s := e.state(); return s == "CONNECTED" }) {
			id, s := e.state()
			t.Errorf("state after signing in again: %s %s", id, s)
		}
		fake.Add(map[string]any{"typ": "sprava", "vlastnik": fakeedupage.Bea, "vlastnik_meno": "Bea Teacher", "user": fakeedupage.Me, "text": "welcome back"})
		if !until(wait, func() bool { return c.find(dm, isBody("welcome back")) != nil }) {
			t.Error("the same DM did not continue after signing in again")
		}
	})
}

func found0(t *testing.T, e *env, query string) string {
	var found struct {
		Results []struct {
			ID string `json:"id"`
		} `json:"results"`
	}
	if err := e.provision("POST", "/v3/search_users", map[string]string{"query": query}, &found); err != nil || len(found.Results) == 0 {
		t.Fatalf("search %q: %v", query, err)
	}
	return found.Results[0].ID
}

func (c *mx) joined(room string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.events[room]
	return ok
}
