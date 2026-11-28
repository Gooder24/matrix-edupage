package e2e

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/Gooder24/matrix-edupage/internal/fakeedupage"
)

// pythonRoom is the room Weft's Python bridge made, with what it had bridged, and its state on disk.
type pythonRoom struct {
	room, root, reply, grade string
}

// asUser calls the homeserver as an appservice user.
func asUser(b *boot, user, method, path string, body, out any) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	c := &mx{t: b.c.t, base: b.hs, token: b.asToken}
	return c.call(method, path+sep+"user_id="+url.QueryEscape(user), body, out)
}

// makePython plays Weft's Python bridge: its room with Bea's message, the user's reply and a grade, and
// its state directory, then runs weft-import on the bridge's database.
func makePython(t *testing.T, b *boot) *pythonRoom {
	bot, bea, school := "@edupagebot:"+server, ghost(fakeedupage.Bea), ghost("school")
	for _, g := range []string{bea, school} {
		local := strings.TrimPrefix(strings.Split(g, ":")[0], "@")
		must(t, asUser(b, bot, "POST", "/_matrix/client/v3/register", map[string]any{"type": "m.login.application_service", "username": local}, nil))
	}
	var created struct {
		RoomID string `json:"room_id"`
	}
	must(t, asUser(b, bot, "POST", "/_matrix/client/v3/createRoom", map[string]any{"preset": "private_chat", "name": "EduPage",
		"invite": []string{b.c.userID, bea, school}}, &created))
	p := &pythonRoom{room: created.RoomID}
	for _, g := range []string{bea, school} {
		must(t, asUser(b, g, "POST", "/_matrix/client/v3/join/"+url.PathEscape(p.room), map[string]any{}, nil))
	}
	must(t, b.c.call("POST", "/_matrix/client/v3/join/"+url.PathEscape(p.room), map[string]any{}, nil))
	send := func(user string, content map[string]any) string {
		var out struct {
			EventID string `json:"event_id"`
		}
		path := fmt.Sprintf("/_matrix/client/v3/rooms/%s/send/m.room.message/py%d", url.PathEscape(p.room), len(content)+len(user)+len(fmt.Sprint(content)))
		if user == b.c.userID {
			must(t, b.c.call("PUT", path, content, &out))
		} else {
			must(t, asUser(b, user, "PUT", path, content, &out))
		}
		return out.EventID
	}
	fake := b.fake
	p.root = send(bea, map[string]any{"msgtype": "m.text", "body": "Do you have the homework?", "sk.karchi.edupage": fake.Root, "sk.karchi.edupage.to": "Alex Pupil"})
	p.reply = send(b.c.userID, map[string]any{"msgtype": "m.text", "body": "Sending it tonight", "sk.karchi.edupage": fake.Root + 1,
		"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": p.root}}})
	p.grade = send(school, map[string]any{"msgtype": "m.notice", "body": "Mathematics: 1", "sk.karchi.edupage": fake.Grade, "sk.karchi.edupage.kind": "znamka"})

	state := filepath.Join(b.bin, "python-state")
	must(t, os.MkdirAll(state, 0o700))
	acct, _ := json.Marshal(map[string]any{"login_id": fakeedupage.School + ":" + fakeedupage.Me, "school": fakeedupage.School,
		"school_hint": fakeedupage.School, "username": fakeedupage.Username, "password": fakeedupage.Password, "session": "",
		"user_id": fakeedupage.Me, "name": "Alex Pupil", "backfilled": true})
	must(t, os.WriteFile(filepath.Join(state, "account.json"), acct, 0o600))
	db, err := sql.Open("sqlite3", filepath.Join(state, "edupage.db"))
	must(t, err)
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE items (id INTEGER PRIMARY KEY, root INTEGER NOT NULL, event_id TEXT NOT NULL)`,
		`CREATE TABLE notices (id INTEGER PRIMARY KEY, event_id TEXT NOT NULL)`,
		`CREATE TABLE raw (id INTEGER PRIMARY KEY, typ TEXT NOT NULL, ts INTEGER NOT NULL, item TEXT NOT NULL)`,
		`CREATE TABLE ghosts (mxid TEXT PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE attachments (url TEXT PRIMARY KEY, file TEXT NOT NULL)`,
		`CREATE TABLE unnamed (event_id TEXT PRIMARY KEY, root INTEGER, text TEXT NOT NULL, since TEXT NOT NULL)`,
		`CREATE TABLE unsure (event_id TEXT PRIMARY KEY, room_id TEXT NOT NULL, at TEXT NOT NULL, notice TEXT NOT NULL DEFAULT '')`,
	} {
		_, err = db.Exec(q)
		must(t, err)
	}
	run := func(q string, args ...any) {
		t.Helper()
		_, err := db.Exec(q, args...)
		must(t, err)
	}
	run(`INSERT INTO kv VALUES ('school_room', ?), ('timetable_notice', '[]')`, p.room)
	run(`INSERT INTO ghosts VALUES (?, 'Bea Teacher'), (?, 'EduPage')`, bea, school)
	run(`INSERT INTO items VALUES (?, ?, ?), (?, ?, ?)`, fake.Root, fake.Root, p.root, fake.Root+1, fake.Root, p.reply)
	run(`INSERT INTO notices VALUES (?, ?)`, fake.Grade, p.grade)
	for _, id := range []int{fake.Root, fake.Root + 1, fake.Grade} {
		it := fake.Item(id)
		raw, _ := json.Marshal(it)
		run(`INSERT INTO raw VALUES (?, ?, 0, ?)`, id, it["typ"], string(raw))
	}
	tool := filepath.Join(b.bin, "weft-import")
	build := exec.Command("go", "build", "-o", tool, "../../cmd/weft-import")
	build.Stderr = os.Stderr
	must(t, build.Run())
	out, err := exec.Command(tool, "-db", b.db, "-state", state, "-user", b.c.userID).CombinedOutput()
	if err != nil {
		t.Fatalf("weft-import: %v %s", err, out)
	}
	if !strings.Contains(string(out), "messages:2") || !strings.Contains(string(out), "notices:1") {
		t.Errorf("weft-import said %s", out)
	}
	return p
}

// TestWeftImport takes over a room of Weft's Python bridge: nothing in it is posted again or edited, a
// change and a new message come into it, and Weft's sends from it go out.
func TestWeftImport(t *testing.T) {
	stubs := &weftStubs{}
	cal, tt := stubs.calendar(), stubs.timetable()
	defer cal.Close()
	defer tt.Close()
	var py *pythonRoom
	e := setupWith(t, "1s", fmt.Sprintf("        enabled: true\n        calendar_url: %s\n        timetable_url: %s\n        timetable_token: tt-secret\n", cal.URL, tt.URL),
		func(b *boot) { py = makePython(t, b) })
	c, fake := e.c, e.fake
	if !until(wait, func() bool { return c.find(py.room, isBody("Trip on Friday")) != nil }) {
		t.Fatal("the taken-over login did not poll into the old room")
	}
	if id, state := e.state(); id != fakeedupage.School+":"+fakeedupage.Me || state != "CONNECTED" {
		t.Errorf("login %q %q", id, state)
	}
	if r := c.roomWhere(isBody("Trip on Friday")); r != py.room {
		t.Errorf("a new room %s", r)
	}
	if !until(wait, func() bool { return c.accountData("sk.karchi.edupage.grades") != nil }) {
		t.Error("no grade book")
	}
	for _, text := range []string{"Do you have the homework?", "Sending it tonight", "Mathematics: 1"} {
		if n := count(c.roomEvents(py.room), isBody(text)); n != 1 {
			t.Errorf("%q is in the room %d times", text, n)
		}
	}
	if c.find(py.room, func(evt map[string]any) bool { return str(evt, "content", "m.relates_to", "rel_type") == "m.replace" }) != nil {
		t.Error("a taken-over event was edited")
	}
	fake.Update(fake.Grade, map[string]any{"text": "Mathematics: 2"})
	var edit map[string]any
	if !until(wait, func() bool {
		edit = c.find(py.room, func(evt map[string]any) bool { return str(evt, "content", "m.relates_to", "event_id") == py.grade })
		return edit != nil
	}) {
		t.Fatal("the change of a taken-over notice never came")
	}
	if edit["sender"] != ghost("school") || !strings.Contains(str(edit, "content", "m.new_content", "body"), "Mathematics: 2") {
		t.Errorf("edit %v", edit)
	}
	answer := c.send(py.room, "m.room.message", map[string]any{"msgtype": "m.text", "body": "One more thing",
		"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": py.root}}})
	if !until(wait, func() bool { return statusOf(c, py.room, answer) == "SUCCESS" }) {
		t.Fatalf("a reply in a taken-over thread: %q", statusOf(c, py.room, answer))
	}
	replies := fake.Writes("createReply")
	if len(replies) != 1 || replies[0].Form.Get("groupid") != fmt.Sprint(fake.Root) {
		t.Errorf("reply %v", replies)
	}
}
