package connector

// Weft's mode (network.weft.enabled): the bridge Weft (github.com/Gooder24/weft) runs, with the Matrix
// contract of Weft's earlier Python bridge. All of EduPage is one room "EduPage": messages as threads
// (sk.karchi.edupage = the item id, replies answer the thread's first message), notices with their files in
// one event, a message from Weft says whom it goes to in content keys. Besides the room it keeps Weft's
// account data (grades, teacher colours, school facts, reply audiences), the calendar "Testy" and asks the
// timetable backend to read EduPage again after a substitution notice.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

// Content keys and account data types of Weft's mode.
const (
	keyMark       = "sk.karchi.edupage"            // the item id on every bridged message and notice; 0 on the bot's own
	keyFiles      = "sk.karchi.edupage.files"      // [{name, url, mimetype, size, w, h}]: a notice's files, a message's attachments
	keyRecipient  = "sk.karchi.edupage.recipient"  // a new message from Weft: the ghost of the person it goes to
	keyRecipients = "sk.karchi.edupage.recipients" // or EduPage's ids of its recipients
	keyOptions    = "sk.karchi.edupage.options"    // a teacher's choices, {important, replies}
	keyReplyTo    = "sk.karchi.edupage.reply_to"   // "all": a reply goes to everyone the thread went to

	typePrefs   = "sk.karchi.edupage.prefs"   // {arrivals, meals}: the optional notices the user wants
	typeRules   = "sk.karchi.edupage.rules"   // the user's word on subjects ({subjects: {id: bool}})
	typeGrades  = "sk.karchi.edupage.grades"  // the grade book
	typePeople  = "sk.karchi.edupage.people"  // {colors: {ghost: colour}, me: name}
	typeFacts   = "sk.karchi.edupage.facts"   // schoolFacts
	typeReplies = "sk.karchi.edupage.replies" // {first message's event: all | author}
	typeRead    = "sk.karchi.edupage.read"    // {messages: [event]}: what the user confirmed reading, anywhere

	gradesEvery    = 30 * time.Minute
	timetableTries = 3   // asks per substitution notice; after that the backend's own rounds bring it in
	timetableKeep  = 500 // handled notices remembered
)

func (ec *EduPageConnector) weft() bool { return ec.Config.Weft.Enabled }

// weftState is what Weft's mode keeps between polls; only the poll goroutine touches it, except nudgeMu.
type weftState struct {
	prefs      map[string]bool
	gradesAt   time.Time
	gradeMarks map[string]bool
	written    map[string]string // account data type → the JSON last written
	facts      *schoolFacts
	nudgeMu    sync.Mutex
	nudgeBusy  bool
}

