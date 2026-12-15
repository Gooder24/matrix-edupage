// Package fakeedupage is a stand-in for edupage.org with the calls the bridge makes: sign-in (RPC and the
// old form, captcha, second factor), the timeline, writing messages, uploads and homework material.
// Every school is a path: http://127.0.0.1:port/<school>/... (edupage_url http://127.0.0.1:port/{school}).
// The people are made up.
package fakeedupage

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

const (
	School   = "myschool"
	Username = "alex.pupil"
	Password = "secret"
	Me       = "Student501"
	Bea      = "Ucitel11"
	Cyril    = "Ucitel12"
	Dora     = "Ucitel13" // left the school
	Eva      = "Ucitel14" // no messages yet
	Fiona    = "Ucitel15" // her chat is refused by the bridge's portal create filter
	Gita     = "Ucitel16" // writes first while the homeserver makes no rooms
	Hana     = "Ucitel17" // her room keeps failing
	Ivo      = "Ucitel18" // his room keeps failing too
	Jana     = "Ucitel19" // writes first while Hana's and Ivo's rooms keep failing
	Kata     = "Ucitel20" // writes first while Hana's and Ivo's rooms just started failing
	Lena     = "Ucitel21" // writes first while the homeserver is away
	Class    = "Trieda7"
	Code     = "246810" // the mailed second-factor code
)

