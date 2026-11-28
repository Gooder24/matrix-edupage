package connector

// Weft's provisioning endpoints, beside bridgev2's own: GET /v3/weft/contacts (whom a new message can go
// to, in the shape Weft reads) and POST /v3/weft/attachment (one attachment of a message, copied into
// Matrix when Weft shows it).

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"

	"go.mau.fi/util/exhttp"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

func (ec *EduPageConnector) weftEndpoints() {
	mc, ok := ec.Bridge.Matrix.(*matrix.Connector)
	if !ok || mc.Provisioning == nil || mc.Provisioning.Router == nil {
		return
	}
	prov := mc.Provisioning
	client := func(w http.ResponseWriter, r *http.Request) *EduPageClient {
		login := prov.GetLoginForRequest(w, r)
		if login == nil {
			return nil
		}
		c, ok := login.Client.(*EduPageClient)
		if !ok {
			mautrix.RespError{ErrCode: "SK.KARCHI.NO_LOGIN", Err: "EduPage nie je pripojený.", StatusCode: http.StatusConflict}.Write(w)
			return nil
		}
		return c
	}
	prov.Router.HandleFunc("GET /v3/weft/contacts", func(w http.ResponseWriter, r *http.Request) {
		if c := client(w, r); c != nil {
			exhttp.WriteJSONResponse(w, http.StatusOK, c.weftContacts())
		}
	})
	prov.Router.HandleFunc("POST /v3/weft/attachment", func(w http.ResponseWriter, r *http.Request) {
		c := client(w, r)
		if c == nil {
			return
		}
		var body struct {
			URL string `json:"url"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&body) != nil {
			mautrix.MNotJSON.WithMessage("The body is not JSON").Write(w)
			return
		}
		file, err := c.weftAttachment(r, body.URL)
		var answer mautrix.RespError
		switch {
		case errors.As(err, &answer):
			answer.Write(w)
		case err != nil:
			mautrix.RespError{ErrCode: "SK.KARCHI.EDUPAGE", Err: "EduPage prílohu teraz nedal.", StatusCode: http.StatusBadGateway}.Write(w)
		default:
			exhttp.WriteJSONResponse(w, http.StatusOK, file)
		}
	})
}

// weftContacts is what Weft's Python bridge answered on GET /contacts: the teachers by ghost, the user's
// role at school and every recipient a new message may have (edupage.Recipients), with their ghosts.
func (ec *EduPageClient) weftContacts() map[string]any {
	teachers := []map[string]string{}
	ec.teachers.Range(func(k, v any) bool {
		teachers = append(teachers, map[string]string{"id": ec.ghostMXID(k.(networkid.UserID)), "name": v.(edupage.Contact).Name})
		return true
	})
	sort.Slice(teachers, func(i, j int) bool { return teachers[i]["name"] < teachers[j]["name"] })
	out := map[string]any{"contacts": teachers, "role": "", "recipients": []any{}}
	list := ec.school.Load()
	if list == nil {
		return out // the first poll reads them
	}
	out["role"] = edupage.RoleOf(ec.userID())
	all := map[string]string{"Ucitel*": "Všetci učitelia", "StudentOnly*": "Všetci žiaci školy"}
	recipients := make([]map[string]any, 0, len(*list))
	for _, r := range *list {
		m := map[string]any{"id": r.ID, "name": r.Name, "kind": r.Kind}
		if r.Parents != "" {
			m["parents"] = r.Parents
		}
		switch r.Kind {
		case "teacher", "student", "parent":
			m["ghost"] = ec.ghostMXID(makeUserID(r.ID, ""))
		case "all":
			m["name"] = all[r.ID]
		}
		set := func(k string, v any, ok bool) {
			if ok {
				m[k] = v
			}
		}
		set("classTeacherOf", r.ClassTeacherOf, len(r.ClassTeacherOf) > 0)
		set("gender", r.Gender, r.Gender != "")
		set("count", r.Count, r.Kind == "class" || r.Kind == "group" && r.Count > 0)
		set("own", r.Own, r.Kind == "class")
		set("teacher", r.Teacher, r.Teacher != "")
		set("classid", r.ClassID, r.ClassID != "")
		set("cls", r.Class, r.Kind == "student" && r.Class != "")
		set("children", r.Children, len(r.Children) > 0)
		recipients = append(recipients, m)
	}
	out["recipients"] = recipients
	return out
}

func missing(text string) error {
	return mautrix.RespError{ErrCode: "M_NOT_FOUND", Err: text, StatusCode: http.StatusNotFound}
}

// weftAttachment copies one attachment of a kept message into Matrix, once: only an address a message
// names as its attachment, on the school's pages.
func (ec *EduPageClient) weftAttachment(r *http.Request, addr string) (json.RawMessage, error) {
	ctx := r.Context()
	var kept string
	if ec.Main.Bridge.DB.QueryRow(ctx, `SELECT file FROM edupage_attachment WHERE login=$1 AND url=$2`, ec.login(), addr).Scan(&kept) == nil {
		return json.RawMessage(kept), nil
	}
	m := ec.meta()
	m.mu.Lock()
	school := m.School
	m.mu.Unlock()
	base := ec.base(school)
	items, err := ec.rawItems(ctx, "sprava")
	if err != nil {
		return nil, err
	}
	name := ""
	for i := range items {
		for p, n := range items[i].Attachments() {
			if resolve(base, p) == addr {
				name = n
			}
		}
	}
	if name == "" {
		return nil, missing("Takú prílohu žiadna správa nemá.")
	}
	u, err := url.Parse(addr)
	b, _ := url.Parse(base)
	if err != nil || b == nil || u.Host != b.Host {
		return nil, missing("Príloha nie je na stránke školy, otvor ju v správe na EduPage.")
	}
	file, err := ec.copyFile(ctx, addr, name)
	if errors.Is(err, edupage.ErrTooLarge) {
		return nil, mautrix.RespError{ErrCode: "M_TOO_LARGE", Err: "Príloha je väčšia ako 25 MB, otvor ju na EduPage.", StatusCode: http.StatusRequestEntityTooLarge}
	} else if err != nil {
		ec.UserLogin.Log.Warn().Err(err).Msg("Failed to copy a message attachment")
		return nil, err
	}
	raw, err := json.Marshal(file)
	if err != nil {
		return nil, err
	}
	if _, err = ec.Main.Bridge.DB.Exec(ctx, `INSERT INTO edupage_attachment (login, url, file) VALUES ($1, $2, $3)
		ON CONFLICT (login, url) DO UPDATE SET file=excluded.file`, ec.login(), addr, string(raw)); err != nil {
		return nil, err
	}
	return raw, nil
}