// The bridge's own tables, for both modes: sends whose outcome is not known yet, the items read from
// EduPage, small values and copied message attachments.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS edupage_pending (
		event_id TEXT PRIMARY KEY, login TEXT NOT NULL, portal TEXT NOT NULL, room TEXT NOT NULL, root BIGINT NOT NULL,
		text TEXT NOT NULL, since TEXT NOT NULL, at BIGINT NOT NULL, acked BOOLEAN NOT NULL DEFAULT false,
		notice TEXT NOT NULL DEFAULT '')`,
	`CREATE TABLE IF NOT EXISTS edupage_raw (login TEXT NOT NULL, id TEXT NOT NULL, typ TEXT NOT NULL, item TEXT NOT NULL,
		PRIMARY KEY (login, id))`,
	`CREATE TABLE IF NOT EXISTS edupage_kv (login TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY (login, key))`,
	`CREATE TABLE IF NOT EXISTS edupage_attachment (login TEXT NOT NULL, url TEXT NOT NULL, file TEXT NOT NULL, PRIMARY KEY (login, url))`,
}

func makeTables(ctx context.Context, db *database.Database) error {
	for _, q := range schema {
		if _, err := db.Exec(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func (ec *EduPageClient) login() string { return string(ec.UserLogin.ID) }

// kv reads a value kept for this login into out; false when there is none.
func (ec *EduPageClient) kv(ctx context.Context, key string, out any) bool {
	var raw string
	err := ec.Main.Bridge.DB.QueryRow(ctx, `SELECT value FROM edupage_kv WHERE login=$1 AND key=$2`, ec.login(), key).Scan(&raw)
	return err == nil && json.Unmarshal([]byte(raw), out) == nil
}

func (ec *EduPageClient) setKV(ctx context.Context, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = ec.Main.Bridge.DB.Exec(ctx, `INSERT INTO edupage_kv (login, key, value) VALUES ($1, $2, $3)
		ON CONFLICT (login, key) DO UPDATE SET value=excluded.value`, ec.login(), key, string(raw))
	return err
}

// keepRaw stores the items as read, for Weft's facts, the calendar, reply audiences and attachments.
func (ec *EduPageClient) keepRaw(ctx context.Context, items []edupage.Item) error {
	return ec.Main.Bridge.DB.DoTxn(ctx, nil, func(ctx context.Context) error {
		for i := range items {
			it := &items[i]
			if !reNumeric.MatchString(string(it.ID)) {
				continue
			}
			raw, err := json.Marshal(it)
			if err != nil {
				return err
			}
			if _, err = ec.Main.Bridge.DB.Exec(ctx, `INSERT INTO edupage_raw (login, id, typ, item) VALUES ($1, $2, $3, $4)
				ON CONFLICT (login, id) DO UPDATE SET typ=excluded.typ, item=excluded.item`,
				ec.login(), string(it.ID), string(it.Type), string(raw)); err != nil {
				return err
			}
		}
		return nil
	})
}

// rawItems are the kept items of these types (all with none).
func (ec *EduPageClient) rawItems(ctx context.Context, types ...string) ([]edupage.Item, error) {
	rows, err := ec.Main.Bridge.DB.Query(ctx, `SELECT typ, item FROM edupage_raw WHERE login=$1`, ec.login())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []edupage.Item
	for rows.Next() {
		var typ, raw string
		if err = rows.Scan(&typ, &raw); err != nil {
			return nil, err
		}
		if len(types) > 0 && !contains(types, typ) {
			continue
		}
		var it edupage.Item
		if json.Unmarshal([]byte(raw), &it) == nil {
			out = append(out, it)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID.Int() < out[j].ID.Int() })
	return out, rows.Err()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// rawItem is one kept item, or nil.
func (ec *EduPageClient) rawItem(ctx context.Context, id int64) *edupage.Item {
	var raw string
	if ec.Main.Bridge.DB.QueryRow(ctx, `SELECT item FROM edupage_raw WHERE login=$1 AND id=$2`, ec.login(), fmt.Sprint(id)).Scan(&raw) != nil {
		return nil
	}
	var it edupage.Item
	if json.Unmarshal([]byte(raw), &it) != nil {
		return nil
	}
	return &it
}

var errNoPuppet = errors.New("the user has no double puppet: Weft's mode needs double_puppet.secrets")

// puppet is the user's own Matrix client (the double puppet), for account data and the calendar.
func (ec *EduPageClient) puppet(ctx context.Context) (*appservice.IntentAPI, error) {
	if as, ok := ec.UserLogin.User.DoublePuppet(ctx).(*matrix.ASIntent); ok && as != nil {
		return as.Matrix(), nil
	}
	return nil, errNoPuppet
}

// account is the user's account data of this type, nil when there is none or it cannot be read.
func (ec *EduPageClient) account(ctx context.Context, typ string) map[string]any {
	mx, err := ec.puppet(ctx)
	if err != nil {
		return nil
	}
	var out map[string]any
	if mx.GetAccountData(ctx, typ, &out) != nil {
		return nil
	}
	return out
}

// putAccount writes account data when it changed since the bridge last wrote it.
func (ec *EduPageClient) putAccount(ctx context.Context, typ string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if ec.wft.written[typ] == string(raw) {
		return nil
	}
	mx, err := ec.puppet(ctx)
	if err != nil {
		return err
	}
	if err = mx.SetAccountData(ctx, typ, json.RawMessage(raw)); err != nil {
		return err
	}
	if ec.wft.written == nil {
		ec.wft.written = map[string]string{}
	}
	ec.wft.written[typ] = string(raw)
	return nil
}

// readPrefs reads which optional notices the user wants, once a poll; unreadable keeps the last.
func (ec *EduPageClient) readPrefs(ctx context.Context) {
	raw := ec.account(ctx, typePrefs)
	if raw == nil && ec.wft.prefs != nil {
		mx, err := ec.puppet(ctx)
		var none map[string]any
		if err != nil || !errors.Is(mx.GetAccountData(ctx, typePrefs, &none), mautrix.MNotFound) {
			return
		}
	}
	prefs := map[string]bool{}
	for _, k := range []string{"arrivals", "meals"} {
		b, _ := raw[k].(bool)
		prefs[k] = b
	}
	ec.wft.prefs = prefs
}

// ghostMXID is a ghost's Matrix ID.
func (ec *EduPageClient) ghostMXID(id networkid.UserID) string {
	return string(ec.Main.Bridge.Matrix.FormatGhostMXID(id))
}

var reTeacherOwner = regexp.MustCompile(`^Ucitel(?:Only)?(\d+)$`)

// weftAfterPoll writes what Weft reads besides the room; nothing here stops the messages.
func (ec *EduPageClient) weftAfterPoll(ctx context.Context, edu *edupage.Client, items []edupage.Item) {
	log := ec.UserLogin.Log
	if err := ec.writeReplies(ctx); err != nil {
		log.Warn().Err(err).Msg("Failed to write the reply audiences")
	}
	marks := map[string]bool{}
	for i := range items {
		if items[i].Type == "znamka" {
			marks[string(items[i].ID)] = true
		}
	}
	if ec.wft.gradeMarks != nil {
		for m := range marks {
			if !ec.wft.gradeMarks[m] {
				ec.wft.gradesAt = time.Time{} // a new grade shows in Weft now, not up to half an hour later
				break
			}
		}
	}
	ec.wft.gradeMarks = marks
	if time.Since(ec.wft.gradesAt) >= gradesEvery {
		ec.wft.gradesAt = time.Now()
		ec.syncGrades(ctx, edu)
	}
	ec.confirmReads(ctx, edu)
	if err := ec.writeRead(ctx); err != nil {
		log.Warn().Err(err).Msg("Failed to write which messages the user confirmed reading")
	}
	if n, err := ec.syncTests(ctx, edu); err != nil {
		log.Warn().Err(err).Msg("Failed to bring the calendar Testy up to date")
	} else if n > 0 {
		log.Info().Int("changes", n).Msg("Calendar Testy brought up to date")
	}
}

// writeReplies: sk.karchi.edupage.replies, every thread's first message whose replies Weft asks about.
func (ec *EduPageClient) writeReplies(ctx context.Context) error {
	userID := ec.userID()
	rows, err := ec.Main.Bridge.DB.Query(ctx, `SELECT m.mxid, r.item FROM edupage_raw r
		JOIN message m ON m.bridge_id=$1 AND m.room_receiver=$2 AND m.id=r.id AND m.part_id=''
		WHERE r.login=$2 AND r.typ='sprava'`, ec.Main.Bridge.ID, ec.login())
	if err != nil {
		return err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var mxid, raw string
		if err = rows.Scan(&mxid, &raw); err != nil {
			return err
		}
		var it edupage.Item
		if json.Unmarshal([]byte(raw), &it) != nil || it.ReplyTo.Int() != 0 {
			continue
		}
		if a := edupage.ReplyAudience(&it, userID); a != "" {
			out[mxid] = a
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return ec.putAccount(ctx, typeReplies, out)
}

func (ec *EduPageClient) userID() string {
	m := ec.meta()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.UserID
}

// syncGrades writes the grade book, the teachers' colours and the school facts.
func (ec *EduPageClient) syncGrades(ctx context.Context, edu *edupage.Client) {
	log := ec.UserLogin.Log
	raw, err := ec.rawItems(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to read the kept items")
		return
	}
	teachers := map[string]bool{}
	for i := range raw {
		if m := reTeacherOwner.FindStringSubmatch(string(raw[i].Owner)); m != nil {
			teachers[m[1]] = true
		}
	}
	nums := make([]string, 0, len(teachers))
	for t := range teachers {
		nums = append(nums, t)
	}
	sort.Strings(nums)
	var colors map[string]string
	err = ec.withSession(ctx, func(c *edupage.Client) (err error) {
		colors, err = c.TeacherColors(ctx, nums)
		return err
	})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to read the teachers' colours")
	} else {
		byGhost := map[string]string{}
		for num, col := range colors {
			byGhost[ec.ghostMXID(networkid.UserID("ucitel"+num))] = col
		}
		if err = ec.putAccount(ctx, typePeople, map[string]any{"colors": byGhost, "me": edu.MyName()}); err != nil {
			log.Warn().Err(err).Msg("Failed to write the teachers' colours")
		}
	}
	var book *edupage.GradeBook
	err = ec.withSession(ctx, func(c *edupage.Client) (err error) {
		book, err = c.GradeBook(ctx)
		return err
	})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to read the grade book")
		return
	}
	if err = ec.putAccount(ctx, typeGrades, book); err != nil {
		log.Warn().Err(err).Msg("Failed to write the grade book")
	}
	var lessons []edupage.Lesson
	err = ec.withSession(ctx, func(c *edupage.Client) (err error) {
		lessons, err = c.MyLessons(ctx, time.Now().In(edupage.Location))
		return err
	})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to read the own timetable")
		lessons = nil
	}
	calendar := map[string]bool{}
	if doc, err := ec.calendarDoc(ctx); err == nil {
		calendar = calendarSubjects(doc)
	} else if !errors.Is(err, errNoCalendar) {
		log.Warn().Err(err).Msg("Failed to read the timetable calendar")
	}
	var learnedList []string
	ec.kv(ctx, "timetable_subjects", &learnedList)
	learned := map[string]bool{}
	for _, s := range learnedList {
		learned[s] = true
	}
	if len(lessons) > 0 {
		for _, l := range lessons {
			learned[l.Subject] = true
		}
		learnedList = learnedList[:0]
		for s := range learned {
			learnedList = append(learnedList, s)
		}
		sort.Strings(learnedList)
		_ = ec.setKV(ctx, "timetable_subjects", learnedList)
	}
	facts := factsOf(book, peopleOf(edu.Data, edu.UserID()), lessons, calendar, learned, raw)
	ec.wft.facts = facts
	if err = ec.putAccount(ctx, typeFacts, facts); err != nil {
		log.Warn().Err(err).Msg("Failed to write the school facts")
	}
}

var errNoCalendar = errors.New("weft.calendar_url is not set")

// calendarCall is Weft's calendar service as the user, with the double puppet's token.
func (ec *EduPageClient) calendarCall(ctx context.Context, method, what string, body, out any) error {
	base := strings.TrimRight(ec.Main.Config.Weft.CalendarURL, "/")
	if base == "" {
		return errNoCalendar
	}
	token, err := ec.puppetToken()
	if err != nil {
		return err
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+"/_calendar/"+what+"?user_id="+url.QueryEscape(string(ec.UserLogin.UserMXID)), reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the calendar answered %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// puppetToken is the double puppet's appservice token for the user's server ("as_token:…" in
// double_puppet.secrets): the calendar takes it like the homeserver does.
func (ec *EduPageClient) puppetToken() (string, error) {
	mc, ok := ec.Main.Bridge.Matrix.(*matrix.Connector)
	if !ok {
		return "", errNoPuppet
	}
	_, server, _ := strings.Cut(string(ec.UserLogin.UserMXID), ":")
	token, ok := strings.CutPrefix(mc.Config.DoublePuppet.Secrets[server], "as_token:")
	if !ok || token == "" {
		return "", errNoPuppet
	}
	return token, nil
}

func (ec *EduPageClient) calendarDoc(ctx context.Context) (*calendarDoc, error) {
	var answer struct {
		Doc calendarDoc `json:"doc"`
	}
	if err := ec.calendarCall(ctx, http.MethodGet, "doc", nil, &answer); err != nil {
		return nil, err
	}
	return &answer.Doc, nil
}

// syncTests brings the calendar Testy in line with the tests among the kept items; how many ops it sent.
func (ec *EduPageClient) syncTests(ctx context.Context, edu *edupage.Client) (int, error) {
	if ec.Main.Config.Weft.CalendarURL == "" {
		return 0, nil
	}
	items, err := ec.rawItems(ctx, "homework", "event")
	if err != nil {
		return 0, err
	}
	state := map[string]testRecord{}
	ec.kv(ctx, "tests_calendar", &state)
	doc, err := ec.calendarDoc(ctx)
	if err != nil {
		return 0, err
	}
	people := peopleOf(edu.Data, edu.UserID())
	if ec.wft.facts != nil {
		people.Groups = ec.wft.facts.Groups
	}
	ops, record, err := planTests(items, people, doc, state, time.Now().In(edupage.Location), mineSubjects(ec.wft.facts, ec.account(ctx, typeRules)))
	if err != nil {
		return 0, err
	}
	if len(ops) > 0 {
		var answer map[string]any
		if err = ec.calendarCall(ctx, http.MethodPost, "ops", map[string]any{"ops": ops}, &answer); err != nil {
			return 0, err
		}
	}
	return len(ops), ec.setKV(ctx, "tests_calendar", record)
}

// nudgeTimetable asks the timetable backend to read EduPage again, once per new substitution or school event
// notice (at most timetableTries times each). The first poll only remembers what is there.
func (ec *EduPageClient) nudgeTimetable(ctx context.Context, items []edupage.Item) {
	cfg := ec.Main.Config.Weft
	if cfg.TimetableURL == "" {
		return
	}
	ec.wft.nudgeMu.Lock()
	defer ec.wft.nudgeMu.Unlock()
	notices := timetableNotices(items)
	var handledList []string
	if !ec.kv(ctx, "timetable_notice", &handledList) {
		ec.storeHandled(ctx, notices)
		return
	}
	handled := map[string]bool{}
	for _, n := range handledList {
		handled[n] = true
	}
	var fresh []string
	for n := range notices {
		if !handled[n] {
			fresh = append(fresh, n)
		}
	}
	if len(fresh) == 0 || ec.wft.nudgeBusy {
		return
	}
	tries := map[string]int{}
	ec.kv(ctx, "timetable_tries", &tries)
	for n := range tries {
		if handled[n] {
			delete(tries, n)
		}
	}
	due := false
	for _, n := range fresh {
		due = due || tries[n] < timetableTries
		tries[n]++
	}
	if !due {
		return
	}
	if len(tries) > timetableKeep {
		tries = newest(tries, timetableKeep)
	}
	_ = ec.setKV(ctx, "timetable_tries", tries)
	ec.wft.nudgeBusy = true
	go func() {
		ok := ec.refreshTimetable(ctx)
		ec.wft.nudgeMu.Lock()
		defer ec.wft.nudgeMu.Unlock()
		ec.wft.nudgeBusy = false
		if !ok {
			return
		}
		var now []string
		ec.kv(ctx, "timetable_notice", &now)
		all := map[string]bool{}
		for _, n := range append(now, fresh...) {
			all[n] = true
		}
		ec.storeHandled(ctx, all)
	}()
}

func noticeOrder(n string) int64 {
	id, _, _ := strings.Cut(n, ":")
	return edupage.Str(id).Int()
}

func newest(tries map[string]int, keep int) map[string]int {
	keys := make([]string, 0, len(tries))
	for k := range tries {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return noticeOrder(keys[i]) < noticeOrder(keys[j]) })
	out := map[string]int{}
	for _, k := range keys[len(keys)-keep:] {
		out[k] = tries[k]
	}
	return out
}

// storeHandled remembers the newest timetableKeep handled notices.
func (ec *EduPageClient) storeHandled(ctx context.Context, handled map[string]bool) {
	list := make([]string, 0, len(handled))
	for n := range handled {
		list = append(list, n)
	}
	sort.SliceStable(list, func(i, j int) bool { return noticeOrder(list[i]) < noticeOrder(list[j]) })
	if len(list) > timetableKeep {
		list = list[len(list)-timetableKeep:]
	}
	_ = ec.setKV(ctx, "timetable_notice", list)
}

// refreshTimetable asks the backend for a full read of the timetable (read-only on EduPage's side).
func (ec *EduPageClient) refreshTimetable(ctx context.Context) bool {
	cfg := ec.Main.Config.Weft
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cfg.TimetableURL, "/")+"/api/sync", nil)
	if err != nil {
		return false
	}
	if cfg.TimetableToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.TimetableToken)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		ec.UserLogin.Log.Warn().Err(err).Msg("The timetable refresh failed")
		return false
	}
	defer resp.Body.Close()
	var status map[string]any
	if err = json.NewDecoder(resp.Body).Decode(&status); err != nil {
		ec.UserLogin.Log.Warn().Err(err).Msg("The timetable refresh gave no status")
		return false
	}
	ec.UserLogin.Log.Info().Any("ok", status["ok"]).Any("lessons", status["lessons"]).Msg("Timetable refreshed after a school notice")
	return status["ok"] == true
}

// guessType names a file's type by its name where EduPage says only "a file".
func guessType(mimeType, name string) string {
	switch mimeType {
	case "", "application/octet-stream", "application/force-download":
		if t := mime.TypeByExtension(strings.ToLower(path.Ext(name))); t != "" {
			t, _, _ = strings.Cut(t, ";")
			return t
		}
		return "application/octet-stream"
	}
	return mimeType
}

// copyFile copies a file from the school's pages into Matrix, as Weft's files list it.
func (ec *EduPageClient) copyFile(ctx context.Context, src, name string) (*MatrixFile, error) {
	var data []byte
	var mimeType string
	err := ec.withSession(ctx, func(c *edupage.Client) (err error) {
		data, mimeType, err = c.Download(ctx, c.Resolve(src), ec.Main.Config.MaxFileSize)
		return err
	})
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = "subor"
	}
	mimeType = guessType(mimeType, name)
	mxc, _, err := ec.Main.Bridge.Bot.UploadMedia(ctx, "", data, name, mimeType)
	if err != nil {
		return nil, err
	}
	f := &MatrixFile{Name: name, URL: string(mxc), MimeType: mimeType, Size: len(data)}
	if w, h, ok := imageSize(data); ok {
		f.W, f.H = w, h
	}
	return f, nil
}