// PNG is a 1×1 picture, served as a homework file.
var PNG = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\rIDATx\x9cc\xf8\xcf\xc0\xf0\x1f\x00\x05\x00\x01\xff\x89\x99=\x1d\x00\x00\x00\x00IEND\xaeB`\x82")

// Entry is one request the bridge made that writes something.
type Entry struct {
	Path string
	Form url.Values
}

type Server struct {
	*httptest.Server
	// Root is Bea's first message (a thread with Alex's reply), Grade the grade notice.
	Root, Grade int
	mu          sync.Mutex
	next        int
	items       []map[string]any
	homeworks   []map[string]any
	materials   map[string]any
	files       map[string][]byte
	dates       []string
	sessions    map[string]bool
	log         []Entry
	twoFactor   bool
	userID      string // whom the user page says is signed in, Me unless SetUser changed it
	captcha     bool
	confirmed   bool
	password    string
	pending     bool
	left        map[string]string // teacher → the day they left
	failures    map[string]int    // file path → how many more downloads fail
	timelineOut bool              // the timeline answers 503
	ttCalls     map[string]int
	lose        int // the next createItems keep the message but answer 502, as if the answer was lost
	swallow     int // the next createItems answer 502 and keep nothing yet
}

func stamp(t time.Time) string { return t.In(edupage.Location).Format(time.DateTime) }

// New starts the fake with a message from Bea, Alex's reply in her thread with its helper copy, a class
// message from Cyril with an attachment, a grade and a homework with a card.
func New() *Server {
	s := &Server{materials: map[string]any{}, files: map[string][]byte{}, sessions: map[string]bool{}, next: 1000, password: Password,
		left: map[string]string{Dora: "2020-06-30"}, failures: map[string]int{}}
	now := time.Now()
	root := s.add(map[string]any{"typ": "sprava", "vlastnik": Bea, "vlastnik_meno": "Bea Teacher", "user": Me, "user_meno": "Alex Pupil",
		"text": "Do you have the homework?", "cas_pridania": stamp(now.Add(-2 * time.Hour))})
	reply := s.add(map[string]any{"typ": "sprava", "vlastnik": Me, "vlastnik_meno": "Alex Pupil", "user": Bea, "reakcia_na": root,
		"text": "Sending it tonight", "cas_pridania": stamp(now.Add(-90 * time.Minute))})
	s.add(map[string]any{"typ": "sprava", "vlastnik": Me, "vlastnik_meno": "Alex Pupil", "user": Bea, "reakcia_na": reply,
		"pomocny_zaznam": "1", "text": "Sending it tonight", "cas_pridania": stamp(now.Add(-90 * time.Minute))})
	s.add(map[string]any{"typ": "sprava", "vlastnik": Cyril, "vlastnik_meno": "Cyril Teacher", "user": Class, "user_meno": "7.A",
		"text": "Trip on Friday", "cas_pridania": stamp(now.Add(-time.Hour)),
		"data": map[string]any{"attachements": map[string]any{"/" + School + "/files/trip.pdf": "trip.pdf"}}})
	s.Root = root
	// EduPage can date a reply before its thread's first message; it still belongs to that thread.
	early := s.add(map[string]any{"typ": "sprava", "vlastnik": Cyril, "vlastnik_meno": "Cyril Teacher", "user": Me, "user_meno": "Alex Pupil",
		"text": "Is the form signed?", "cas_pridania": stamp(now.Add(-30 * time.Minute))})
	s.add(map[string]any{"typ": "sprava", "vlastnik": Bea, "vlastnik_meno": "Bea Teacher", "user": Cyril, "reakcia_na": early,
		"text": "I signed it", "cas_pridania": stamp(now.Add(-35 * time.Minute))})
	// A chain of replies to replies, each dated before the one it answers.
	prev := s.add(map[string]any{"typ": "sprava", "vlastnik": Cyril, "vlastnik_meno": "Cyril Teacher", "user": Me, "user_meno": "Alex Pupil",
		"text": "Chain start", "cas_pridania": stamp(now.Add(-20 * time.Minute))})
	for i := 1; i <= 5; i++ {
		prev = s.add(map[string]any{"typ": "sprava", "vlastnik": Bea, "vlastnik_meno": "Bea Teacher", "user": Cyril, "reakcia_na": prev,
			"text": fmt.Sprintf("Chain link %d", i), "cas_pridania": stamp(now.Add(-time.Duration(20+i) * time.Minute))})
	}
	s.add(map[string]any{"typ": "sprava", "vlastnik": "Only" + Me, "vlastnik_meno": "Alex Pupil", "user": Bea, "user_meno": "Bea Teacher",
		"text": "Sent from the phone", "cas_pridania": stamp(now.Add(-25 * time.Minute))})
	s.add(map[string]any{"typ": "sprava", "vlastnik": Fiona, "vlastnik_meno": "Fiona Teacher", "user": Me,
		"text": "From a filtered chat", "cas_pridania": stamp(now.AddDate(0, 0, -20))})
	s.Grade = s.add(map[string]any{"typ": "znamka", "vlastnik": Bea, "vlastnik_meno": "Bea Teacher", "text": "Mathematics: 1",
		"cas_pridania": stamp(now.Add(-50 * time.Minute))})
	s.files["/files/card.png"] = PNG
	s.files["/files/trip.pdf"] = []byte("%PDF-1.4 trip")
	s.materials["77"] = map[string]any{"cardids": []any{"1"}, "cardsData": map[string]any{"1": map[string]any{
		"content": mustJSON(map[string]any{"widgetClass": "CardWidget", "widgets": []any{
			map[string]any{"widgetClass": "TextETestWidget", "props": map[string]any{"htmlText": "<p>Read page 12</p>"}},
			map[string]any{"widgetClass": "FileETestWidget", "props": map[string]any{"files": []any{map[string]any{"src": "/" + School + "/files/card.png", "name": "card.png"}}}},
		}}),
	}}}
	s.homeworks = append(s.homeworks, map[string]any{"typ": "etesthw|hw", "testid": "77", "e_superid": "55", "etestCards": 1, "etestAnswerCards": 0})
	s.add(map[string]any{"typ": "homework", "vlastnik": Cyril, "vlastnik_meno": "Cyril Teacher", "text": "",
		"cas_pridania": stamp(now.Add(-40 * time.Minute)),
		"data":         mustJSON(map[string]any{"superid": "55", "nazov": "Worksheet", "date": now.AddDate(0, 0, 2).Format(time.DateOnly)})})
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Template is the edupage_url for the bridge.
func (s *Server) Template() string { return s.URL + "/{school}" }

func (s *Server) add(item map[string]any) int {
	s.next++
	item["timelineid"] = strconv.Itoa(s.next)
	if _, ok := item["removed"]; !ok {
		item["removed"] = "0"
	}
	s.items = append(s.items, item)
	return s.next
}

// Add puts a timeline item in and returns its id; cas_pridania defaults to now.
func (s *Server) Add(item map[string]any) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item["cas_pridania"] == nil {
		item["cas_pridania"] = stamp(time.Now())
	}
	return s.add(item)
}

// Dates are the datefrom of every timeline read, oldest first.
func (s *Server) Dates() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.dates...)
}

// Update changes fields of an item, the way EduPage changes a notice.
func (s *Server) Update(id int, fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it["timelineid"] == strconv.Itoa(id) {
			for k, v := range fields {
				it[k] = v
			}
		}
	}
}

// Leave makes a teacher leave the school; the bridge sees it on its next sign-in.
func (s *Server) Leave(teacher string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.left[teacher] = "2020-06-30"
}

// TimelineOut makes reading the timeline answer 503 until it is called with false.
func (s *Server) TimelineOut(out bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timelineOut = out
}

// Item is a copy of the item with this id, as the timeline gives it.
func (s *Server) Item(id int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it["timelineid"] == strconv.Itoa(id) {
			out := map[string]any{}
			for k, v := range it {
				out[k] = v
			}
			return out
		}
	}
	return nil
}

// LoseAnswers makes the next n new messages reach EduPage while their answer is lost (502).
func (s *Server) LoseAnswers(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lose = n
}

// Swallow makes the next n new messages get a 502 and stay away until the test adds them (Add).
func (s *Server) Swallow(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.swallow = n
}

// FailFile makes the next n downloads of a file fail.
func (s *Server) FailFile(path string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[path] = n
}

// AddHomework adds a homework notice whose material is one card with a text and a file at
// /files/<name>, and returns the notice's id.
func (s *Server) AddHomework(title, text, name string, data []byte) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.homeworks) + 1
	testID, superID := fmt.Sprint(77+n), fmt.Sprint(55+n)
	s.files["/files/"+name] = data
	s.materials[testID] = map[string]any{"cardids": []any{"1"}, "cardsData": map[string]any{"1": map[string]any{
		"content": mustJSON(map[string]any{"widgetClass": "CardWidget", "widgets": []any{
			map[string]any{"widgetClass": "TextETestWidget", "props": map[string]any{"htmlText": "<p>" + text + "</p>"}},
			map[string]any{"widgetClass": "FileETestWidget", "props": map[string]any{"files": []any{map[string]any{"src": "/" + School + "/files/" + name, "name": name}}}},
		}}),
	}}}
	s.homeworks = append(s.homeworks, map[string]any{"typ": "etesthw|hw", "testid": testID, "e_superid": superID, "etestCards": 1, "etestAnswerCards": 0})
	return s.add(map[string]any{"typ": "homework", "vlastnik": Cyril, "vlastnik_meno": "Cyril Teacher", "text": "",
		"cas_pridania": stamp(time.Now()),
		"data":         mustJSON(map[string]any{"superid": superID, "nazov": title, "date": time.Now().AddDate(0, 0, 2).Format(time.DateOnly)})})
}

// Expire ends every session, so the bridge must sign in again.
func (s *Server) Expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = map[string]bool{}
}

// SetUser makes the next sign-in's user page name another person, so the same login sees the school as
// they do (a teacher's Ucitel12); "" is Alex again.
func (s *Server) SetUser(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userID = id
}

// SetPassword changes the account's password.
func (s *Server) SetPassword(p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.password = p
}

// SetTwoFactor makes the next sign-ins ask for a second factor (confirmed in the app or mailed as Code).
func (s *Server) SetTwoFactor(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.twoFactor = on
}

// SetCaptcha makes sign-ins fail with a captcha, as after too many wrong passwords.
func (s *Server) SetCaptcha(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.captcha = on
}

// Confirm confirms the waiting sign-in in the "app".
func (s *Server) Confirm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.confirmed = true
}

func (s *Server) Writes(part string) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Entry
	for _, e := range s.log {
		if strings.Contains(e.Path, part) {
			out = append(out, e)
		}
	}
	return out
}

func (s *Server) json(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) rpcAnswer(w http.ResponseWriter, v any) {
	_, _ = io.WriteString(w, edupage.EncodeResponse([]byte(mustJSON(v))))
}

func (s *Server) newSession(w http.ResponseWriter) {
	s.next++
	id := fmt.Sprintf("sess-%d", s.next)
	s.sessions[id] = true
	http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: id, Path: "/"})
}

func (s *Server) signedIn(r *http.Request) bool {
	ck, err := r.Cookie("PHPSESSID")
	return err == nil && s.sessions[ck.Value]
}

const loginPage = `<html><script>var data = {"csrftoken":"csrf-1"};</script>Prihlásenie</html>`

func (s *Server) userPage(w http.ResponseWriter) {
	// Alex is in 7.A with Bo, who has a parent, and in its Mathematics group; Cid is in another class.
	user := Me
	if s.userID != "" {
		user = s.userID
	}
	home := map[string]any{"userid": user, "dbi": map[string]any{
		"students": map[string]any{
			"501": map[string]any{"firstname": "Alex", "lastname": "Pupil", "classid": "7"},
			"502": map[string]any{"firstname": "Bo", "lastname": "Classmate", "classid": "7"},
			"503": map[string]any{"firstname": "Cid", "lastname": "Other", "classid": "8"},
		},
		"classes":  map[string]any{"7": map[string]any{"short": "7.A", "teacherid": "12"}, "8": map[string]any{"short": "8.B"}},
		"subjects": map[string]any{"5": map[string]any{"name": "Mathematics", "short": "MAT"}, "6": map[string]any{"name": "History", "short": "HIS"}},
		"plans":    map[string]any{"31": map[string]any{"triedaMeno": "7.A", "predmetMeno": "Mathematics", "students": []any{"501", "502"}}},
		"parents":  map[string]any{"601": map[string]any{"firstname": "Pat", "lastname": "Parent", "studentids": []any{"502"}}},
		"teachers": map[string]any{
			"11": map[string]any{"firstname": "Bea", "lastname": "Teacher"},
			"12": map[string]any{"firstname": "Cyril", "lastname": "Teacher"},
			"13": map[string]any{"firstname": "Dora", "lastname": "Teacher"},
			"14": map[string]any{"firstname": "Eva", "lastname": "Teacher"},
		},
	}}
	for id, t := range home["dbi"].(map[string]any)["teachers"].(map[string]any) {
		if day, ok := s.left["Ucitel"+id]; ok {
			t.(map[string]any)["dateto"] = day
		}
	}
	fmt.Fprintf(w, "<html><script>\nuserhome(%s);\nASC.gsechash=\"gsec\";\nstart();\n</script></html>", mustJSON(home))
}

func (s *Server) loggedIn(w http.ResponseWriter, school string) map[string]any {
	if s.twoFactor {
		s.pending, s.confirmed = true, false
		return map[string]any{"status": "OK", "redirectUrl": "/" + school + "/login/twofactor?sn=1"}
	}
	s.newSession(w)
	if school == "login1" {
		return map[string]any{"status": "OK", "redirectUrl": s.URL + "/" + School + "/user/"}
	}
	return map[string]any{"status": "OK", "redirectUrl": "/" + school + "/user/"}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	school, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	path = "/" + path
	q := r.URL.Query()
	raw, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(raw)))
	form, _ := edupage.DecodeRequestBody(string(raw))
	if school != School && school != "login1" {
		http.NotFound(w, r)
		return
	}
	switch {
	case path == "/login/" && q.Get("akcia") == "getToken":
		s.rpcAnswer(w, map[string]any{"token": "tok-1"})
	case path == "/login/" && q.Get("akcia") == "login":
		var p map[string]any
		_ = json.Unmarshal([]byte(form.Get("rpcparams")), &p)
		if code, ok := p["t2fasec"].(string); ok {
			if !s.pending || (code != Code && code != "app-code") || (code == "app-code" && !s.confirmed) {
				s.rpcAnswer(w, map[string]any{"status": "FAIL"})
				return
			}
			s.pending = false
			s.newSession(w)
			s.rpcAnswer(w, map[string]any{"status": "OK", "redirectUrl": "/" + School + "/user/"})
			return
		}
		if s.captcha || p["username"] != Username || p["password"] != s.password || p["userToken"] != "tok-1" {
			s.rpcAnswer(w, map[string]any{"err": map[string]any{"error_id": "login_failed"}})
			return
		}
		s.rpcAnswer(w, s.loggedIn(w, school))
	case path == "/login/" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, loginPage)
	case path == "/login/edubarLogin.php":
		_ = r.ParseForm()
		switch {
		case s.captcha:
			http.Redirect(w, r, "/"+school+"/login/?cmd=MainLogin&cap=1", http.StatusFound)
		case r.PostForm.Get("username") != Username || r.PostForm.Get("password") != s.password || r.PostForm.Get("csrfauth") != "csrf-1":
			http.Redirect(w, r, "/"+school+"/login/?cmd=MainLogin&bad=1", http.StatusFound)
		default:
			http.Redirect(w, r, s.loggedIn(w, school)["redirectUrl"].(string), http.StatusFound)
		}
	case path == "/login/twofactor" && q.Get("sn") == "1":
		_, _ = io.WriteString(w, `<html><script src="/login/pics/jsw/twofactorlogin.js"></script></html>`)
	case path == "/login/twofactor":
		switch q.Get("akcia") {
		case "getData":
			s.json(w, map[string]any{"email": "a***@example.test", "deviceNames": []any{"Phone", ""}})
		case "checkIfConfirmed":
			if s.confirmed {
				s.json(w, map[string]any{"status": "ok", "data": "app-code"})
			} else {
				s.json(w, map[string]any{"status": "fail"})
			}
		case "sendEmail":
			s.log = append(s.log, Entry{Path: "sendEmail"})
			s.json(w, map[string]any{"status": "ok", "data": map[string]any{"email": "a***@example.test"}})
		}
	case path == "/login/logout.php":
		if ck, err := r.Cookie("PHPSESSID"); err == nil {
			delete(s.sessions, ck.Value)
		}
	case !s.signedIn(r):
		_, _ = io.WriteString(w, loginPage) // what EduPage shows to an expired session
	case path == "/user" || path == "/user/":
		s.userPage(w)
	case path == "/timeline/" && q.Get("akcia") == "getData" && s.timelineOut:
		http.Error(w, "busy", http.StatusServiceUnavailable)
	case path == "/timeline/" && q.Get("akcia") == "getData":
		s.timeline(w, r, q)
	case path == "/timeline/" && q.Get("akcia") == "uploadAtt":
		file, header, err := r.FormFile("att")
		if err != nil {
			s.json(w, map[string]any{"status": "fail"})
			return
		}
		data, _ := io.ReadAll(file)
		where := fmt.Sprintf("/files/up-%d/%s", len(s.files), header.Filename)
		s.files[where] = data
		where = "/" + school + where // EduPage's paths start at the host, and here each school is a path
		s.log = append(s.log, Entry{Path: "uploadAtt", Form: url.Values{"name": {header.Filename}, "size": {strconv.Itoa(len(data))}, "type": {header.Header.Get("Content-Type")}}})
		s.json(w, map[string]any{"status": "ok", "data": map[string]any{"file": where, "name": header.Filename}})
	case path == "/timeline/" && q.Get("akcia") == "createItem":
		s.log = append(s.log, Entry{Path: "createItem", Form: form})
		if s.swallow > 0 {
			s.swallow--
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var atts map[string]any
		_ = json.Unmarshal([]byte(form.Get("attachements")), &atts)
		id := s.add(map[string]any{"typ": "sprava", "vlastnik": Me, "vlastnik_meno": "Alex Pupil", "user": form.Get("selectedUser"),
			"text": form.Get("text"), "cas_pridania": stamp(time.Now()), "data": map[string]any{"attachements": atts}})
		if s.lose > 0 {
			s.lose--
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		s.rpcAnswer(w, map[string]any{"changes": []any{map[string]any{"timelineid": strconv.Itoa(id)}}})
	case path == "/timeline/" && q.Get("akcia") == "createReply":
		s.log = append(s.log, Entry{Path: "createReply", Form: form})
		var more map[string]any
		_ = json.Unmarshal([]byte(form.Get("moredata")), &more)
		id := s.add(map[string]any{"typ": "sprava", "vlastnik": Me, "vlastnik_meno": "Alex Pupil", "reakcia_na": form.Get("groupid"),
			"text": form.Get("text"), "cas_pridania": stamp(time.Now()), "data": map[string]any{"attachements": more["attachements"]}})
		s.add(map[string]any{"typ": "sprava", "vlastnik": Me, "vlastnik_meno": "Alex Pupil", "reakcia_na": strconv.Itoa(id),
			"pomocny_zaznam": "1", "text": form.Get("text"), "cas_pridania": stamp(time.Now())})
		s.rpcAnswer(w, map[string]any{"changes": []any{map[string]any{"timelineid": strconv.Itoa(id)}}})
	case path == "/timeline/" && q.Get("akcia") == "createConfirmation":
		// As edupage.org: the confirmation is an item of its own, and the message keeps it in myConfirmations.
		s.log = append(s.log, Entry{Path: "createConfirmation", Form: form})
		id, now := form.Get("groupid"), stamp(time.Now())
		for _, it := range s.items {
			if it["timelineid"] == id {
				data, _ := it["data"].(map[string]any)
				if text, ok := it["data"].(string); ok {
					_ = json.Unmarshal([]byte(text), &data)
				}
				if data == nil {
					data = map[string]any{}
				}
				data["myConfirmations"] = map[string]any{form.Get("confirmType"): now}
				it["data"] = data
			}
		}
		s.add(map[string]any{"typ": "confirmation", "vlastnik": Me, "vlastnik_meno": "Alex Pupil", "user": Me, "reakcia_na": id, "ineid": id,
			"cas_pridania": now, "data": map[string]any{"receipt": now, "myConfirmations": map[string]any{"receipt": now}}})
		s.json(w, map[string]any{"status": "ok", "data": map[string]any{}})
	case path == "/elearning/" && q.Get("akcia") == "getETestData":
		_ = r.ParseForm()
		s.log = append(s.log, Entry{Path: "getETestData", Form: r.PostForm})
		s.json(w, map[string]any{"materialData": s.materials[r.PostForm.Get("testid")]})
	case path == "/znamky/":
		s.gradePage(w)
	case strings.HasPrefix(path, "/timetable/server/"):
		s.tt(w, q.Get("__func"))
	case strings.HasPrefix(path, "/files/"):
		data, ok := s.files[path]
		if s.failures[path] > 0 {
			s.failures[path]--
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", http.DetectContentType(data))
		_, _ = w.Write(data)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) timeline(w http.ResponseWriter, r *http.Request, q url.Values) {
	_ = r.ParseForm()
	since := r.PostForm.Get("datefrom")
	s.dates = append(s.dates, since)
	messages := false
	for _, tab := range q["filterTab"] {
		messages = messages || tab == "messages"
	}
	var out []map[string]any
	for _, it := range s.items {
		if (it["typ"] == "sprava") != messages {
			continue // here the "all" tab misses every message, which is why the bridge reads both
		}
		if day := fmt.Sprint(it["cas_pridania"]); len(day) >= 10 && day[:10] < since {
			continue
		}
		out = append(out, it)
	}
	sort.SliceStable(out, func(i, j int) bool { return fmt.Sprint(out[i]["cas_pridania"]) > fmt.Sprint(out[j]["cas_pridania"]) })
	s.json(w, map[string]any{"timelineItems": out, "homeworks": s.homeworks})
}

// gradePage is the grade book with one grade from Bea in Mathematics.
func (s *Server) gradePage(w http.ResponseWriter) {
	data := map[string]any{
		"predmety":       map[string]any{"5": map[string]any{"p_meno": "Mathematics", "p_skratka": "MAT"}},
		"ucitelia":       map[string]any{"11": map[string]any{"firstname": "Bea", "lastname": "Teacher"}},
		"vsetkyUdalosti": map[string]any{"edupage": map[string]any{"900": map[string]any{"PredmetID": "5", "p_meno": "Fractions", "p_vaha": 20}}},
		"vsetkyZnamky": []any{map[string]any{"udalostid": "900", "znamkaid": "9001", "data": "1", "datum": stamp(time.Now().Add(-2 * time.Hour)),
			"ucitelid": "11", "predmetid": "5"}},
	}
	fmt.Fprintf(w, "<html><script>$j(function() {\n$j('#grades').znamkyStudentViewer(%s);\n});</script></html>", mustJSON(data))
}

// TTCalls are the timetable calls the bridge made, by function.
func (s *Server) TTCalls() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for k, v := range s.ttCalls {
		out[k] = v
	}
	return out
}

// tt answers the timetable viewer: Bea has her own colour, Cyril's comes from his Mathematics lesson, and Alex
// has Mathematics in the group "Group 1".
func (s *Server) tt(w http.ResponseWriter, fn string) {
	if s.ttCalls == nil {
		s.ttCalls = map[string]int{}
	}
	s.ttCalls[fn]++
	lesson := map[string]any{"type": "card", "subjectid": "5", "date": time.Now().In(edupage.Location).Format(time.DateOnly), "starttime": "08:00",
		"groupnames": []any{"Group 1"}}
	var r map[string]any
	switch fn {
	case "getTTViewerData":
		r = map[string]any{"regular": map[string]any{"default_num": "1"}}
	case "regularttGetData":
		r = map[string]any{"dbiAccessorRes": map[string]any{"tables": []any{
			map[string]any{"id": "teachers", "data_rows": []any{map[string]any{"id": "11", "color": "#AA3355"}}},
			map[string]any{"id": "subjects", "data_rows": []any{map[string]any{"id": "5", "color": "#3355AA"}}},
		}}}
	case "curentttGetData":
		r = map[string]any{"ttitems": []any{lesson}}
	}
	s.json(w, map[string]any{"r": r})
}
